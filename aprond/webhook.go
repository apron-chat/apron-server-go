package aprond

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/webhook"
	"github.com/apron-chat/apron-server-go/store"
)

// Webhooks (PROTOCOL.md §4.9.4) call an account, such as a bot on a
// serverless host that keeps no connection open, with the records that
// concern it, whether or not it has a connection open, in HTTPS POSTs
// that follow Standard Webhooks, signed with v2a (Ed25519). Package
// webhook signs, verifies, and sends; this file decides who may register
// one, when the server calls it with what, and what the answer's frames
// may do.
//
// Each webhook has its state here, by endpoint ID (webhookState): the
// records waiting for a call, and the one goroutine at a time that calls
// (runWebhook), so that calls to one webhook go out one at a time, in
// log_id order, and the records that come while one is out ride in the
// next. A record reaches the queues as it is logged, holding s.mu: from
// the log (webhookRecordLocked, trigger records), from wakeLocked (the
// triggers of messages), from react (webhookReactionLocked, the trigger
// reactions), and from the membership records of the account's joins and
// leaves (webhookJoinedLocked, webhookLeftLocked), which always call.

const (
	// webhookTokenLifetime is how long a call's token signs in (§4.9.4).
	webhookTokenLifetime = 15 * time.Minute
	// maxWebhookCallBytes bounds a call's body, as a frame (§1).
	maxWebhookCallBytes = 256 << 10
	// maxWebhookCallRecords bounds the records one call carries; the rest
	// wait for the next call.
	maxWebhookCallRecords = 100
	// maxWebhookQueue bounds the records waiting for one webhook: past
	// it, they are dropped, and the next call carries no since.
	maxWebhookQueue = 1000
	// maxWebhookCallsPerDay bounds the calls to one webhook in a UTC day,
	// and maxServerWebhookCallsPerDay those to every webhook. Past either,
	// calls are skipped, and the next one counts them in skipped.
	maxWebhookCallsPerDay       = 10_000
	maxServerWebhookCallsPerDay = 100_000
	// maxConcurrentWebhookCalls bounds the calls and verifications out at
	// once, server-wide, and maxAccountWebhookCalls those of one account's
	// webhooks, so that one account does not take every slot.
	maxConcurrentWebhookCalls = 32
	maxAccountWebhookCalls    = 4
	// webhookStopAfter is how long calls go on failing before the server
	// stops calling, until the account registers again.
	webhookStopAfter = time.Hour
	// maxWebhookRetryAfter bounds how long a Retry-After delays a retry.
	maxWebhookRetryAfter = time.Hour
	// maxAnswerFrames bounds the frames of one answer that run, besides
	// answerFramesPerRecord for each record in the call that called the
	// webhook, of any kind, such as a reaction and a reply to each message
	// (§4.9.4, recipes/bot.md), but not for a record that only helps read
	// the call, such as a reacted message's snapshot, and none in a thin
	// call, which carries no record;
	// maxAnswerFrameBytes bounds each frame.
	maxAnswerFrames       = 10
	answerFramesPerRecord = 2
	maxAnswerFrameBytes   = 256 << 10
	// maxWebhookReasonRunes bounds a registration's reason.
	maxWebhookReasonRunes = 300
)

// webhookRetryDelays are the waits before each retry of a call, or of a
// verification, that failed: at once, after 5 seconds, and after 5
// minutes; then the server gives up.
var webhookRetryDelays = []time.Duration{0, 5 * time.Second, 5 * time.Minute}

// webhookGrantMethods are what a call's token allows (§4.9.4), and so the
// frames of a response: posting and saving the account's messages,
// reacting, typing and read cursors, reading history, and leaving, in the
// rooms the account joined and those its call listed (webhookRoomMethods);
// and listing its rooms, and reading and setting its profile (me).
var webhookGrantMethods = map[string]bool{"message": true, "reactions": true, "activity": true, "history": true, "room_leave": true, "room_list": true, "me": true}

// webhookState is what the server keeps of a webhook beyond its
// registration, in memory, by its endpoint ID. Guarded by s.mu.
type webhookState struct {
	endpointID string
	// queue are the records and room changes waiting for a call, in the
	// order they were logged; running is set while a goroutine calls.
	queue   []webhookItem
	running bool
	// since is the last_log_id or latest_log_id of the last call that
	// carried one (§4.9.4), "" when there was none since the server
	// started, or when records were dropped since.
	since string
	// skipped counts the calls left out for a limit since the last call.
	skipped int
	// calls counts the calls made today, for maxWebhookCallsPerDay.
	calls push.Day
	// verification numbers the latest verification: an older one that is
	// still retrying gives up when it sees a newer one (§4.9.4).
	// verificationEnded closes when the latest is replaced, or the webhook
	// removed, which ends its wait for a retry or a slot at once.
	verification      uint64
	verificationEnded chan struct{}
	// failingSince is when calls began to fail, zero while they succeed:
	// once they failed for webhookStopAfter, the server stops them until
	// the account registers again (Registration.Stopped).
	failingSince time.Time
	// seq numbers the calls, for their webhook-id.
	seq uint64
	// retryNow cuts short the wait before a call's next retry: the account
	// registered the webhook again, or its url passed a verification, so
	// it is back, and calls resume at once rather than after the wait; or
	// the webhook was removed or paused, and the retry gives up at once
	// (webhookCallStandsLocked) rather than after the wait.
	retryNow chan struct{}
	// grants are the connections its call tokens signed in, which close
	// when it is paused, stopped, or removed, or its account loses the role
	// bot (closeGrantsLocked): those of clients, and those its calls'
	// answers run their frames on, which are none of its account's
	// connections.
	grants map[*client]struct{}
}

// retryNowLocked ends the wait of a call that waits to be retried: it goes
// out at once, or gives up if it may not (webhookCallStandsLocked).
func (h *webhookState) retryNowLocked() {
	select {
	case h.retryNow <- struct{}{}:
	default:
	}
}

// webhookItem is one entry of a webhook's queue: a logged record that
// called the webhook, as it matched the registration's triggers or as the
// membership record of a change to the account's rooms, which it then
// carries too; or a room the account no longer sees, which no record of
// its own left.
type webhookItem struct {
	logID int64
	// record is the record, whose Raw is read when the call is made, so
	// that a deletion's redaction reaches a call still waiting; matched
	// are the triggers of the account's that it matches, whether or not
	// the registration chose them (§4.9.4 matches), none for a membership
	// record that called only as the account's own.
	record  *roomlog.Record
	matched triggers
	// joined is a room the account joined, as room_update joined carries
	// it, with its members, whose user_ids are members; left the room_id
	// of one it is no longer in.
	joined  jsontext.Value
	members []string
	left    string
}

// merge adds to an item what another for the same record carries: the
// triggers it matches, and the change to the account's rooms.
func (item *webhookItem) merge(other webhookItem) {
	item.matched |= other.matched
	if other.joined != nil {
		item.joined, item.members = other.joined, other.members
	}
	if other.left != "" {
		item.left = other.left
	}
}

// webhookConfig is server.push.webhook (§4.9.4).
type webhookConfig struct {
	SignatureKeys []string `json:"signature_keys"`
	Triggers      []string `json:"triggers"`
	Modes         []string `json:"modes"`
}

// webhookGrant is what a connection signed in with a call's token may do,
// and until when (§4.9.4); expiry closes the connection then, unless it
// closed first.
type webhookGrant struct {
	webhook.Grant
	expiry *time.Timer
}

// webhookParams are the params of a webhook notification (§4.9.4), in
// the order of their names.
type webhookParams struct {
	Attempt      int                 `json:"attempt,omitzero"`
	Errors       []errorReply        `json:"errors,omitempty"`
	FirstLogID   string              `json:"first_log_id,omitzero"`
	Joined       []jsontext.Value    `json:"joined,omitempty"`
	LastLogID    string              `json:"last_log_id,omitzero"`
	LatestLogID  string              `json:"latest_log_id,omitzero"`
	Left         []apron.RoomRef     `json:"left,omitempty"`
	Matches      []webhookMatch      `json:"matches,omitempty"`
	Memberships  []jsontext.Value    `json:"memberships,omitempty"`
	Messages     []jsontext.Value    `json:"messages,omitempty"`
	Reactions    []jsontext.Value    `json:"reactions,omitempty"`
	Rooms        []jsontext.Value    `json:"rooms,omitempty"`
	Server       string              `json:"server"`
	Since        string              `json:"since,omitzero"`
	Skipped      int                 `json:"skipped,omitzero"`
	Token        string              `json:"token,omitzero"`
	TokenExpires string              `json:"token_expires,omitzero"`
	Users        []apron.CurrentUser `json:"users,omitempty"`
	You          apron.CurrentUser   `json:"you"`
}

// webhookMatch is an entry of a full call's matches (§4.9.4): a message
// the call carries, and every trigger of the account's that it matches.
type webhookMatch struct {
	MessageID string   `json:"message_id"`
	Triggers  []string `json:"triggers"`
}

// webhookCall is a call built from a webhook's queue, sent with each
// attempt's number and token.
type webhookCall struct {
	url, endpointID, msgID string
	user                   string
	params                 webhookParams
	// rooms are the rooms the call lists, which its token names
	// (callRooms).
	rooms []string
	// called counts the records that a full call carries that called the
	// webhook, memberships and room records too, the account's own
	// included: its answer may run answerFramesPerRecord frames for each
	// (callWebhook). A thin call carries none.
	called int
	// link is set for a call of a link's account, which carries no token:
	// the link signs in with its own (ext:remote).
	link bool
}

// body encodes the call for an attempt, with a token minted for it.
func (s *Server) webhookBody(call *webhookCall, attempt int, now time.Time) []byte {
	params := call.params
	params.Attempt = attempt
	if call.link {
		return notification("webhook", params)
	}
	expires := now.Add(webhookTokenLifetime)
	params.Token = s.hookTokens.Mint(webhook.Grant{User: call.user, Endpoint: call.endpointID, Expires: expires, Rooms: call.rooms})
	params.TokenExpires = formatID(expires.UnixMilli())
	return notification("webhook", params)
}

