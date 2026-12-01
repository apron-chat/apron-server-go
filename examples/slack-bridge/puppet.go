package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

// Posting on Slack as the person: what someone here posts goes to Slack
// as their own Slack user, with a user token of theirs, once they connect
// their Slack account (/slack connect), rather than as the app with their
// name.

// userScopes are the scopes of the user token /slack connect asks Slack
// for: to post, edit, and delete their messages, and to react, as them.
const userScopes = "chat:write,reactions:write"

// connectState starts the state that /slack connect's sign-in carries,
// which tells its end at the callback, which Sign in with Slack shares,
// from a claim's. The rest is a claim's state (bridge.Claims.Begin).
const connectState = "connect."

// tokenPrefix starts the keys of the people's user tokens in
// Host.Secrets, each tokenPrefix, the person's user_id, a space, and the
// workspace's ID: one token of each person in each workspace.
const tokenPrefix = "token "

// noticePrefix starts the store keys of a notice for a person who had no
// connection open when the bridge told them something, which the bridge
// shows them when they next post, or run /slack.
const noticePrefix = "notice "

// metadataType is the event_type of the metadata (Slack's message
// metadata) each message the bridge posts to Slack carries, whose
// event_payload names the bridge (instance) and the message here: the
// events of those Slack sends back are the bridge's own, which it drops.
const metadataType = "apron_bridge"

// instanceKey is the store key of the bridge's instance, a random ID it
// makes at its first start.
const instanceKey = "instance"

// userToken is a person's user token on Slack, from OAuth v2, sealed in
// Host.Secrets as JSON: the token, with its refresh token and expiry,
// when the Slack app rotates its tokens, and the Slack user it is of.
type userToken struct {
	Token   string `json:"token"`
	Refresh string `json:"refresh,omitempty"`
	// Expires is when Token expires, in Unix milliseconds, 0 for never.
	Expires int64  `json:"expires,omitempty"`
	Team    string `json:"team"`
	User    string `json:"user"`
	// Granted is set once the bridge saw the person grant the link: a
	// token of someone who granted it and does no more, as a restart
	// finds, is one whose revocation the bridge missed (reconcile).
	Granted bool `json:"granted,omitempty"`
}

func tokenKey(userID, team string) string { return tokenPrefix + userID + " " + team }