// webhookStateLocked returns the state of the webhook with the endpoint
// ID, made if it has none.
func (s *Server) webhookStateLocked(endpointID string) *webhookState {
	h := s.hooks[endpointID]
	if h == nil {
		h = &webhookState{endpointID: endpointID, retryNow: make(chan struct{}, 1), grants: make(map[*client]struct{})}
		s.hooks[endpointID] = h
	}
	return h
}

// webhookKeys are the keys calls are signed with, current first. They do
// not change once the server is open.
func (s *Server) webhookKeys() []*webhook.Key { return s.hookKeys }

// webhookConfigLocked is server.push.webhook.
func (s *Server) webhookConfigLocked() webhookConfig {
	public := make([]string, len(s.hookKeys))
	for i, k := range s.hookKeys {
		public[i] = k.Public()
	}
	return webhookConfig{SignatureKeys: public, Triggers: push.Supported(push.Webhook).Names(), Modes: []string{push.ModeFull, push.ModeThin}}
}

// webhookDenied is the refusal of a webhook to an account that may not
// register one (mayRegisterWebhookLocked), for the person who set the account up.
const webhookDenied = "Only a bot can register a webhook on this server; an admin makes an account a bot with the role bot"

// mayRegisterWebhookLocked reports whether c's account may register a
// webhook (mayHaveWebhookLocked): by default an account with the role bot,
// as the server's policy (§4.9.1), which a link's account is
// (Link.Account), whose url has rules of its own (linkWebhookURL).
func (s *Server) mayRegisterWebhookLocked(c *client) bool {
	return s.mayHaveWebhookLocked(c.user)
}

// mayHaveWebhookLocked reports whether u may have webhooks, which the
// server verifies and calls and whose call tokens sign in: an account, as
// a guest has no durable identity for them to sign in as, that the access
// policy lets (CapWebhooks), by default one with the role bot. One that no
// longer may keeps its registrations, unused, for when it may again.
func (s *Server) mayHaveWebhookLocked(u *userState) bool {
	return u != nil && u.Account() && s.permitsLocked(u, CapWebhooks)
}

// webhookAllowedLocked reports whether the server's policy lets p be
// verified and called now: the server offers webhooks
// (Config.DisableWebhooks), and its account may have them (mayHaveWebhookLocked)
// and is admitted to sign in (admitLocked).
func (s *Server) webhookAllowedLocked(p *pushRegistration) bool {
	if s.closed || s.config.DisableWebhooks {
		return false
	}
	u := s.users.Get(p.User)
	return s.mayHaveWebhookLocked(u) && s.admittedLocked(u)
}

// mayFilterAllPublicRooms reports whether u may have the filter
// all_public_rooms (ext:push_filters), which has the trigger reactions
// match in every public room, joined or not: the server's policy lets
// only an account with the role bot, as the extension suggests, so that
// an account with none does not follow what everyone reacts to, without
// joining. It is checked only when the webhook registers: an account that
// loses the role later keeps the filter on its registration, but its
// webhooks are no longer called at all (webhookAllowedLocked).
func mayFilterAllPublicRooms(u *userState) bool {
	return u != nil && u.Account() && u.hasRole(RoleBot)
}

// allPublicRoomsDenied is the refusal of all_public_rooms to an account
// that may not have it (mayFilterAllPublicRooms).
const allPublicRoomsDenied = "Only a bot may follow the reactions of every public room on this server; an admin makes an account a bot with the role bot"

// allPublicRoomsWithoutEmojis is the refusal of all_public_rooms without
// the filter emojis or emojis_on_mine: the server's policy lets a bot
// follow every public room only for the emoji it acts on, not every
// reaction there.
const allPublicRoomsWithoutEmojis = "all_public_rooms needs an emojis or emojis_on_mine filter on this server: follow every public room only for the emoji the bot acts on"

// registerWebhook registers a webhook for the caller (§4.9.4): its url, its
// triggers and their filters (ext:push_filters), and its mode. A new one
// gets an endpoint ID, and its url is verified after the result, which
// carries the endpoint ID that the answer needs. Registering the url again keeps the endpoint ID and the
// state, and verifies the url again while it is verifying or failing,
// which stays failing until the url passes; it ends a stop of the calls
// that failed for long enough (Registration.Stopped).
func (s *Server) registerWebhook(c *client, r *server.Request, reply server.Reply[any], endpoint string, chosen triggers, filters push.Filters) *Error {
	d := r.Decoder()
	mode := d.String("mode", optional)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	if !d.Has("mode") {
		mode = push.ModeFull
	}
	if mode != push.ModeFull && mode != push.ModeThin {
		return invalidParams("Unknown webhook mode %q; this server offers full and thin", mode)
	}
	s.mu.Lock()
	defer s.unlock()
	if c.conn.Closing() {
		return connectionClosing()
	}
	u := c.user
	if !s.mayRegisterWebhookLocked(c) {
		return &Error{Code: CodeDenied, Message: webhookDenied}
	}
	if filters.AllPublicRooms && !mayFilterAllPublicRooms(u) {
		return &Error{Code: CodeDenied, Message: allPublicRoomsDenied}
	}
	if filters.AllPublicRooms && !filters.FiltersEmojis() {
		return &Error{Code: CodeDenied, Message: allPublicRoomsWithoutEmojis}
	}
	now := time.Now()
	s.expirePushesLocked(u, now)
	p := push.New(pushRegistration{
		User: u.id, Kind: push.Webhook, URL: endpoint, Triggers: chosen, Filters: filters, Mode: mode,
		Server: cmp.Or(c.address, webSocketURL(c.baseURL)), Device: c.device, Session: c.sessionKeyLocked(), Service: c.service, Renewed: now,
	})
	verify := true
	if old := s.pushes.Get(u.id, endpoint); old != nil && old.Kind == push.Webhook {
		// The state stays (§4.9.1): one failing stays failing until the
		// url passes the verification this starts. Registering again ends
		// the stop of calls that failed for long enough.
		p.EndpointID, p.Verified, p.Paused, p.Failing, p.Reason = old.EndpointID, old.Verified, old.Paused, old.Failing, old.Reason
		if p.Server == "" {
			p.Server = old.Server
		}
		verify = !old.Verified || old.Failing
		if h := s.hooks[p.EndpointID]; h != nil && old.Stopped {
			h.failingSince = time.Time{}
		}
		s.pushes.Add(p)
	} else {
		s.makeRoomForPushLocked(u, endpoint)
		if old != nil {
			s.removePushLocked(old)
		}
		p.EndpointID = s.newEndpointIDLocked()
		s.pushes.Add(p)
	}
	_ = reply.Send(resultOf(p))
	if verify {
		s.verifyWebhookLocked(p)
	} else if h := s.hooks[p.EndpointID]; h != nil {
		h.retryNowLocked()
	}
	return nil
}

// newEndpointIDLocked is a new webhook's endpoint ID: "wh_" and 16 random
// characters, unique among the server's webhooks, without a dot.
func (s *Server) newEndpointIDLocked() string {
	for {
		id := "wh_" + rand.Text()[:16]
		if s.pushes.Endpoint(id) == nil && s.hooks[id] == nil {
			return id
		}
	}
}

// webhookRemovedLocked follows a webhook's removal: its queue and state go,
// a verification still retrying gives up, so does a call waiting to be
// retried, and the connections its call tokens signed in close, as their
// tokens no longer sign in.
func (s *Server) webhookRemovedLocked(p *pushRegistration) {
	if p.EndpointID == "" || s.pushes.Endpoint(p.EndpointID) != nil {
		return
	}
	if h := s.hooks[p.EndpointID]; h != nil {
		h.queue = nil
		// A verification, or a call's retry, that waits gives up now, not
		// after its wait.
		h.endVerificationLocked()
		h.retryNowLocked()
		s.closeGrantsLocked(h, "token: the webhook was removed")
		delete(s.hooks, p.EndpointID)
	}
}

// closeGrantsLocked closes the connections that the call tokens of a
// webhook signed in, its answers' included, whose frames still waiting do
// not run.
func (s *Server) closeGrantsLocked(h *webhookState, why string) {
	for c := range h.grants {
		c.closeWithError(&Error{Code: CodeDenied, Message: why})
	}
}

// endGrantLocked ends what a call's token signed c in for, as c signs out
// or in again: its expiry stops, and it is no longer one of its webhook's
// connections.
func (s *Server) endGrantLocked(c *client) {
	s.mustHoldLock()
	if c.grant == nil {
		return
	}
	if c.grant.expiry != nil {
		c.grant.expiry.Stop()
	}
	if h := s.hooks[c.grant.Endpoint]; h != nil {
		delete(h.grants, c)
	}
}

// verifyWebhookLocked starts a verification of a webhook's url (§4.9.4),
// which replaces one still retrying, unless the server's policy does not
// let it be verified now (webhookAllowedLocked).
func (s *Server) verifyWebhookLocked(p *pushRegistration) {
	if !s.webhookAllowedLocked(p) {
		return
	}
	u := s.users.Get(p.User)
	h := s.webhookStateLocked(p.EndpointID)
	h.endVerificationLocked()
	h.verificationEnded = make(chan struct{})
	// What the goroutine needs is read now, under the lock: a registration
	// that comes before it runs numbers a newer verification, which this
	// one must not take for its own.
	v := webhookVerification{
		h: h, generation: h.verification, ended: h.verificationEnded, retry: s.hookRetry,
		url: p.URL, endpointID: p.EndpointID, user: p.User,
		body: notification("webhook", webhookParams{Server: p.Server, You: u.object(completeUser, true)}),
	}
	s.hookWork.Go(func() { s.verifyWebhook(v) })
}

// verifyPendingWebhooksLocked starts a verification of each webhook that
// has yet to pass one and is neither failing nor paused, as one the
// server restored, whose verification ended with the server before it
// passed or failed, or one resumed while the server offered no webhooks.
func (s *Server) verifyPendingWebhooksLocked() {
	for p := range s.pushes.Webhooks() {
		if !p.Verified && !p.Failing && !p.Paused && !p.Stopped {
			s.verifyWebhookLocked(p)
		}
	}
}

// endVerificationLocked ends a webhook's verification, if one runs: it
// gives up, at once if it waits.
func (h *webhookState) endVerificationLocked() {
	h.verification++
	if h.verificationEnded != nil {
		close(h.verificationEnded)
		h.verificationEnded = nil
	}
}

// webhookVerification is a verification of a webhook's url, as it starts:
// its number (webhookState.verification), the channel that closes when it
// ends, the waits before its retries, and what it sends.
type webhookVerification struct {
	h                     *webhookState
	generation            uint64
	ended                 chan struct{}
	retry                 []time.Duration
	url, endpointID, user string
	body                  []byte
}

// verificationCurrentLocked reports whether v may still go on: no newer
// verification replaced it, its webhook is registered at the url it
// verifies, and the server's policy lets it be verified
// (webhookAllowedLocked).
func (s *Server) verificationCurrentLocked(v webhookVerification) bool {
	p := s.pushes.Endpoint(v.endpointID)
	return v.h.verification == v.generation && p != nil && p.URL == v.url && s.webhookAllowedLocked(p)
}

// verifyWebhook sends a verification, and retries it on webhookRetryDelays
// until the url passes, a newer verification replaces it, or the server
// gives up: the webhook is then failing. Each attempt that fails sets the
// reason (§4.9.1); a pass turns the webhook on, without one. A url that
// answers 410 loses its registration (§4.9.1).
func (s *Server) verifyWebhook(v webhookVerification) {
	h := v.h
	for attempt := 0; ; attempt++ {
		if attempt > 0 && !s.sleepWebhook(v.retry[attempt-1], v.ended) {
			return
		}
		challenge := webhook.NewChallenge()
		response := s.sendWebhook(v.user, webhook.Request{
			URL: v.url, Keys: s.webhookKeys(), EndpointID: v.endpointID, MsgID: "verify_" + rand.Text()[:20],
			Body: v.body, Challenge: challenge, Now: time.Now(),
		}, func() bool { return s.verificationCurrentLocked(v) }, v.ended)
		if errors.Is(response.Err, errWebhookUnwanted) {
			return
		}
		passed := response.OK() && webhook.CheckChallengeResponse(response.ChallengeResponse, s.webhookKeys(), v.endpointID, challenge)
		s.mu.Lock()
		p := s.pushes.Endpoint(v.endpointID)
		if h.verification != v.generation || p == nil || p.URL != v.url {
			s.unlock()
			return
		}
		switch {
		case passed:
			p.Verified, p.Failing, p.Stopped, p.Reason = true, false, false, ""
			h.failingSince = time.Time{}
			s.pushes.Changed(p)
			h.retryNowLocked()
			s.startWebhookLocked(h)
			s.unlock()
			return
		case response.Status == http.StatusGone:
			s.removePushLocked(p)
			s.unlock()
			return
		}
		// The reason comes while it is verifying, and stays once it is
		// failing, when the server gives up.
		last := attempt >= len(v.retry)
		p.Reason = webhookReason("verification: " + verificationProblem(response))
		if last {
			p.Failing = true
		}
		s.pushes.Changed(p)
		s.unlock()
		if last {
			return
		}
	}
}

// verificationProblem says why a verification's answer did not pass, as
// callProblem does a call's.
func verificationProblem(r webhook.Response) string {
	switch {
	case !r.OK():
		return callProblem(r)
	case r.ChallengeResponse == "":
		return "no webhook-challenge-response in the answer"
	}
	return "the webhook-challenge-response does not match the endpoint_id and the signature_keys"
}

// webhookReason is a reason as a registration keeps it, cut to
// maxWebhookReasonRunes: "verification: " or "delivery: ", and why
// (§4.9.1).
func webhookReason(text string) string {
	if runes := []rune(text); len(runes) > maxWebhookReasonRunes {
		return string(runes[:maxWebhookReasonRunes-1]) + "…"
	}
	return text
}

// sleepWebhook waits d, and reports false if the server shut down, or
// ended closed, first.
func (s *Server) sleepWebhook(d time.Duration, ended <-chan struct{}) bool {
	if d <= 0 {
		select {
		case <-s.stopped:
			return false
		case <-ended:
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.stopped:
		return false
	case <-ended:
		return false
	case <-timer.C:
		return true
	}
}

// sleepWebhookRetry waits d before a call's retry, or less when the
// webhook's account is back, or the webhook went or was paused
// (retryNowLocked), and reports false if the server shut down first.
func (s *Server) sleepWebhookRetry(h *webhookState, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.stopped:
		return false
	case <-timer.C:
	case <-h.retryNow:
	}
	return true
}

// errWebhookUnwanted is the error of a request that sendWebhook did not
// send, as it was no longer wanted.
var errWebhookUnwanted = errors.New("webhook request: no longer wanted")

// sendWebhook sends a request to a webhook of the account userID, at most
// maxAccountWebhookCalls of the account's at once and
// maxConcurrentWebhookCalls in all, and cancels it when the server shuts
// down. wantedLocked, called holding s.mu, says whether the request is
// still wanted, before it waits for a slot and once it has one: one that
// is not, or whose wait ends as ended closes, is not sent, and its
// response has errWebhookUnwanted.
func (s *Server) sendWebhook(userID string, r webhook.Request, wantedLocked func() bool, ended <-chan struct{}) webhook.Response {
	unwanted := webhook.Response{Err: errWebhookUnwanted}
	s.mu.Lock()
	u := s.users.Get(userID)
	if u == nil || !wantedLocked() {
		s.unlock()
		return unwanted
	}
	if u.hookSlots == nil {
		u.hookSlots = make(chan struct{}, maxAccountWebhookCalls)
	}
	account := u.hookSlots
	// A link's webhook is on its server, which the operator bound it to,
	// loopback or internal as it may be (linkWebhookURL).
	client := s.hookClient
	if u.Link != "" {
		client = s.linkHookClient
	}
	s.unlock()
	for _, slots := range []chan struct{}{account, s.hookSlots} {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ended:
			return unwanted
		case <-s.stopped:
			return webhook.Response{Err: ErrServerClosed}
		}
	}
	// What changed while it waited, such as a newer registration, or a
	// pause, may leave it unwanted.
	s.mu.RLock()
	wanted := wantedLocked()
	s.mu.RUnlock()
	if !wanted {
		return unwanted
	}
	return client.Send(s.extContext, r)
}

// Triggers.

// webhookOpenLocked reports whether calls to p may go out now: it passed
// a verification, and is not paused or stopped, and the server's policy
// lets it be called (webhookAllowedLocked). The account's open
// connections do not matter: they receive the records too, and the server
// calls regardless (§4.9.4).
func (s *Server) webhookOpenLocked(p *pushRegistration) bool {
	return p.Verified && !p.Paused && !p.Stopped && s.webhookAllowedLocked(p)
}

// enqueueWebhookLocked queues an item for a webhook, merging it into the
// item of its record if that is queued already, so that a call carries
// each record once, and starts the call. An item for a webhook
// that may not be called now is dropped, and the next call carries no
// since, so that the account reads history (§4.9.4).
func (s *Server) enqueueWebhookLocked(p *pushRegistration, item webhookItem) {
	h := s.webhookStateLocked(p.EndpointID)
	if !s.webhookOpenLocked(p) {
		h.since = ""
		return
	}
	if item.record != nil {
		for i := len(h.queue) - 1; i >= 0 && h.queue[i].logID >= item.logID; i-- {
			if h.queue[i].record == item.record {
				h.queue[i].merge(item)
				return
			}
		}
	}
	if len(h.queue) >= maxWebhookQueue {
		h.queue, h.since = nil, ""
		s.logger.Warn("a webhook's queue is full; its records are dropped", "endpoint_id", p.EndpointID, "user_id", p.User)
	}
	h.queue = append(h.queue, item)
	s.startWebhookLocked(h)
}

// startWebhookLocked starts the goroutine that calls a webhook, unless it
// runs, or nothing waits.
func (s *Server) startWebhookLocked(h *webhookState) {
	if h.running || len(h.queue) == 0 || s.closed {
		return
	}
	h.running = true
	s.hookWork.Go(func() { s.runWebhook(h) })
}

// webhooksOfLocked lists u's webhooks.
func (s *Server) webhooksOfLocked(id string) []*pushRegistration {
	var hooks []*pushRegistration
	for _, p := range s.pushes.Of(id) {
		if p.Kind == push.Webhook {
			hooks = append(hooks, p)
		}
	}
	return hooks
}

// wakeWebhooksLocked queues a new or edited message's record for u's
// webhooks whose triggers it matches (wakeLocked), whoever attends them,
// with every trigger of u's that it matches (§4.9.4 matches): why, and
// records when it is in a room u joined, which webhookRecordLocked queued
// it for already for the webhooks that chose records, and which this
// merges into.
func (s *Server) wakeWebhooksLocked(u *userState, record *roomlog.Record, why triggers) {
	if s.inJoinedRoomLocked(u, record) {
		why |= triggerRecords
	}
	for _, p := range s.webhooksOfLocked(u.id) {
		if why&p.Triggers != 0 {
			s.enqueueWebhookLocked(p, webhookItem{logID: record.ID, record: record, matched: why})
		}
	}
}

// inJoinedRoomLocked reports whether a record is in a room u joined and
// sees, which the trigger records selects it in (§4.9.2).
func (s *Server) inJoinedRoomLocked(u *userState, record *roomlog.Record) bool {
	for _, id := range record.Rooms {
		if r := u.joined[id]; r != nil && r.VisibleTo(u) {
			return true
		}
	}
	return false
}