// oauthAnswer is the answer of oauth.v2.access: a user token is in
// authed_user for a code, and at the top for a refresh.
type oauthAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Team         struct {
		ID string `json:"id"`
	} `json:"team"`
	AuthedUser struct {
		ID           string `json:"id"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	} `json:"authed_user"`
}

// expiry is when a token that expires in seconds does, in Unix
// milliseconds, 0 for one that does not.
func expiry(seconds int64) int64 {
	if seconds <= 0 {
		return 0
	}
	return time.Now().Add(time.Duration(seconds) * time.Second).UnixMilli()
}

// loadInstance reads the bridge's instance ID, made at its first start.
func (b *Bridge) loadInstance() error {
	kv := b.host.Store()
	if ok, err := kv.Get(instanceKey, &b.instance); err != nil || ok && b.instance != "" {
		return err
	}
	b.instance = rand.Text()
	return kv.Put(instanceKey, b.instance)
}

// metadata is the message metadata of what the bridge posts for the
// message id: Slack sends it back with each event of the message, which
// tells it as the bridge's own.
func (b *Bridge) metadata(id apron.LogID) string {
	type payload struct {
		Server    string `json:"server"`
		MessageID string `json:"message_id"`
	}
	raw, _ := json.Marshal(struct {
		EventType    string  `json:"event_type"`
		EventPayload payload `json:"event_payload"`
	}{metadataType, payload{b.instance, id.String()}})
	return string(raw)
}

// slackMetadata is the metadata of a message on Slack, as its events
// carry it.
type slackMetadata struct {
	EventType    string `json:"event_type"`
	EventPayload struct {
		Server string `json:"server"`
	} `json:"event_payload"`
}

// mine reports whether metadata is that of what the bridge posted.
func (b *Bridge) mine(metadata *slackMetadata) bool {
	return metadata != nil && metadata.EventType == metadataType && metadata.EventPayload.Server == b.instance
}

// Tokens.

// token is the person userID's user token in the app's workspace, or nil
// when they have not connected one, or the server has no key to seal it
// with.
func (b *Bridge) token(ctx context.Context, userID string) (*userToken, error) {
	if userID == "" || strings.HasPrefix(userID, "~") {
		return nil, nil
	}
	self, err := b.self(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := b.readToken(tokenKey(userID, self.TeamID))
	if tok == nil || err != nil {
		return nil, err
	}
	if !tok.Granted && b.link.Delegated(userID) {
		tok.Granted = true
		if err := b.saveToken(userID, tok); err != nil {
			return nil, err
		}
	}
	return tok, nil
}

// readToken reads the token under key, nil if there is none, or none
// that opens, which it logs.
func (b *Bridge) readToken(key string) (*userToken, error) {
	value, ok, err := b.host.Secrets().Get(key)
	switch {
	case errors.Is(err, aprond.ErrNoSecretKey) || err == nil && !ok:
		return nil, nil
	case err != nil:
		b.host.Logger().Warn("a Slack token does not open; posting as the app", "key", key, "error", err)
		return nil, nil
	}
	var tok userToken
	if err := json.Unmarshal([]byte(value), &tok); err != nil || tok.Token == "" {
		b.host.Logger().Warn("a Slack token is not one", "key", key, "error", err)
		return nil, nil
	}
	return &tok, nil
}

// tokensOf are the person userID's tokens, of any workspace.
func (b *Bridge) tokensOf(userID string) []*userToken {
	var tokens []*userToken
	for _, key := range b.host.Secrets().Keys(tokenPrefix + userID + " ") {
		if tok, _ := b.readToken(key); tok != nil {
			tokens = append(tokens, tok)
		}
	}
	return tokens
}

// saveToken keeps the person's token, sealed.
func (b *Bridge) saveToken(userID string, tok *userToken) error {
	raw, err := json.Marshal(tok)
	if err != nil {
		return err
	}
	return b.host.Secrets().Set(tokenKey(userID, tok.Team), string(raw))
}

// callAs calls a method of Slack's Web API as the person userID, with
// their token tok, which it refreshes first when it expired, or Slack
// says so (token_expired), if the app rotates tokens. A token Slack
// refuses is an error that bridge.Unauthorized wraps.
func (b *Bridge) callAs(ctx context.Context, userID string, tok *userToken, method string, params url.Values, result any) error {
	if tok.Refresh != "" && tok.Expires > 0 && time.Now().UnixMilli() >= tok.Expires-time.Minute.Milliseconds() {
		if err := b.refresh(ctx, userID, tok); err != nil {
			return err
		}
	}
	err := b.call(ctx, method, "Bearer "+tok.Token, params, result)
	if isCode(err, "token_expired") && tok.Refresh != "" {
		if err := b.refresh(ctx, userID, tok); err != nil {
			return err
		}
		err = b.call(ctx, method, "Bearer "+tok.Token, params, result)
	}
	return err
}

// refresh gets the person a new token with tok's refresh token
// (oauth.v2.access), and keeps it: a refresh Slack refuses is
// bridge.Unauthorized, as the token is of no more use.
func (b *Bridge) refresh(ctx context.Context, userID string, tok *userToken) error {
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	var answer oauthAnswer
	err := b.call(ctx, "oauth.v2.access", "", url.Values{
		"client_id": {b.Settings.ClientID}, "client_secret": {b.Settings.ClientSecret},
		"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh},
	}, &answer)
	if _, refused := errors.AsType[*slackError](err); refused && !isCode(err, "ratelimited") && !bridge.IsUnauthorized(err) {
		err = bridge.Unauthorized(err)
	}
	if err != nil {
		return err
	}
	access, refresh, expires := answer.AccessToken, answer.RefreshToken, answer.ExpiresIn
	if access == "" {
		access, refresh, expires = answer.AuthedUser.AccessToken, answer.AuthedUser.RefreshToken, answer.AuthedUser.ExpiresIn
	}
	if access == "" {
		return bridge.Unauthorized(errors.New("slack: oauth.v2.access: a refresh gave no token"))
	}
	tok.Token, tok.Refresh, tok.Expires = access, cmp.Or(refresh, tok.Refresh), expiry(expires)
	return b.saveToken(userID, tok)
}

// dropToken forgets a token Slack refused, such as one the person
// revoked on Slack, and tells them that what they post goes as the
// app's again.
func (b *Bridge) dropToken(userID string, tok *userToken, cause error) {
	b.host.Logger().Warn("Slack refuses a person's token; posting as the app", "user", userID, "error", cause)
	if err := b.host.Secrets().Delete(tokenKey(userID, tok.Team)); err != nil {
		b.host.Logger().Error("forgetting a refused Slack token", "user", userID, "error", err)
	}
	code := "it refused it"
	if failed, ok := errors.AsType[*slackError](cause); ok {
		code = "`" + failed.code + "`"
	}
	b.tell(userID, "Slack no longer takes your token ("+code+"), so what you post here goes to Slack as the app again, with your name. Run `/slack connect` to post there as you again.")
}

// disconnect revokes the person's token on Slack (auth.revoke), and
// forgets it, also if Slack could not be asked: no one else holds it.
func (b *Bridge) disconnect(ctx context.Context, userID string, tok *userToken) error {
	if err := b.call(ctx, "auth.revoke", "Bearer "+tok.Token, url.Values{}, nil); err != nil && !bridge.IsUnauthorized(err) {
		b.host.Logger().Warn("revoking a Slack token", "user", userID, "error", err)
	}
	return b.host.Secrets().Delete(tokenKey(userID, tok.Team))
}

// disconnectAll disconnects each of the person's tokens.
func (b *Bridge) disconnectAll(ctx context.Context, userID string) error {
	var errs []error
	for _, tok := range b.tokensOf(userID) {
		errs = append(errs, b.disconnect(ctx, userID, tok))
	}
	return errors.Join(errs...)
}

// reconcile, at the start, disconnects the tokens of what the bridge
// missed while it was stopped: the claim of whose Slack user ended, and
// those of people who granted the link and do no more, a revocation
// OnRevoke did not hand it.
func (b *Bridge) reconcile(ctx context.Context) {
	for _, key := range b.host.Secrets().Keys(tokenPrefix) {
		userID, _, _ := strings.Cut(strings.TrimPrefix(key, tokenPrefix), " ")
		tok, _ := b.readToken(key)
		if tok == nil {
			continue
		}
		owner, claimed := b.claims.Owner(remoteID(tok.Team, tok.User))
		if claimed && owner == userID && (!tok.Granted || b.link.Delegated(userID)) {
			continue
		}
		if err := b.disconnect(ctx, userID, tok); err != nil {
			b.host.Logger().Warn("disconnecting a Slack token at the start", "user", userID, "error", err)
		}
	}
}

// Telling the person.

// tell sends the person a ~private notice in the bridged room, or, when
// they have no connection open, keeps it until they next post or run
// /slack (pendingNotice).
func (b *Bridge) tell(userID, text string) {
	if b.host.Notice(userID, b.Settings.Room, text) {
		return
	}
	if err := b.host.Store().Put(noticePrefix+userID, text); err != nil {
		b.host.Logger().Warn("keeping a notice", "user", userID, "error", err)
	}
}

// pendingNotice is the notice that waits for the person, which it lets
// go of, if show shows it.
func (b *Bridge) pendingNotice(userID string, show func(text string) bool) {
	kv := b.host.Store()
	var text string
	if ok, _ := kv.Get(noticePrefix+userID, &text); ok && show(text) {
		_ = kv.Delete(noticePrefix + userID)
	}
}

// Echoes: what the bridge posts with a person's token comes back from
// Slack as theirs, maybe before Slack answered the bridge.

// sending counts a send to Slack as the Slack user remote under way, until
// done, once what it sent is recorded (Link.Record).
func (b *Bridge) sending(remote string) (done func()) {
	b.mu.Lock()
	b.inflight[remote]++
	b.mu.Unlock()
	return sync.OnceFunc(func() {
		b.mu.Lock()
		if b.inflight[remote]--; b.inflight[remote] <= 0 {
			delete(b.inflight, remote)
		}
		b.mu.Unlock()
	})
}

// settle waits while the bridge sends to Slack as the Slack user remote,
// up to half a minute, so that a message of theirs that Slack sends
// before it answered the bridge's post of it is in the index once the
// bridge looks it up.
func (b *Bridge) settle(ctx context.Context, remote string) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		b.mu.Lock()
		busy := b.inflight[remote] > 0
		b.mu.Unlock()
		if !busy {
			return
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}

// echoKey names a reaction the bridge sends as the Slack user user, whose
// event it then drops: Slack's reaction events carry no metadata.
func echoKey(ts, name, user string, added bool) string {
	name, _, _ = strings.Cut(name, "::")
	return fmt.Sprintf("%s %s %s %t", ts, name, user, added)
}

// expectEcho notes that Slack will send the event of key, within a
// minute, which echoed takes once.
func (b *Bridge) expectEcho(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for k, until := range b.echoes {
		if now.After(until) {
			delete(b.echoes, k)
		}
	}
	b.echoes[key] = now.Add(time.Minute)
}

func (b *Bridge) forgetEcho(key string) {
	b.mu.Lock()
	delete(b.echoes, key)
	b.mu.Unlock()
}

// echoed reports whether the event of key is one the bridge expected,
// once.
func (b *Bridge) echoed(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.echoes[key]
	delete(b.echoes, key)
	return ok && time.Now().Before(until)
}

// Sending as the person.

// sendAs calls a method of Slack's Web API that changes a message of the
// person userID's, such as chat.update, through the outbox: with their
// token, if they connected one, and else, or when Slack says the message
// is not theirs, such as one the app posted before they connected, as the
// app. An error of done, such as message_not_found for a deletion, is no
// error.
func (b *Bridge) sendAs(ctx context.Context, userID, method string, params url.Values, done ...string) error {
	tok, err := b.token(ctx, userID)
	if err != nil {
		return err
	}
	return b.outbox.Send(ctx, b.Settings.Channel, func(ctx context.Context) error {
		if tok != nil {
			err := b.callAs(ctx, userID, tok, method, params, nil)
			switch {
			case err == nil:
				return nil
			case bridge.IsUnauthorized(err):
				b.dropToken(userID, tok, err)
				tok = nil
			case isCode(err, "cant_update_message", "cant_delete_message", "message_not_found"):
				// Not theirs: the app's.
			case isCode(err, done...):
				return nil
			default:
				return err
			}
		}
		err := b.api(ctx, method, params, nil)
		if isCode(err, done...) {
			b.host.Logger().Info("Slack did not take a change of a message", "method", method, "error", err)
			return nil
		}
		return err
	})
}

// reactAs shows the change of the person userID's reactions on the
// message ts from before to after as their own, with their token, and
// reports whether it did: not when Slack refused the token, which it
// drops, so that the app shows their reactions instead.
func (b *Bridge) reactAs(ctx context.Context, userID string, tok *userToken, ts string, before, after []string) (bool, error) {
	type change struct {
		emoji string
		add   bool
	}
	var changes []change
	for _, emoji := range after {
		if !slices.Contains(before, emoji) {
			changes = append(changes, change{emoji, true})
		}
	}
	for _, emoji := range before {
		if !slices.Contains(after, emoji) {
			changes = append(changes, change{emoji, false})
		}
	}
	for _, c := range changes {
		name := slackName(c.emoji)
		if name == "" {
			continue
		}
		method, done := "reactions.add", "already_reacted"
		if !c.add {
			method, done = "reactions.remove", "no_reaction"
		}
		// Slack's event of it may come before its answer.
		key := echoKey(ts, name, tok.User, c.add)
		b.expectEcho(key)
		err := b.outbox.Send(ctx, b.Settings.Channel, func(ctx context.Context) error {
			return b.callAs(ctx, userID, tok, method, url.Values{"channel": {b.Settings.Channel}, "timestamp": {ts}, "name": {name}}, nil)
		})
		if err != nil {
			b.forgetEcho(key)
		}
		switch {
		case err == nil, isCode(err, done):
		case bridge.IsUnauthorized(err):
			b.dropToken(userID, tok, err)
			return false, nil
		default:
			return false, err
		}
	}
	return true, nil
}

// isCode reports whether err is a Slack error of one of codes.
func isCode(err error, codes ...string) bool {
	failed, ok := errors.AsType[*slackError](err)
	return ok && slices.Contains(codes, failed.code)
}

// Commands.

// roomName is how the bridged room is named to people here.
func (b *Bridge) roomName() string {
	if room, ok := b.host.Room(b.Settings.Room); ok && room.Title != "" {
		return room.Title
	}
	return b.Settings.Room
}

// connect gives the person a link to connect their Slack account: an
// OAuth v2 sign-in for a user token, whose end (connected) keeps it.
func (b *Bridge) connect(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	if _, _, err := b.host.Secrets().Get(tokenPrefix); errors.Is(err, aprond.ErrNoSecretKey) {
		return nil, aprond.InvalidParams("Connecting a Slack account takes a key to seal its token with, which the server's operator has not set (--secret-key)")
	}
	state, err := b.claims.Begin(call.User.ID, call.Room.ID)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"client_id":    {b.Settings.ClientID},
		"user_scope":   {userScopes},
		"state":        {connectState + state},
		"redirect_uri": {b.Settings.RedirectURL},
	}
	if self, err := b.self(ctx); err == nil {
		query.Set("team", self.TeamID)
	}
	link := strings.TrimSuffix(b.Settings.Slack, "/") + "/oauth/v2/authorize?" + query.Encode()
	call.Notice(fmt.Sprintf("Once you [connect your Slack account](%s), within ten minutes, your messages in %s here appear in its Slack channel as you: "+
		"posted by your own Slack account, with your Slack name and picture, rather than by the app with your name here. "+
		"Your edits, deletions, and reactions here go to Slack as yours too. Slack asks you to allow it; `/slack disconnect` undoes it.", link, b.roomName()))
	return nil, nil
}

// disconnectCommand revokes the person's tokens, on Slack too.
func (b *Bridge) disconnectCommand(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	b.pendingNotice(call.User.ID, func(string) bool { return true })
	if len(b.tokensOf(call.User.ID)) == 0 {
		return nil, aprond.InvalidParams("You have not connected a Slack account")
	}
	if err := b.disconnectAll(ctx, call.User.ID); err != nil {
		return nil, err
	}
	text := "You disconnected your Slack account: what you post here goes to Slack as the app again, with your name."
	if len(b.claims.IDs(call.User.ID)) > 0 {
		text += " What you say on Slack is still posted here as you, while you let the bridge; `/slack unclaim` ends that."
	}
	call.Notice(text)
	return nil, nil
}

// status tells the person what of theirs is connected.
func (b *Bridge) status(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	userID := call.User.ID
	b.pendingNotice(userID, func(text string) bool { call.Notice(text); return true })
	var lines []string
	for _, id := range b.claims.IDs(userID) {
		if b.link.Delegated(userID) {
			lines = append(lines, "- You claimed the Slack user "+strings.ToUpper(id)+": what they say on Slack is posted here as you.")
		} else {
			lines = append(lines, "- You claimed the Slack user "+strings.ToUpper(id)+": once you run `/delegate "+address+"`, what they say on Slack is posted here as you.")
		}
	}
	tokens := b.tokensOf(userID)
	for _, tok := range tokens {
		lines = append(lines, "- Your Slack account "+remoteID(tok.Team, tok.User)+" is connected: what you post in "+b.roomName()+" here appears on Slack as you. `/slack disconnect` undoes it.")
	}
	if len(tokens) == 0 {
		lines = append(lines, "- No Slack account of yours is connected: what you post here goes to Slack as the app, with your name. `/slack connect` posts it as you.")
	}
	call.Notice(strings.Join(lines, "\n"))
	return nil, nil
}

// connected is the end of /slack connect's sign-in: it redeems the code
// for the person's user token (oauth.v2.access), records the Slack user it
// is of as theirs (Claims.Complete), as the sign-in proved it, and keeps
// the token, sealed. A token it does not keep it revokes.
func (b *Bridge) connected(w http.ResponseWriter, r *http.Request, state, code string) {
	ctx := r.Context()
	var answer oauthAnswer
	err := b.call(ctx, "oauth.v2.access", "", url.Values{
		"client_id": {b.Settings.ClientID}, "client_secret": {b.Settings.ClientSecret},
		"code": {code}, "redirect_uri": {b.Settings.RedirectURL},
	}, &answer)
	user := answer.AuthedUser
	if err == nil && (user.AccessToken == "" || user.ID == "" || answer.Team.ID == "") {
		err = errors.New("slack: oauth.v2.access gave no user token")
	}
	if err != nil {
		b.host.Logger().Error("connecting a Slack account", "error", err)
		http.Error(w, "Slack gave no token; try /slack connect again.", http.StatusBadGateway)
		return
	}
	tok := &userToken{Token: user.AccessToken, Refresh: user.RefreshToken, Expires: expiry(user.ExpiresIn), Team: answer.Team.ID, User: user.ID}
	fail := func(text string, status int) {
		if err := b.call(ctx, "auth.revoke", "Bearer "+tok.Token, url.Values{}, nil); err != nil {
			b.host.Logger().Warn("revoking a token not kept", "error", err)
		}
		http.Error(w, text, status)
	}
	if self, err := b.self(ctx); err == nil && self.TeamID != tok.Team {
		fail("You connected another Slack workspace than the bridge's.", http.StatusForbidden)
		return
	}
	id := remoteID(tok.Team, tok.User)
	before, _ := b.claims.Owner(id)
	userID, err := b.claims.Complete(ctx, state, id)
	if errors.Is(err, bridge.ErrUnknownState) {
		fail("This sign-in expired, or was used; try /slack connect again.", http.StatusBadRequest)
		return
	}
	if owner, _ := b.claims.Owner(id); owner != userID {
		b.host.Logger().Error("claiming a Slack user", "error", err)
		fail("The connection was not recorded; try again.", http.StatusServiceUnavailable)
		return
	} else if err != nil && !errors.Is(err, aprond.ErrDelegationDisabled) {
		// Claimed: only the ask to grant the link failed.
		b.host.Logger().Warn("asking for a grant", "user", userID, "error", err)
	}
	// The Slack user is this person's now, and their token theirs alone.
	if before != "" && before != userID {
		for _, old := range b.tokensOf(before) {
			if remoteID(old.Team, old.User) == id {
				_ = b.disconnect(ctx, before, old)
			}
		}
	}
	if old, _ := b.readToken(tokenKey(userID, tok.Team)); old != nil && old.Token != tok.Token {
		_ = b.disconnect(ctx, userID, old)
	}
	tok.Granted = b.link.Delegated(userID)
	if err := b.saveToken(userID, tok); err != nil {
		b.host.Logger().Error("keeping a Slack token", "user", userID, "error", err)
		fail("The token was not kept; try again.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "You connected your Slack account: what you post in "+b.roomName()+" now appears on Slack as you. Back in the chat, /slack disconnect undoes it.\n")
}