// webhookRecordLocked queues each record as it is logged for the webhooks
// with the trigger records whose accounts joined a room of its (§4.9.2):
// message snapshots, reactions, memberships, and room records, the
// account's own included. A membership record also goes to the webhooks
// of the users it lists, so that the account's own leave reaches it. A
// message's other triggers come from wakeLocked, under the same hold of
// s.mu, which merges them into the item.
func (s *Server) webhookRecordLocked(record *roomlog.Record) {
	if s.pushes == nil || s.pushes.Len() == 0 {
		return
	}
	var listed []string
	for p := range s.pushes.Webhooks() {
		if p.Triggers&triggerRecords == 0 {
			continue
		}
		u := s.users.Get(p.User)
		if u == nil {
			continue
		}
		in := s.inJoinedRoomLocked(u, record)
		if !in && record.Kind == roomlog.KindMembership {
			if listed == nil {
				listed = membershipUsers(record.Raw)
			}
			in = slices.Contains(listed, u.id)
		}
		if in {
			s.enqueueWebhookLocked(p, webhookItem{logID: record.ID, record: record, matched: triggerRecords})
		}
	}
}

// webhookReactionLocked queues the reactions record of a reaction set
// that from changed on m, from before to after, for the webhooks with the
// trigger reactions whose accounts it matches (§4.9.2): another user's,
// in a room the account joined and sees, and, with the filter
// all_public_rooms, in a public room it sees but has not joined
// (ext:push_filters). With the filter emojis, only a change that adds or
// removes one of them matches, and with emojis_on_mine, on the account's
// own messages, also a change of one of those. A record of sets that no
// one changed, such as those a move logs again in the message's new room,
// is no new reaction set, and matches none; the trigger records selects
// it (webhookRecordLocked), whose item this merges into.
func (s *Server) webhookReactionLocked(from *userState, m *messageState, before, after []string, record *roomlog.Record) {
	if s.pushes == nil || s.pushes.Len() == 0 {
		return
	}
	r := s.rooms.Get(m.RoomID())
	if r == nil {
		return
	}
	public, _ := r.Audience()
	for p := range s.pushes.Webhooks() {
		if p.Triggers&triggerReactions == 0 || p.User == from.id {
			continue
		}
		u := s.users.Get(p.User)
		if u == nil || !r.VisibleTo(u) {
			continue
		}
		if u.joined[r.ID()] == nil && !(public && p.Filters.AllPublicRooms) {
			continue
		}
		if p.Filters.ReactionChange(before, after, m.From().UserID == p.User) {
			s.enqueueWebhookLocked(p, webhookItem{logID: record.ID, record: record, matched: triggerReactions})
		}
	}
}

// membershipUsers lists the user_ids a membership record lists.
func membershipUsers(raw jsontext.Value) []string {
	var m roomlog.Membership
	_ = json.Unmarshal(raw, &m)
	ids := make([]string, 0, len(m.Members))
	for _, member := range m.Members {
		ids = append(ids, member.User.UserID)
	}
	return ids
}

// webhookJoinedLocked queues the membership record that joined u to r for
// u's webhooks, which it always calls (§4.9.4), with r's record and its
// members, as room_update joined carries it: a full call carries the
// record in memberships, and its bounds and the next call's since cover
// it, as a thin call's latest_log_id names it.
func (s *Server) webhookJoinedLocked(u *userState, r *roomState, record *roomlog.Record) {
	hooks := s.webhooksOfLocked(u.id)
	if len(hooks) == 0 {
		return
	}
	view := s.roomViewOfLocked(r)
	members, listed := s.membersLocked(&view, r)
	joined := encodeJSON(encodedRoomView{RoomView: view, Members: members})
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range listed {
			if !yield(id) {
				return
			}
		}
	})
	for _, p := range hooks {
		s.enqueueWebhookLocked(p, webhookItem{logID: record.ID, record: record, joined: joined, members: ids})
	}
}

// webhookLeftLocked queues u's leave of a room for u's webhooks: the
// membership record that left it, which always calls them (§4.9.4), as
// webhookJoinedLocked does. A thread u could see but had not joined has no
// record of its own: record is nil, and the room rides with the leave that
// hid it, just logged, whose log_id it takes.
func (s *Server) webhookLeftLocked(u *userState, roomID string, record *roomlog.Record) {
	item := webhookItem{logID: s.log.Last(), left: roomID}
	if record != nil {
		item.logID, item.record = record.ID, record
	}
	for _, p := range s.webhooksOfLocked(u.id) {
		s.enqueueWebhookLocked(p, item)
	}
}

// Calls.

// runWebhook calls a webhook until its queue is empty: one call at a time,
// each with what waited when it was built.
func (s *Server) runWebhook(h *webhookState) {
	for {
		s.mu.Lock()
		call := s.nextWebhookCallLocked(h)
		if call == nil {
			h.running = false
			s.unlock()
			return
		}
		s.unlock()
		s.callWebhook(h, call)
	}
}

// nextWebhookCallLocked takes the next call from a webhook's queue, or
// returns nil when there is none to make. A webhook that may not be called
// now drops its queue; one past a limit on calls drops it too, and counts
// the call in skipped.
func (s *Server) nextWebhookCallLocked(h *webhookState) *webhookCall {
	p := s.pushes.Endpoint(h.endpointID)
	if p == nil || len(h.queue) == 0 {
		h.queue = nil
		return nil
	}
	if !s.webhookOpenLocked(p) {
		h.queue, h.since = nil, ""
		return nil
	}
	now := time.Now()
	if h.calls.Count(now) >= maxWebhookCallsPerDay || s.hookCalls.Count(now) >= maxServerWebhookCallsPerDay {
		h.queue, h.since = nil, ""
		h.skipped++
		return nil
	}
	u := s.users.Get(p.User)
	call := &webhookCall{url: p.URL, endpointID: p.EndpointID, user: p.User, link: u.Link != ""}
	base := webhookParams{Server: p.Server, You: u.object(completeUser, true), Since: h.since, Skipped: h.skipped}
	items := h.queue
	if p.Mode == push.ModeThin {
		h.queue = nil
		call.params = s.thinCallLocked(base, u, items)
		for _, room := range call.params.Rooms {
			var listed thinRoom
			_ = json.Unmarshal(room, &listed)
			call.rooms = append(call.rooms, listed.RoomID)
		}
	} else {
		taken := s.fullCallLocked(call, base, u, items)
		if taken == 0 {
			// The first record fits in no call: it is left out, and so is
			// the since of the next call, so that the account reads history.
			s.logger.Warn("a record is too large for a webhook call; it is left out", "user_id", u.id, "log_id", items[0].logID)
			h.queue, h.since = slices.Clone(items[1:]), ""
			return s.nextWebhookCallLocked(h)
		}
		call.called = calledRecords(items[:taken])
		h.queue = slices.Clone(items[taken:])
	}
	if since := cmp.Or(call.params.LastLogID, call.params.LatestLogID); since != "" {
		h.since = since
	}
	h.skipped = 0
	h.seq++
	h.calls.Accepted(now)
	s.hookCalls.Accepted(now)
	// A webhook-id is unique for each call, the same on each retry, and
	// has no dot (§4.9.4).
	first := cmp.Or(call.params.FirstLogID, call.params.LatestLogID, formatID(s.log.Last()))
	call.msgID = fmt.Sprintf("msg_%s_%d_%s", first, h.seq, strings.TrimPrefix(p.EndpointID, "wh_"))
	return call
}

// calledRecords counts the records of items, each of which called the
// webhook: queued items hold each record once (enqueueWebhookLocked), and
// a room the account no longer sees, which no record of its own left, is
// none.
func calledRecords(items []webhookItem) int {
	n := 0
	for _, item := range items {
		if item.record != nil {
			n++
		}
	}
	return n
}

// thinCallLocked is a "thin" call of items (§4.9.4): latest_log_id, the
// newest record that called the webhook, one that matched or the
// membership record of the account's own join or leave; and rooms, each
// room the account sees that has such a record, with only its room_id and
// its latest_log_id (§4.2.1), in the order the records came.
func (s *Server) thinCallLocked(params webhookParams, u *userState, items []webhookItem) webhookParams {
	var latest int64
	var roomIDs []string
	for _, item := range items {
		latest = max(latest, item.logID)
		if item.record == nil {
			continue
		}
		for _, id := range item.record.Rooms {
			if !slices.Contains(roomIDs, id) {
				roomIDs = append(roomIDs, id)
			}
		}
	}
	if latest > 0 {
		params.LatestLogID = formatID(latest)
	}
	for _, id := range roomIDs {
		if r := s.rooms.Get(id); r != nil && r.VisibleTo(u) {
			params.Rooms = append(params.Rooms, encodeJSON(thinRoom{RoomID: id, LatestLogID: formatID(r.Log().Latest())}))
		}
	}
	return params
}

// recordRooms are the rooms of the records of items, and of the other
// records a full call carries with them, each once, in the order they
// come: those a full call carries records of (§4.9.4), which its token
// names.
func recordRooms(items []webhookItem, others []*roomlog.Record) []string {
	var rooms []string
	add := func(record *roomlog.Record) {
		for _, id := range record.Rooms {
			if !slices.Contains(rooms, id) {
				rooms = append(rooms, id)
			}
		}
	}
	for _, item := range items {
		if item.record != nil {
			add(item.record)
		}
	}
	for _, record := range others {
		add(record)
	}
	return rooms
}

// reactedSnapshotsLocked are the records that a full call of items carries
// besides them, to help read it (§4.9.4): for each reaction set that the
// trigger reactions matched, the current snapshot of its message, unless
// the call carries that snapshot already, or the account cannot see the room
// the message is in now, such as a private room it moved to. A deleted
// message's current snapshot is its tombstone. They are in log_id order,
// each once.
func (s *Server) reactedSnapshotsLocked(items []webhookItem, u *userState) []*roomlog.Record {
	var snapshots []*roomlog.Record
	carried := make(map[*roomlog.Record]bool, len(items))
	for _, item := range items {
		carried[item.record] = true
	}
	for _, item := range items {
		// A set that called only by records brings none: the trigger
		// records carries every message already.
		if item.record == nil || item.record.Kind != roomlog.KindReactions || item.matched&triggerReactions == 0 {
			continue
		}
		m := s.rooms.Message(decodeRecord[roomlog.Reactions](item.record.Raw).MessageID)
		if m == nil {
			continue
		}
		if r := s.rooms.Get(m.RoomID()); r == nil || !r.VisibleTo(u) {
			continue
		}
		records := m.Records()
		if snapshot := records[len(records)-1]; !carried[snapshot] {
			carried[snapshot] = true
			snapshots = append(snapshots, snapshot)
		}
	}
	slices.SortFunc(snapshots, func(a, b *roomlog.Record) int { return cmp.Compare(a.ID, b.ID) })
	return snapshots
}

// thinRoom is a room as a thin call lists it (§4.9.4).
type thinRoom struct {
	RoomID      string `json:"room_id"`
	LatestLogID string `json:"latest_log_id"`
}

// fullCallLocked makes call a "full" call (§4.9.4), its params and rooms,
// of as many items from the front of the queue as fit within
// maxWebhookCallBytes and maxWebhookCallRecords, and returns how many it
// took: none when the first fits in no call. A call is measured as its
// last attempt sends it, with a token minted for its rooms, which grows
// with them, a few bytes for each. To fit, it first sends reply_to bare,
// then leaves out the rooms and users, then takes fewer items; a single
// item, last, leaves out the snapshots of reacted messages too
// (reactedSnapshotsLocked).
func (s *Server) fullCallLocked(call *webhookCall, base webhookParams, u *userState, items []webhookItem) int {
	lastAttempt := len(s.hookRetry) + 1
	n := min(len(items), maxWebhookCallRecords)
	for n > 0 {
		snapshots := s.reactedSnapshotsLocked(items[:n], u)
		leans := []struct {
			bareReplies, noExtras bool
			snapshots             []*roomlog.Record
		}{{false, false, snapshots}, {true, false, snapshots}, {true, true, snapshots}}
		if n == 1 && len(snapshots) > 0 {
			leans = append(leans, leans[2])
			leans[3].snapshots = nil
		}
		for _, lean := range leans {
			call.rooms = recordRooms(items[:n], lean.snapshots)
			call.params = s.buildFullCallLocked(base, u, items[:n], lean.snapshots, lean.bareReplies, lean.noExtras)
			if len(s.webhookBody(call, lastAttempt, time.Now())) <= maxWebhookCallBytes {
				return n
			}
		}
		n /= 2
	}
	return 0
}

// buildFullCallLocked is a "full" call of items: the records that called
// the webhook, and with them snapshots, the current snapshots of reacted
// messages (reactedSnapshotsLocked), in log_id order, split by kind as in
// a history result (§4.3), the membership records of the account's own
// joins and leaves among them, with their user objects as recorded
// (callRecordLocked); first_log_id and last_log_id, the oldest and newest
// record that called the webhook; matches, every trigger each message
// that called matches, of every snapshot of it that called; the rooms
// the records refer to; the account's room changes; and the complete
// current objects of the users the call refers to but the account, which
// you carries (§4.9.4). Each reply_to is the full snapshot of the message
// it refers to, unless bareReplies, and rooms and users are left out with
// noExtras.
func (s *Server) buildFullCallLocked(params webhookParams, u *userState, items []webhookItem, snapshots []*roomlog.Record, bareReplies, noExtras bool) webhookParams {
	items = slices.Clone(items)
	// A snapshot is an item that did not call: it has no triggers, nor
	// a change to the account's rooms, and called is false.
	called := make(map[*roomlog.Record]bool, len(items))
	for _, item := range items {
		called[item.record] = true
	}
	for _, snapshot := range snapshots {
		items = append(items, webhookItem{logID: snapshot.ID, record: snapshot})
	}
	slices.SortStableFunc(items, func(a, b webhookItem) int { return cmp.Compare(a.logID, b.logID) })
	users := make(map[string]bool)
	rooms := make(map[string]bool)
	var roomRecords []string
	// matched are the triggers of each entry of params.Matches.
	matched := make(map[int]triggers)
	for _, item := range items {
		switch {
		case item.joined != nil:
			params.Joined = append(params.Joined, item.joined)
			for _, id := range item.members {
				users[id] = true
			}
		case item.left != "":
			params.Left = append(params.Left, apron.RoomRef{RoomID: item.left})
		}
		record := item.record
		if record == nil {
			continue
		}
		if called[record] {
			id := formatID(record.ID)
			if params.FirstLogID == "" {
				params.FirstLogID = id
			}
			params.LastLogID = id
		}
		for _, roomID := range record.Rooms {
			if !slices.Contains(roomRecords, roomID) {
				roomRecords = append(roomRecords, roomID)
			}
		}
		raw := s.callRecordLocked(record, users, bareReplies, u)
		switch record.Kind {
		case roomlog.KindRoom:
			// With the room's links of now (ext:remote), as history's.
			roomID := decodeRecord[apron.Room](record.Raw).RoomID
			params.Rooms = append(params.Rooms, s.withRoomLinksLocked(roomID, raw))
			rooms[roomID] = true
		case roomlog.KindMessage:
			params.Messages = append(params.Messages, raw)
			// matches has an entry for each message that called the
			// webhook, with every trigger it matches, of every snapshot of
			// it that called (§4.9.4).
			if record.Message != "" && called[record] {
				i := slices.IndexFunc(params.Matches, func(m webhookMatch) bool { return m.MessageID == record.Message })
				if i < 0 {
					params.Matches = append(params.Matches, webhookMatch{MessageID: record.Message})
					i = len(params.Matches) - 1
				}
				matched[i] |= item.matched
				params.Matches[i].Triggers = matched[i].Names()
			}
		case roomlog.KindReactions:
			params.Reactions = append(params.Reactions, raw)
		case roomlog.KindMembership:
			params.Memberships = append(params.Memberships, raw)
		}
	}
	if noExtras {
		return params
	}
	for _, roomID := range roomRecords {
		r := s.rooms.Get(roomID)
		if rooms[roomID] || r == nil || !r.VisibleTo(u) {
			continue
		}
		params.Rooms = append(params.Rooms, s.withRoomLinksLocked(roomID, encodeJSON(r.Record())))
	}
	delete(users, u.id)
	for _, id := range slices.Sorted(func(yield func(string) bool) {
		for id := range users {
			if !yield(id) {
				return
			}
		}
	}) {
		if other := s.users.Get(id); other != nil {
			params.Users = append(params.Users, other.object(completeUser, false))
		}
	}
	return params
}

// callRecordLocked is a record as a full call carries it (§4.9.4): as it
// was logged, its user objects as recorded, and a message's reply_to the
// full current snapshot of the message it refers to, unless bare or the
// account cannot see it. It notes in users the user_ids of the users the
// record refers to, whose complete objects the call carries.
func (s *Server) callRecordLocked(record *roomlog.Record, users map[string]bool, bare bool, u *userState) jsontext.Value {
	note := func(id string) {
		if id != "" {
			users[id] = true
		}
	}
	switch record.Kind {
	case roomlog.KindMessage:
		var m struct {
			From    roomlog.Author `json:"from"`
			ReplyTo roomlog.Ref    `json:"reply_to"`
		}
		if json.Unmarshal(record.Raw, &m) != nil {
			return record.Raw
		}
		note(m.From.UserID)
		if bare || m.ReplyTo.MessageID == "" {
			return record.Raw
		}
		target := s.rooms.Message(m.ReplyTo.MessageID)
		if target == nil {
			return record.Raw
		}
		if r := s.rooms.Get(target.RoomID()); r == nil || !r.VisibleTo(u) {
			return record.Raw
		}
		records := target.Records()
		snapshot := records[len(records)-1].Raw
		var replied struct {
			From roomlog.Author `json:"from"`
		}
		var fields map[string]jsontext.Value
		if json.Unmarshal(snapshot, &replied) != nil || json.Unmarshal(record.Raw, &fields) != nil {
			return record.Raw
		}
		note(replied.From.UserID)
		fields["reply_to"] = snapshot
		return encodeJSON(fields)
	case roomlog.KindReactions:
		var set struct {
			Reactions []struct {
				From roomlog.Author `json:"from"`
			} `json:"reactions"`
		}
		_ = json.Unmarshal(record.Raw, &set)
		for _, reaction := range set.Reactions {
			note(reaction.From.UserID)
		}
	case roomlog.KindMembership:
		for _, id := range membershipUsers(record.Raw) {
			note(id)
		}
	}
	return record.Raw
}

// callWebhook sends a call, retrying it on webhookRetryDelays while it
// times out, cannot connect, or gets 429 or 5xx, honoring Retry-After. A
// 2xx runs the frames its body holds. Any other answer, or the last
// failure, gives up: the webhook is failing, and once calls failed for
// webhookStopAfter the server stops calling until the account registers
// again. A 410 removes the registration (§4.9.1). No attempt goes out once
// the webhook is unregistered, removed, or paused (webhookCallStandsLocked).
func (s *Server) callWebhook(h *webhookState, call *webhookCall) {
	var response webhook.Response
	var token string
	// A signal from before this call, such as the verification that
	// started the webhook, is not news to its retries.
	select {
	case <-h.retryNow:
	default:
	}
	for attempt := 1; ; attempt++ {
		now := time.Now()
		body := s.webhookBody(call, attempt, now)
		response = s.sendWebhook(call.user, webhook.Request{
			URL: call.url, Keys: s.webhookKeys(), EndpointID: call.endpointID, MsgID: call.msgID, Body: body, Now: now,
		}, func() bool { return s.webhookCallStandsLocked(call) }, nil)
		if errors.Is(response.Err, errWebhookUnwanted) {
			// The webhook went while the call waited, or may not be called
			// now: what was sent so far failed, and the rest is not sent.
			if attempt > 1 {
				s.mu.Lock()
				s.countPushLocked(push.Webhook, false)
				s.unlock()
			}
			return
		}
		if response.OK() {
			var sent struct {
				Params struct {
					Token string `json:"token"`
				} `json:"params"`
			}
			_ = json.Unmarshal(body, &sent)
			token = sent.Params.Token
			break
		}
		retryable := response.Status == 0 || response.Status == http.StatusTooManyRequests || response.Status >= 500
		if !retryable || attempt > len(s.hookRetry) || errors.Is(response.Err, ErrServerClosed) {
			break
		}
		if !s.sleepWebhookRetry(h, max(s.hookRetry[attempt-1], min(response.RetryAfter, maxWebhookRetryAfter))) {
			return
		}
	}
	s.mu.Lock()
	// A call counts once, as its last attempt was answered (Stats).
	s.countPushLocked(push.Webhook, response.OK())
	p := s.pushes.Endpoint(call.endpointID)
	if p == nil || p.URL != call.url {
		s.unlock()
		return
	}
	switch {
	case response.OK():
		// A delivery that succeeds turns a failing webhook on, without a
		// reason (§4.9.1).
		h.failingSince = time.Time{}
		if p.Failing && p.Verified {
			p.Failing, p.Reason = false, ""
			s.pushes.Changed(p)
		}
	case response.Status == http.StatusGone:
		s.removePushLocked(p)
	default:
		now := time.Now()
		if h.failingSince.IsZero() {
			h.failingSince = now
		}
		p.Failing = true
		p.Reason = webhookReason("delivery: " + callProblem(response))
		if now.Sub(h.failingSince) >= s.hookStopAfter {
			// Server policy stops the calls (§4.9.1): the webhook is paused,
			// with the reason, until the account registers it again.
			p.Stopped = true
			p.Reason = webhookReason(fmt.Sprintf("delivery: %s; calls failed for %v, so they stopped until the webhook is registered again", callProblem(response), s.hookStopAfter))
			s.logger.Warn("a webhook's calls fail; the server stopped calling it", "endpoint_id", p.EndpointID, "user_id", p.User)
			// As with a pause, its call tokens no longer sign in.
			s.closeGrantsLocked(h, "token: the webhook's calls stopped")
		}
		s.pushes.Changed(p)
	}
	s.unlock()
	if !response.OK() {
		return
	}
	// The response's frames run, and what failed goes back in an error
	// call (§4.9.4).
	var errs []errorReply
	switch {
	case response.TooLarge:
		errs = []errorReply{{Error: &Error{Code: CodeTooLarge, Message: fmt.Sprintf("response: over %d bytes, so no frame ran", webhook.MaxAnswerBytes)}}}
	case len(bytes.TrimSpace(response.Body)) > 0:
		errs = s.runAnswer(token, response.Body, maxAnswerFrames+answerFramesPerRecord*call.called)
	}
	if len(errs) > 0 {
		s.sendErrorCall(h, call, errs)
	}
}

// webhookCallStandsLocked reports whether a call may still go out, as each
// of its attempts, and its error call, checks before it waits for a slot
// and once it has one (sendWebhook): its webhook is registered, at the url
// the call was made for, and may be called now (webhookOpenLocked). Once
// it is unregistered, removed, paused, or stopped, or the server's policy
// no longer lets it be called, it is not sent.
func (s *Server) webhookCallStandsLocked(call *webhookCall) bool {
	p := s.pushes.Endpoint(call.endpointID)
	return p != nil && p.URL == call.url && s.webhookOpenLocked(p)
}

// callProblem says why a call, or a verification, failed, as a reason
// says it after its subject (§4.9.1): a timeout says so, and any other
// failure to answer, such as a refused connection, only why.
func callProblem(r webhook.Response) string {
	switch {
	case r.Status == 0 && errors.Is(r.Err, context.DeadlineExceeded):
		return fmt.Sprintf("no answer within %v", webhook.Timeout)
	case r.Status == 0:
		return fmt.Sprintf("no answer (%v)", r.Err)
	}
	return fmt.Sprintf("HTTP %d from the URL", r.Status)
}

// Answers.

// errorReply is an error reply (§1.1) as an error call carries it: with
// the id of the request it answers, and without one for a line of a
// response that is not a frame.
type errorReply struct {
	ID    *string `json:"id,omitzero"`
	Error *Error  `json:"error"`
}

// maxErrorCallErrors bounds the errors one error call carries; those past
// it, and past maxWebhookCallBytes, are left out (§4.9.4).
const maxErrorCallErrors = 100

// answerNotifications are the methods that are notifications with or
// without an id (§1.1), as the server handles them: past the frames a
// response may run, they are left out with no error, as any notification.
var answerNotifications = map[string]bool{"ping": true, "activity": true}

// answerLine is a line of a response that is a frame (§1.1): a JSON
// object with a method, and with an id only as a string, and params only
// as an object.
type answerLine struct {
	Method string         `json:"method"`
	ID     jsontext.Value `json:"id"`
	Params jsontext.Value `json:"params"`
}

// parseAnswerLine reads a line of a response as a frame, and reports false
// for one that is not, and the code of its error: parse_error for one that
// is not JSON, invalid_request for any other.
func parseAnswerLine(line []byte) (answerLine, bool, int) {
	if !jsontext.Value(line).IsValid() {
		return answerLine{}, false, CodeParseError
	}
	var frame answerLine
	if json.Unmarshal(line, &frame) != nil || frame.Method == "" ||
		(frame.ID != nil && frame.ID.Kind() != '"') || (frame.Params != nil && frame.Params.Kind() != '{') {
		return answerLine{}, false, CodeInvalidRequest
	}
	return frame, true, 0
}

// runAnswer runs the frames that a call's 2xx response holds, one a line,
// empty lines skipped, whatever its Content-Type (§4.9.4, §1), in order,
// as the account, within what the call's token allows: on a connection
// that signs in with the token, which no broadcast reaches and which
// shows the account to nobody. At most limit frames run, and each request
// past them is refused. Requests are deduplicated as any request (§1.2);
// their results go nowhere. It returns the error replies to the response,
// in the order of its lines, for an error call: one with its request's id
// for each request that failed, the token's refusals and those past the
// limit included, with the message any connection gets, and one without an
// id for each line that is not a frame.
func (s *Server) runAnswer(token string, body []byte, limit int) []errorReply {
	var errs []answerError
	var frames [][]byte
	lines := make(map[string]int)
	for i, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if len(line) > maxAnswerFrameBytes {
			errs = append(errs, answerError{i, errorReply{Error: &Error{Code: CodeTooLarge, Message: fmt.Sprintf("response: line %d is over %d bytes", i+1, maxAnswerFrameBytes)}}})
			continue
		}
		frame, ok, code := parseAnswerLine(line)
		if !ok {
			errs = append(errs, answerError{i, errorReply{Error: &Error{Code: code, Message: fmt.Sprintf("response: line %d is not a frame", i+1)}}})
			continue
		}
		var id *string
		if frame.ID != nil && !answerNotifications[frame.Method] {
			id = new(string)
			_ = json.Unmarshal(frame.ID, id)
		}
		if len(frames) == limit {
			if id != nil {
				errs = append(errs, answerError{i, errorReply{ID: id, Error: &Error{Code: CodeDenied, Message: fmt.Sprintf("%s: past the %d frames this response may run", frame.Method, limit)}}})
			}
			continue
		}
		if id != nil {
			if _, seen := lines[*id]; !seen {
				lines[*id] = i
			}
		}
		frames = append(frames, line)
	}
	if len(frames) > 0 {
		errs = append(errs, s.runAnswerFrames(token, frames, lines)...)
	}
	slices.SortStableFunc(errs, func(a, b answerError) int { return cmp.Compare(a.line, b.line) })
	replies := make([]errorReply, len(errs))
	for i, e := range errs {
		replies[i] = e.reply
	}
	return replies
}

// answerError is an error reply to a response, and the line it is about,
// by which they are in order.
type answerError struct {
	line  int
	reply errorReply
}

// answerAddr is the remote address of the connection an answer's frames
// run on, which tells it from a client's (backend.connected).
type answerAddr struct{}

func (answerAddr) Network() string { return "webhook" }
func (answerAddr) String() string  { return "webhook answer" }

// runAnswerFrames runs frames on a connection of their own that signs in
// with token, and returns the error replies their requests got, each with
// the line of its request, which lines has by request id; an error about
// the connection as a whole, without an id, comes after them all. If the
// token does not sign in, such as when the webhook was paused since the
// call, no frame runs, and each request is refused with why.
func (s *Server) runAnswerFrames(token string, frames [][]byte, lines map[string]int) []answerError {
	ctx, cancel := context.WithTimeout(s.extContext, webhook.Timeout)
	defer cancel()
	t := &answerTransport{done: make(chan struct{}), authed: make(chan struct{}), lines: lines}
	t.authID, t.endID = "webhook-auth-"+rand.Text()[:12], "webhook-end-"+rand.Text()[:12]
	t.feed = append(t.feed, encodeJSON(map[string]any{"method": "auth", "id": t.authID, "params": map[string]any{"scheme": "token", "token": token}}))
	t.feed = append(t.feed, frames...)
	// A request no server has, last: its error comes once every frame
	// before it ran.
	t.feed = append(t.feed, encodeJSON(map[string]any{"method": "ext:webhook_answer_end", "id": t.endID}))
	s.srv.ServeTransport(ctx, server.OwnedFrames(t), answerAddr{}, nil)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.authErr != nil {
		return refuseAnswerFrames(frames, lines, t.authErr)
	}
	if !t.ended && ctx.Err() != nil {
		s.logger.Debug("a webhook response's frames did not finish in time", "timeout", webhook.Timeout)
	}
	return t.errs
}

// refuseAnswerFrames refuses each request of frames, none of which ran as
// the call's token did not sign in, with why: "<method>: " and the auth's
// error.
func refuseAnswerFrames(frames [][]byte, lines map[string]int, authErr *Error) []answerError {
	var errs []answerError
	refused := make(map[string]bool)
	for _, line := range frames {
		frame, _, _ := parseAnswerLine(line)
		var id string
		if frame.ID == nil || answerNotifications[frame.Method] || json.Unmarshal(frame.ID, &id) != nil || refused[id] {
			continue
		}
		refused[id] = true
		why := authErr.Message
		if _, after, ok := strings.Cut(why, ": "); ok {
			why = after
		}
		errs = append(errs, answerError{lines[id], errorReply{ID: &id, Error: &Error{Code: CodeDenied, Message: frame.Method + ": not run, as the call's token did not sign in (" + why + ")"}}})
	}
	return errs
}

// answerTransport carries an answer's frames to the server: its auth
// first, and the rest once the auth succeeded, none if it failed; then it
// waits for the reply to the last, and keeps the error replies the frames
// got.
type answerTransport struct {
	authID, endID string
	feed          [][]byte
	next          int
	// lines are the lines of the response's requests, by id.
	lines map[string]int

	mu   sync.Mutex
	errs []answerError
	// authed closes when the auth's reply comes, which sets authReplied,
	// or the connection closes first; authErr is the reply's error, if the
	// auth failed.
	authed      chan struct{}
	authReplied bool
	authErr     *Error
	authOnce    sync.Once
	ended       bool
	done        chan struct{}
	once        sync.Once
}

func (t *answerTransport) Read(ctx context.Context) ([]byte, error) {
	if t.next == 1 {
		// The frames after the auth wait for its reply, so that none runs
		// on a connection the call's token did not sign in.
		select {
		case <-t.authed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		t.mu.Lock()
		signedIn := t.authReplied && t.authErr == nil
		t.mu.Unlock()
		if !signedIn {
			return nil, io.EOF
		}
	}
	if t.next < len(t.feed) {
		frame := t.feed[t.next]
		t.next++
		return frame, nil
	}
	select {
	case <-t.done:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *answerTransport) Write(_ context.Context, frame []byte) error {
	var reply struct {
		ID    jsontext.Value `json:"id"`
		Error *Error         `json:"error"`
	}
	if json.Unmarshal(frame, &reply) != nil {
		return nil
	}
	var id string
	hasID := reply.ID != nil && json.Unmarshal(reply.ID, &id) == nil
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case hasID && id == t.endID:
		t.ended = true
		t.once.Do(func() { close(t.done) })
	case hasID && id == t.authID:
		t.authReplied, t.authErr = true, reply.Error
		t.authOnce.Do(func() { close(t.authed) })
	case reply.Error == nil:
		// A result goes nowhere.
	case hasID:
		if line, ok := t.lines[id]; ok {
			t.errs = append(t.errs, answerError{line, errorReply{ID: &id, Error: reply.Error}})
		}
	default:
		// An error about the connection as a whole.
		t.errs = append(t.errs, answerError{math.MaxInt, errorReply{Error: reply.Error}})
	}
	return nil
}

func (t *answerTransport) Ping(context.Context) error { return nil }

func (t *answerTransport) Close() error {
	t.once.Do(func() { close(t.done) })
	t.authOnce.Do(func() { close(t.authed) })
	return nil
}

// sendErrorCall sends an error call (§4.9.4): a webhook call with only
// server, you, and the error replies to a call's response, signed as any
// call, with a webhook-id of its own. It carries no since and does not
// move it; it is not retried, nor counted against the limits on calls,
// and its response is ignored. Errors past maxErrorCallErrors, or past
// what fits in maxWebhookCallBytes, are left out.
func (s *Server) sendErrorCall(h *webhookState, call *webhookCall, errs []errorReply) {
	s.mu.Lock()
	p := s.pushes.Endpoint(call.endpointID)
	if p == nil || p.URL != call.url || !s.webhookOpenLocked(p) {
		s.unlock()
		return
	}
	u := s.users.Get(p.User)
	params := webhookParams{Server: p.Server, You: u.object(completeUser, true), Errors: errs[:min(len(errs), maxErrorCallErrors)]}
	h.seq++
	msgID := fmt.Sprintf("msg_%s_%d_%s", formatID(s.log.Last()), h.seq, strings.TrimPrefix(p.EndpointID, "wh_"))
	s.unlock()
	body := notification("webhook", params)
	for len(body) > maxWebhookCallBytes && len(params.Errors) > 1 {
		params.Errors = params.Errors[:len(params.Errors)/2]
		body = notification("webhook", params)
	}
	s.sendWebhook(call.user, webhook.Request{URL: call.url, Keys: s.webhookKeys(), EndpointID: call.endpointID, MsgID: msgID, Body: body, Now: time.Now()},
		func() bool { return s.webhookCallStandsLocked(call) }, nil)
}

// Call tokens.

// authenticateWebhookLocked signs the connection in with a call's token
// (§4.9.4), from any origin, while the webhook whose call carried it is
// registered, neither paused nor stopped, and the server's policy lets it
// be called (webhookAllowedLocked), its account admitted to sign in: the
// result carries no token, and the connection may do only what
// webhookGrantMethods allow, and closes when the token expires.
func (s *Server) authenticateWebhookLocked(c *client, reply server.Reply[apron.AuthResult], token string) *Error {
	now := time.Now()
	g, ok := s.hookTokens.Parse(token, now)
	var u *userState
	if ok {
		p := s.pushes.Endpoint(g.Endpoint)
		u = s.users.Get(g.User)
		ok = p != nil && p.User == g.User && !p.Paused && !p.Stopped && s.mayHaveWebhookLocked(u) && !s.closed && !s.config.DisableWebhooks
	}
	if !ok {
		return &Error{Code: CodeDenied, Message: "auth: the webhook token is not valid, or expired"}
	}
	if err := s.admitLocked(u); err != nil {
		return err
	}
	grant := &webhookGrant{Grant: g}
	c.setService([32]byte{}, false)
	c.token, c.device, c.credential = [32]byte{}, [32]byte{}, ""
	s.switchUserLocked(c, reply, u, "", c.user != u, false)
	c.grant = grant
	s.webhookStateLocked(g.Endpoint).grants[c] = struct{}{}
	grant.expiry = time.AfterFunc(time.Until(g.Expires), func() {
		s.mu.Lock()
		defer s.unlock()
		if c.grant == grant {
			c.closeWithError(&Error{Code: CodeDenied, Message: "token: expired"})
		}
	})
	return nil
}

// grantRefuses reports whether c signed in with a call's token, which does
// not allow the method. It takes s.mu to read the grant.
func (s *Server) grantRefuses(c *client, method string) bool {
	s.mu.RLock()
	grant := c.grant
	s.mu.RUnlock()
	return grant != nil && !webhookGrantMethods[method]
}

// webhookRoomMethods are the methods a call's token allows only in the
// rooms the account joined and those its call listed (§4.9.4), which
// serveIn checks; history without room_id is not scoped, as it reads only
// the rooms whose deliveries the connection receives.
var webhookRoomMethods = map[string]bool{"message": true, "reactions": true, "activity": true, "history": true, "room_leave": true}

// grantRoomRefusal refuses, on a connection a call's token signed in, a
// room-scoped method in a room that is neither one the account joined nor
// one the call listed: each of rooms, "" for the user's default room
// (defaultRoomLocked), and the room of the message messageID names, if any. It takes s.mu to read the grant and the rooms.
func (s *Server) grantRoomRefusal(c *client, method string, rooms []string, messageID apron.LogID) *Error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	grant := c.grant
	if grant == nil || !webhookRoomMethods[method] || c.user == nil {
		return nil
	}
	if messageID != 0 {
		// A reaction or a save of a message acts in its room too.
		if m := s.rooms.Message(messageID.String()); m != nil {
			rooms = append(rooms, m.RoomID())
		}
	}
	for _, id := range rooms {
		if id == "" {
			id = s.defaultRoomLocked(c.user).ID()
		}
		if c.user.joined[id] == nil && !s.hookTokens.NamesRoom(grant.Grant, id) {
			return &Error{Code: CodeDenied, Message: method + ": a webhook token acts only in the bot's rooms and the rooms its call listed"}
		}
	}
	return nil
}

// grantRefusal refuses what a call's token does not allow, as text for a
// program, "<method>: " and why (§4.9.1's convention).
func grantRefusal(method string) *Error {
	return &Error{Code: CodeDenied, Message: method + ": not allowed with a webhook token"}
}

// Service tokens.

// webhooksRevokedLocked removes the webhooks a revoked service token
// registered: their calls would hand out tokens past its revocation.
func (s *Server) webhooksRevokedLocked(u *userState, key [32]byte) {
	for _, p := range s.webhooksOfLocked(u.id) {
		if p.Service == key {
			s.removePushLocked(p)
		}
	}
}

// webhooksRotatedLocked hands the webhooks a service token registered to
// its replacement, so that a new token does not drop them.
func (s *Server) webhooksRotatedLocked(u *userState, from, to [32]byte) {
	for _, p := range s.webhooksOfLocked(u.id) {
		if p.Service == from {
			p.Service = to
			s.pushes.Changed(p)
		}
	}
}

// Owner controls.

// Webhook describes a webhook registration (§4.9.4), as its owner sees it.
type Webhook struct {
	UserID, URL, EndpointID string
	// State is "verifying", "on", "paused", or "failing", and Reason why
	// the latest verification or delivery failed, while it is verifying,
	// failing, or paused because its calls failed (§4.9.1): "verification:
	// " or "delivery: ", and why.
	State, Reason string
	Triggers      []string
	Mode          string
	// ReactionEmojis, ReactionEmojisOnMine, and AllPublicRooms are the
	// filters of the trigger reactions (ext:push_filters): the emoji whose
	// changes it selects on any message, and on the account's own, both
	// nil for every change, and whether it selects in every public room
	// too, joined or not.
	ReactionEmojis       []string
	ReactionEmojisOnMine []string
	AllPublicRooms       bool
}

func describeWebhook(p *pushRegistration) Webhook {
	state, reason := p.StateReason()
	return Webhook{
		UserID: p.User, URL: p.URL, EndpointID: p.EndpointID, State: state, Reason: reason, Triggers: p.Triggers.Names(), Mode: cmp.Or(p.Mode, push.ModeFull),
		ReactionEmojis: slices.Clone(p.Filters.Emojis), ReactionEmojisOnMine: slices.Clone(p.Filters.EmojisOnMine), AllPublicRooms: p.Filters.AllPublicRooms,
	}
}

// Webhooks lists the webhooks of the account userID, by url.
func (h *Host) Webhooks(userID string) []Webhook {
	s := h.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	var list []Webhook
	for _, p := range s.webhooksOfLocked(userID) {
		list = append(list, describeWebhook(p))
	}
	return list
}

// PauseWebhook pauses or resumes the calls to the account's webhook with
// the endpoint ID, keeping its settings: a paused webhook's state is
// "paused", and its call tokens no longer sign in. It reports whether
// there is such a webhook.
func (h *Host) PauseWebhook(userID, endpointID string, paused bool) bool {
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	p := s.pushes.Endpoint(endpointID)
	if p == nil || p.User != userID {
		return false
	}
	s.pauseWebhookLocked(p, paused)
	return true
}

// RemoveWebhook removes the account's webhook with the endpoint ID, and
// reports whether there was one.
func (h *Host) RemoveWebhook(userID, endpointID string) bool {
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	p := s.pushes.Endpoint(endpointID)
	if p == nil || p.User != userID {
		return false
	}
	s.removePushLocked(p)
	return true
}

// webhookRolesChangedLocked follows a change to the roles of u: once it
// may no longer have webhooks (mayHaveWebhookLocked), the connections its call
// tokens signed in close, as their tokens no longer sign in.
func (s *Server) webhookRolesChangedLocked(u *userState) {
	if s.mayHaveWebhookLocked(u) {
		return
	}
	for _, p := range s.webhooksOfLocked(u.id) {
		if h := s.hooks[p.EndpointID]; h != nil {
			s.closeGrantsLocked(h, "token: the account may no longer have a webhook")
		}
	}
}

// pauseWebhookLocked pauses or resumes a webhook's calls. A pause drops
// what waits, a call waiting to be retried included, and closes the
// connections its call tokens signed in. A
// resume also ends a stop of calls that failed for long enough.
func (s *Server) pauseWebhookLocked(p *pushRegistration, paused bool) {
	if p.Paused == paused && (paused || !p.Stopped) {
		return
	}
	p.Paused = paused
	s.pushes.Changed(p)
	h := s.webhookStateLocked(p.EndpointID)
	if paused {
		h.queue, h.since = nil, ""
		// A retry that waits gives up now, not after its wait.
		h.retryNowLocked()
		s.closeGrantsLocked(h, "token: the webhook was paused")
		return
	}
	p.Stopped, h.failingSince = false, time.Time{}
	if !p.Verified {
		s.verifyWebhookLocked(p)
	}
}

// mayWebhookLocked reports whether c may use /webhook: an admin, or an
// account that may register a webhook, not over a call's token.
func (s *Server) mayWebhookLocked(c *client, _ *roomState) bool {
	return c.grant == nil && (s.permitsLocked(c.user, CapManageWebhooks) || s.mayRegisterWebhookLocked(c))
}

// webhookCommand is /webhook (bot.md's owner controls): it lists the
// webhooks of a bot, the caller's own without a mention, and pauses,
// resumes, or removes them. An admin may name any account; others only
// their own.
func (s *Server) webhookCommand(c *client, r *roomState, body *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	action, _ := cutWord(args)
	if strings.HasPrefix(action, "@") {
		action = ""
	}
	target := c.user
	if len(body.Mentions) > 1 {
		return apron.CommandResult{}, invalidParams("Usage: /webhook [pause|resume|remove] [@bot], mentioning at most one account")
	}
	if len(body.Mentions) == 1 {
		target = s.users.Get(body.Mentions[0])
		if target == nil {
			return apron.CommandResult{}, invalidParams("Unknown user @%s", body.Mentions[0])
		}
	}
	if !s.mayWebhookLocked(c, r) {
		return apron.CommandResult{}, &Error{Code: CodeDenied, Message: "Only a bot or an admin can see or change webhooks"}
	}
	if target != c.user && !s.permitsLocked(c.user, CapManageWebhooks) {
		return apron.CommandResult{}, s.refusedLocked(c.user, &Error{Code: CodeDenied, Message: "Only an admin can see or change another account's webhooks"})
	}
	hooks := s.webhooksOfLocked(target.id)
	switch action {
	case "":
	case "pause", "resume":
		for _, p := range hooks {
			s.pauseWebhookLocked(p, action == "pause")
		}
	case "remove":
		for _, p := range hooks {
			s.removePushLocked(p)
		}
		c.enqueue(privateNotice(r.ID(), fmt.Sprintf("Removed %d webhooks of @%s", len(hooks), target.id)))
		return apron.CommandResult{}, nil
	default:
		return apron.CommandResult{}, invalidParams("Usage: /webhook [pause|resume|remove] [@bot]")
	}
	if len(hooks) == 0 {
		c.enqueue(privateNotice(r.ID(), fmt.Sprintf("@%s has no webhook", target.id)))
		return apron.CommandResult{}, nil
	}
	var lines []string
	for _, p := range hooks {
		d := describeWebhook(p)
		line := fmt.Sprintf("- `%s` (%s) is %s. It is called for %s, in %s mode.", d.URL, d.EndpointID, d.State, strings.Join(d.Triggers, ", "), d.Mode)
		switch {
		case d.ReactionEmojis != nil && d.ReactionEmojisOnMine != nil:
			line += fmt.Sprintf(" Its reactions are those that add or remove %s, and on its own messages %s.", strings.Join(d.ReactionEmojis, " "), strings.Join(d.ReactionEmojisOnMine, " "))
		case d.ReactionEmojis != nil:
			line += fmt.Sprintf(" Its reactions are those that add or remove %s.", strings.Join(d.ReactionEmojis, " "))
		case d.ReactionEmojisOnMine != nil:
			line += fmt.Sprintf(" Its reactions are those on its own messages that add or remove %s.", strings.Join(d.ReactionEmojisOnMine, " "))
		}
		if d.AllPublicRooms {
			line += " Its reactions come from every public room, joined or not."
		}
		if d.Reason != "" {
			line += " " + reasonProse(d.Reason)
		}
		lines = append(lines, line)
	}
	c.enqueue(privateNotice(r.ID(), fmt.Sprintf("Webhooks of @%s:\n%s", target.id, strings.Join(lines, "\n"))))
	return apron.CommandResult{}, nil
}

// reasonProse is a registration's reason as /webhook tells it to people:
// "verification: why" as "The latest verification failed (why).", and
// "delivery: why" as the latest delivery's.
func reasonProse(reason string) string {
	subject, why, ok := strings.Cut(reason, ": ")
	if !ok || (subject != "verification" && subject != "delivery") {
		return "It failed (" + reason + ")."
	}
	return fmt.Sprintf("The latest %s failed (%s).", subject, why)
}

// Signing keys.

// webhookKeyEntry names the store entry of the signing key the server made
// itself, kept in the same form as the flag takes.
const webhookKeyKind, webhookKeyID = "meta", "webhook_key"

// openWebhookKeys sets the keys calls are signed with: Config's, else the
// one in the store, else a new one, which the next batch stores.
func (s *Server) openWebhookKeysLocked(stored jsontext.Value) error {
	for _, text := range s.config.WebhookSigningKeys {
		key, err := webhook.ParseKey(text)
		if err != nil {
			return fmt.Errorf("Config.WebhookSigningKeys: %w", err)
		}
		s.hookKeys = append(s.hookKeys, key)
	}
	if len(s.hookKeys) > 0 {
		return nil
	}
	if stored != nil {
		var text string
		if err := json.Unmarshal(stored, &text); err != nil {
			return fmt.Errorf("stored webhook signing key: %w", err)
		}
		key, err := webhook.ParseKey(text)
		if err != nil {
			return fmt.Errorf("stored webhook signing key: %w", err)
		}
		s.hookKeys = []*webhook.Key{key}
		return nil
	}
	key, err := webhook.NewKey()
	if err != nil {
		return err
	}
	s.hookKeys, s.hookKeyDirty = []*webhook.Key{key}, true
	return nil
}

// webhookKeyEntries is the entry of the signing key the server made, once
// it made one (or always, for a snapshot).
func (s *Server) webhookKeyEntries(snapshot bool) []store.Entry {
	if !s.hookKeyDirty && !(snapshot && len(s.config.WebhookSigningKeys) == 0 && len(s.hookKeys) > 0) {
		return nil
	}
	s.hookKeyDirty = false
	return []store.Entry{{Kind: webhookKeyKind, ID: webhookKeyID, Value: encodeJSON(s.hookKeys[0].String())}}
}

// restoredWebhooksLocked drops the restored webhooks whose service token is
// gone.
func (s *Server) restoredWebhooksLocked() {
	for p := range s.pushes.Webhooks() {
		if p.Service != [32]byte{} && s.services.Get(p.Service) == nil {
			defer s.removePushLocked(p)
		}
	}
}

var _ net.Addr = answerAddr{}
