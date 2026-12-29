package aprond

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron/ext/pushfilters"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/messages"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
)

const (
	maxPushTextRunes = 1000
	maxPushesPerUser = push.MaxPerUser
	maxPushURLBytes  = 512
	// maxPushPayloadBytes bounds the JSON payload of a webpush push
	// (§4.9.3).
	maxPushPayloadBytes = 2048
	// maxTriggers and maxTriggerBytes bound the trigger names a server
	// reads: those beyond the first maxTriggers, and longer ones, are
	// ignored.
	maxTriggers     = 16
	maxTriggerBytes = 64
	// pushExpiry is how long a webpush registration lasts unless
	// registered again (§4.9.3, push.Expiry). pushSweepInterval is how
	// often expired registrations are looked for.
	pushExpiry        = push.Expiry
	pushSweepInterval = time.Hour
	// maxPushesPerUserDay bounds the pushes delivered to one user in a UTC
	// day, counting only those the endpoint accepted (2xx).
	maxPushesPerUserDay = 1000
)

// pushRegistration is one push endpoint of a user (§4.9), and triggers a
// set of triggers (§4.9.2, push).
type (
	pushRegistration = push.Registration
	triggers         = push.Triggers
)

const (
	triggerMentions = push.Mentions
	triggerReplies  = push.Replies
	triggerPrivate  = push.Private
	triggerJoined   = push.Joined
	triggerRecords  = push.Records
	// triggerReactions is a webhook's alone (webhookReactionLocked).
	triggerReactions = push.Reactions
	urgentTriggers   = push.Urgent
)

// pushResult is a push_register result (§4.9.1): the registration's state,
// and its reason while something is wrong; a webhook's carries its
// endpoint_id too (§4.9.4).
type pushResult struct {
	EndpointID string `json:"endpoint_id,omitzero"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitzero"`
}

// resultOf is a registration's push_register result.
func resultOf(p *pushRegistration) pushResult {
	state, reason := p.StateReason()
	return pushResult{EndpointID: p.EndpointID, State: state, Reason: reason}
}

// pushIDPattern is the shape of a client's push_id (§4.9.3).
var pushIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// removePushLocked forgets a registration, if it is still the one kept. A
// user left without registrations has no unread counts kept. A webhook's
// calls stop, and the connections its call tokens signed in close.
func (s *Server) removePushLocked(p *pushRegistration) {
	s.mustHoldLock()
	if !s.pushes.Remove(p) {
		return
	}
	if p.Kind == push.Webhook {
		s.webhookRemovedLocked(p)
	}
	if s.pushes.Count(p.User) > 0 {
		return
	}
	if u := s.users.Get(p.User); u != nil {
		u.unread = nil
	}
}

// offersKind reports whether server.push offers a push kind (§4.9.1):
// webpush with a VAPID key, and webhook unless Config.DisableWebhooks.
func (s *Server) offersKind(kind string) bool {
	switch kind {
	case push.WebPush:
		return s.push.VAPID != nil
	case push.Webhook:
		return !s.config.DisableWebhooks
	}
	return false
}

// registerPush records a push endpoint for the caller (§4.9.1): a webpush
// subscription with its keys (§4.9.3), or a webhook (§4.9.4,
// registerWebhookLocked). A user has one registration for each url, of
// any kind: registering a url again replaces the caller's registration of
// it, also one of another kind, and renews it, keeping the state of one
// of the same kind; other users' registrations of the same url are their
// own. A user holds at most maxPushesPerUser: another replaces the one
// least recently registered. The result is the registration's state and
// reason (resultOf), and a webhook's endpoint_id.
func (s *Server) registerPush(c *client, r *server.Request, reply server.Reply[any]) *Error {
	if !c.delegation.manages() {
		// What the extension registered would go on waking an endpoint
		// once the extension may no longer act as the user.
		return delegateRefusal()
	}
	d := r.Decoder()
	kind := d.String("kind", required)
	if d.Err() == nil && !s.offersKind(kind) {
		d.Fail(invalidParams("Unknown push kind %q; this server offers %s", kind, strings.Join(s.offeredKinds(), " and ")))
	}
	if d.Err() == nil && kind != push.Webhook {
		// One the access policy refuses push is told so before the rest of
		// its registration is checked, which it could not use; and again
		// below, as the policy may change meanwhile.
		s.mu.RLock()
		var refusal *Error
		if !s.permitsLocked(c.user, CapPush) {
			refusal = s.refusedLocked(c.user, Denied("You may not register for push on this server"))
		}
		s.mu.RUnlock()
		if refusal != nil {
			return refusal
		}
	}
	endpoint := d.String("url", required)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	if c.service != [32]byte{} && kind != push.Webhook {
		// A service token's client is a program, which webpush does not
		// wake; a registration would outlive the token's revocation.
		return &Error{Code: CodeDenied, Message: "A service token's connection registers only a webhook"}
	}
	var problem string
	if link := c.user.Link; link != "" && kind == push.Webhook {
		endpoint, problem = linkWebhookURL(endpoint, link)
	} else {
		endpoint, problem = webpush.CheckURL(endpoint, s.config.AllowInsecurePush)
	}
	if problem != "" {
		return invalidParams("%s", problem)
	}
	if len(endpoint) > maxPushURLBytes {
		return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("url is at most %d bytes", maxPushURLBytes)}
	}
	// Triggers the server does not support for the kind are ignored, and a
	// list left with none is invalid_params (§4.9.2).
	supported := push.Supported(kind)
	chosen := push.Default(kind) & supported
	if raw, has := r.Fields().Get("triggers"); has {
		var names []string
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &names) != nil || names == nil {
			return invalidParams("triggers must be an array of trigger names")
		}
		// Past the bounds, names are ignored like unknown triggers.
		names = names[:min(len(names), maxTriggers)]
		names = slices.DeleteFunc(names, func(name string) bool { return len(name) > maxTriggerBytes })
		chosen = push.ParseTriggers(names) & supported
		if chosen == 0 {
			return invalidParams("triggers has none of the triggers this server supports for %s: %s", kind, strings.Join(supported.Names(), ", "))
		}
	}
	filters, err := parsePushFilters(r, chosen)
	if err != nil {
		return err
	}
	if kind == push.Webhook {
		return s.registerWebhook(c, r, reply, endpoint, chosen, filters)
	}
	pushID, keys, err := parseWebPushParams(r)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.unlock()
	if c.conn.Closing() {
		return connectionClosing()
	}
	u := c.user
	if !s.permitsLocked(u, CapPush) {
		return s.refusedLocked(u, Denied("You may not register for push on this server"))
	}
	now := time.Now()
	s.expirePushesLocked(u, now)
	s.makeRoomForPushLocked(u, endpoint)
	p := push.New(pushRegistration{
		User: u.id, Kind: push.WebPush, URL: endpoint, PushID: pushID, Device: c.device, Session: c.sessionKeyLocked(),
		Keys: keys, Triggers: chosen, Renewed: now,
	})
	if old := s.pushes.Get(u.id, endpoint); old != nil {
		// Registering again with the same url and kind keeps the state
		// (§4.9.1), and the unread count the url was last pushed.
		if old.Kind == push.WebPush {
			p.Failing, p.Reason = old.Failing, old.Reason
			p.Unread, p.UnreadSent = old.Unread, old.UnreadSent
		}
		s.removePushLocked(old)
	}
	s.pushes.Add(p)
	_ = reply.Send(resultOf(p))
	return nil
}

// maxFilterEmojis bounds the emoji of a filter emojis (ext:push_filters),
// as many as a reaction set holds.
const maxFilterEmojis = messages.MaxDistinctEmoji

// parsePushFilters reads push_register's params.ext.push_filters
// (ext:push_filters): the filters of the trigger reactions, emojis,
// emojis_on_mine, and all_public_rooms, which apply only while the
// registration has that trigger. A registration depends on each of its
// filters: one that the server does not apply, such as one it does not
// know, or one of a trigger the registration does not have, such as
// reactions for webpush, which does not support it, fails it with
// invalid_params. The emojis are kept fully qualified, as reaction sets are (§4.7). Who may have
// all_public_rooms is the server's policy (registerWebhook).
func parsePushFilters(r *server.Request, chosen triggers) (push.Filters, *Error) {
	raw, has := r.Fields().Get("ext")
	if !has {
		return push.Filters{}, nil
	}
	var ext map[string]jsontext.Value
	if json.Unmarshal(raw, &ext) != nil {
		// An ext that is not an object holds no filter: push_register
		// ignores it, as it does any other field it does not read.
		return push.Filters{}, nil
	}
	rawFilters, has := ext[pushfilters.Key]
	if !has {
		return push.Filters{}, nil
	}
	filters, keyed, problem := push.ParseFilters(rawFilters)
	if problem != "" {
		return push.Filters{}, invalidParams("%s", problem)
	}
	// A trigger's key fails the registration without the trigger even
	// when it filters nothing, as {"reactions":{"all_public_rooms":false}}
	// does, the same as one that does.
	if missing := keyed &^ chosen; missing != 0 {
		return push.Filters{}, invalidParams("ext.push_filters has filters of %s, which the registration's triggers do not have, so the server would not apply them", strings.Join(missing.Names(), " and "))
	}
	for _, filter := range []struct {
		key    string
		emojis *[]string
	}{{"emojis", &filters.Emojis}, {"emojis_on_mine", &filters.EmojisOnMine}} {
		if *filter.emojis == nil {
			continue
		}
		if len(*filter.emojis) > maxFilterEmojis {
			return push.Filters{}, invalidParams("ext.push_filters.reactions.%s holds at most %d emoji", filter.key, maxFilterEmojis)
		}
		emojis, err := messages.Emojis(*filter.emojis)
		if err != nil && err.Code == CodeInvalidParams {
			return push.Filters{}, invalidParams("ext.push_filters.reactions.%s must be non-empty strings", filter.key)
		}
		if err != nil {
			return push.Filters{}, err
		}
		*filter.emojis = emojis
	}
	return filters, nil
}

// parseWebPushParams reads a webpush registration's push_id, optional, and
// subscription_keys, required (§4.9.3).
func parseWebPushParams(r *server.Request) (string, *webpush.Keys, *Error) {
	d := r.Decoder()
	pushID := d.String("push_id", optional)
	if err := paramError(d.Err()); err != nil {
		return "", nil, err
	}
	if d.Has("push_id") && !pushIDPattern.MatchString(pushID) {
		return "", nil, invalidParams("push_id is 1 to 64 letters, digits, _ or -")
	}
	keys, err := parseKeysParam(r)
	if err != nil {
		return "", nil, err
	}
	if keys == nil {
		return "", nil, invalidParams("A webpush registration needs subscription_keys with p256dh and auth")
	}
	return pushID, keys, nil
}

// offeredKinds lists the push kinds server.push offers.
func (s *Server) offeredKinds() []string {
	var kinds []string
	for _, kind := range []string{push.WebPush, push.Webhook} {
		if s.offersKind(kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// makeRoomForPushLocked removes u's registration least recently registered
// when u holds maxPushesPerUser and endpoint is not one of them.
func (s *Server) makeRoomForPushLocked(u *userState, endpoint string) {
	if s.pushes.Get(u.id, endpoint) == nil && s.pushes.Count(u.id) >= maxPushesPerUser {
		s.removePushLocked(s.pushes.Oldest(u.id))
	}
}

// parseKeysParam reads a webpush registration's subscription_keys
// (§4.9.3).
func parseKeysParam(r *server.Request) (*webpush.Keys, *Error) {
	d := r.Decoder()
	raw := d.Object("subscription_keys", optional)
	if d.Err() != nil {
		return nil, invalidParams("subscription_keys must be an object with p256dh and auth")
	}
	if !d.Has("subscription_keys") {
		return nil, nil
	}
	p256dh, err := parseString(raw, "p256dh", required)
	if err != nil {
		return nil, invalidParams("subscription_keys.p256dh must be a string")
	}
	auth, err := parseString(raw, "auth", required)
	if err != nil {
		return nil, invalidParams("subscription_keys.auth must be a string")
	}
	keys, problem := webpush.ParseKeys(p256dh, auth)
	if problem != nil {
		return nil, invalidParams("subscription_keys.%s", problem.Error())
	}
	return &keys, nil
}

// unregisterPush removes the caller's registration of a url, of any kind;
// an unknown url is already unregistered (§4.9.1). Without url, kind
// removes every registration of the caller's of that kind, which an
// unknown kind has none of; with url, kind is ignored. Neither is
// invalid_params, so that a forgotten url never removes everything. An
// extension acting as the person may not remove by kind, and a service
// token that may not manage its account removes by kind only what it
// registered. It answers {} once they are gone.
func (s *Server) unregisterPush(c *client, r *server.Request, reply server.Reply[any]) *Error {
	d := r.Decoder()
	endpoint := d.String("url", optional)
	kind := d.String("kind", optional)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	hasURL := d.Has("url")
	if !hasURL && !d.Has("kind") {
		return invalidParams("push_unregister: url or kind is required")
	}
	if normalized, problem := webpush.NormalizeURL(endpoint); hasURL && problem == "" {
		endpoint = normalized
	}
	s.mu.Lock()
	defer s.unlock()
	if hasURL {
		if registration := s.pushes.Get(c.user.id, endpoint); registration != nil {
			s.removePushLocked(registration)
		}
		return nil
	}
	// Every registration of a kind is the account's to remove, as
	// registering is (registerPush): not an extension's acting as the
	// person. A service token that may not manage its account removes only
	// those it registered itself, not the endpoints of the account's other
	// tokens and sign-ins.
	if !c.delegation.manages() {
		return &Error{Code: CodeDenied, Message: "push_unregister: an extension acting as this account removes a registration only by url"}
	}
	restricted := c.restrictedService()
	for _, registration := range s.pushes.Of(c.user.id) {
		if registration.Kind == kind && (!restricted || registration.Service == c.service) {
			s.removePushLocked(registration)
		}
	}
	return nil
}

// expirePushesLocked forgets the user's webpush registrations that were not
// registered again within pushExpiry.
func (s *Server) expirePushesLocked(u *userState, now time.Time) {
	for _, p := range s.pushes.Of(u.id) {
		if !p.Live(now) {
			s.removePushLocked(p)
		}
	}
}

// sweepPushes forgets expired registrations every pushSweepInterval until
// the server shuts down, so the store drops them though their users stay
// away.
func (s *Server) sweepPushes() {
	ticker := time.NewTicker(pushSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopped:
			return
		case <-ticker.C:
			s.mu.Lock()
			for _, p := range s.pushes.Expired(time.Now()) {
				s.removePushLocked(p)
			}
			s.unlock()
		}
	}
}

// wakeLocked pushes a message to the users whose triggers it matches
// (§4.9.2). previous is the snapshot the save replaced, nil for a new
// message.
//
// A new message matches mentions for the users its body.mentions lists
// and replies for the author of the message it replies to, in any room
// they can see, joined for the room's members, and, in a private room or a
// thread of one, private for the users who joined every private room on
// the way up, members of the thread or not. An edit matches only mentions,
// for the users it adds to body.mentions. A user's own message matches no
// trigger of theirs but records, which the log's records match
// (webhookRecordLocked).
//
// Each matched user's webhooks whose triggers it matches call with it
// (wakeWebhooksLocked), whoever attends them. Their webpush registrations
// are pushed to only when no connection of theirs is attended (§4.5):
// their unscoped mute or a dnd status silences every trigger; their mute
// of the room, or of a room it is a thread of, every trigger but mentions,
// as in other chat apps (§4.9.3). Each live webpush registration whose
// triggers the message matches gets the payload with its push_id and the
// user's unread count, with the most urgent Urgency of the triggers it
// matches.
func (s *Server) wakeLocked(m *messageState, snapshot, previous *roomlog.Message) {
	s.mustHoldLock()
	// Transient notices, which have no message_id, are never pushed (§4.9.2).
	if s.config.DisablePush || s.pushes.Len() == 0 || snapshot.Deleted || snapshot.MessageID == "" {
		return
	}
	r := s.rooms.Get(m.RoomID())
	reasons := make(map[string]triggers)
	for _, id := range snapshot.Mentions() {
		reasons[id] |= triggerMentions
	}
	if previous == nil {
		if replyID := snapshot.ReplyID(); replyID != "" {
			if target := s.rooms.Message(replyID); target != nil {
				reasons[target.Owner()] |= triggerReplies
			}
		}
		for u := range s.pushedMembersLocked(r) {
			reasons[u.id] |= triggerJoined
		}
		// private selects messages in the private rooms the user joined and
		// in their threads (§4.9.2): those who can see a private room's
		// thread joined every private room above it.
		if everyone, audience := r.Audience(); !everyone {
			for id := range audience {
				if s.pushes.Count(id) > 0 {
					reasons[id] |= triggerPrivate
				}
			}
		}
	} else {
		for _, id := range previous.Mentions() {
			delete(reasons, id)
		}
	}
	delete(reasons, m.Owner())
	now := time.Now()
	records := m.Records()
	record := records[len(records)-1]
	for _, id := range slices.Sorted(maps.Keys(reasons)) {
		u := s.users.Get(id)
		if u == nil || s.pushes.Count(id) == 0 || !r.VisibleTo(u) {
			continue
		}
		why := reasons[id]
		s.wakeWebhooksLocked(u, record, why)
		if u.attended() || u.silenced(now) {
			continue
		}
		if u.roomMuted(r, now) {
			// A mention gets through a room mute; nothing else does.
			if why &= triggerMentions; why == 0 {
				continue
			}
		}
		s.expirePushesLocked(u, now)
		unread := -1
		for _, p := range s.pushes.Of(id) {
			matched := why & p.Triggers
			if p.Kind != push.WebPush || matched == 0 {
				continue
			}
			if unread < 0 {
				unread = s.unreadLocked(u, now)
			}
			urgency := "normal"
			if matched&urgentTriggers != 0 {
				urgency = "high"
			}
			// Once accepted, it has carried the count, which a push of the
			// count need not repeat (unread.go).
			s.deliverPushLocked(p, pushPayload(p.PushID, unread, snapshot), urgency, func(status int) {
				if pushAccepted(status) {
					p.Unread, p.UnreadSent = unread, true
				}
			})
		}
	}
}

// deliverPushLocked hands a webpush payload to the deliverer, unless the
// user has had maxPushesPerUserDay pushes today. A push the endpoint
// accepts, with a 2xx, counts toward them, and turns a failing
// registration on; one answered 404 or 410 forgets the registration
// (§4.9.1); one that fails otherwise, which is not retried, makes it
// failing, with the reason. A push dropped before it reached the endpoint,
// for a bound on the deliveries waiting, changes neither. settled, unless
// nil, then gets the status, holding the lock, while the user is the
// server's: webpush.Dropped too for a push the day's bound held back.
func (s *Server) deliverPushLocked(p *pushRegistration, payload []byte, urgency string, settled func(status int)) {
	// Once the server is shutting down, Shutdown may already be waiting for
	// the deliveries in progress: none is added, as live text that Shutdown
	// ends could otherwise release a held push.
	if s.closed {
		return
	}
	if u := s.users.Get(p.User); u == nil || u.pushDay.Count(time.Now()) >= maxPushesPerUserDay {
		if u != nil && settled != nil {
			settled(webpush.Dropped)
		}
		return
	}
	fault := FaultCode("push:" + pushHost(p.URL))
	done := func(status int) {
		accepted := pushAccepted(status)
		gone := status == http.StatusNotFound || status == http.StatusGone
		// A host that answers 5xx, or nothing, for a while is a fault.
		switch {
		case status <= 0:
			s.faults.set(fault, "push endpoints at the host do not answer", pushGrace)
		case status >= 500:
			s.faults.set(fault, fmt.Sprintf("push endpoints at the host answer %d", status), pushGrace)
		case accepted:
			s.faults.clear(fault)
		}
		s.mu.Lock()
		defer s.unlock()
		s.countPushLocked(push.WebPush, accepted)
		u := s.users.Get(p.User)
		switch {
		case u == nil, status == webpush.Dropped:
		case accepted:
			u.pushDay.Accepted(time.Now())
			if p.Failing {
				p.Failing, p.Reason = false, ""
				s.pushes.Changed(p)
			}
		case gone:
			s.removePushLocked(p)
		default:
			p.Failing, p.Reason = true, pushReason(status)
			s.pushes.Changed(p)
		}
		if u != nil && settled != nil {
			settled(status)
		}
	}
	s.push.Deliver(p.Target(), payload, urgency, done)
}

// pushAccepted reports whether a push's status is the endpoint's acceptance,
// a 2xx.
func pushAccepted(status int) bool { return status >= 200 && status < 300 }

// pushReason is why a webpush push failed, as a registration's reason
// says it (§4.9.1): "delivery: " and why.
func pushReason(status int) string {
	if status == 0 {
		return "delivery: no answer from the push service"
	}
	return fmt.Sprintf("delivery: HTTP %d from the push service", status)
}

// pushPayload is the payload of a webpush push (§4.9.3): push_id, unread,
// and the message without log_id, format, embeds, or ext, its text
// truncated to maxPushTextRunes. When the JSON is longer than
// maxPushPayloadBytes the message is cut to fit: mentions go first, then
// text is shortened, and then body is dropped, from keeps only user_id, and
// reply_to goes, in turn.
func pushPayload(pushID string, unread int, snapshot *roomlog.Message) []byte {
	message := pushMessage{MessageID: snapshot.MessageID, RoomID: snapshot.RoomID, From: snapshot.From}
	if replyID := snapshot.ReplyID(); replyID != "" {
		message.ReplyTo = &roomlog.Ref{MessageID: replyID}
	}
	text, mentioned := "", snapshot.Mentions()
	if snapshot.Body != nil {
		text = snapshot.Body.Text
	}
	if utf8.RuneCountInString(text) > maxPushTextRunes {
		text = string([]rune(text)[:maxPushTextRunes-1]) + "…"
	}
	envelope := pushEnvelope{Unread: unread, Message: &message, PushID: pushID}
	setBody := func(text string, mentioned []string) {
		if len(mentioned) == 0 {
			mentioned = nil // so that a body of neither is left out
		}
		message.Body = pushBody{Text: text, Mentions: mentioned}
	}
	var payload []byte
	fits := func() bool {
		payload = encodeJSON(&envelope)
		return len(payload) <= maxPushPayloadBytes
	}
	setBody(text, mentioned)
	if fits() {
		return payload
	}
	setBody(text, nil)
	if fits() {
		return payload
	}
	// The longest prefix of the text that fits, found by bisection.
	runes := []rune(text)
	prefix := func(n int) bool {
		setBody(string(runes[:n])+"…", nil)
		return fits()
	}
	low, high := 0, len(runes)
	for low < high {
		if middle := (low + high + 1) / 2; prefix(middle) {
			low = middle
		} else {
			high = middle - 1
		}
	}
	if low > 0 && prefix(low) {
		return payload
	}
	for _, cut := range []func(){
		func() { setBody("", nil) },
		func() { message.From = roomlog.Author{UserID: snapshot.From.UserID} },
		func() { message.ReplyTo = nil },
	} {
		if cut(); fits() {
			break
		}
	}
	return payload
}

// unreadPayload is the payload of a push that the trigger unread selects
// (§4.9.3): push_id, unread, and read, for a push of a read cursor, but no
// message.
func unreadPayload(pushID string, unread int, read *pushRead) []byte {
	return encodeJSON(&pushEnvelope{PushID: pushID, Unread: unread, Read: read})
}

// pushEnvelope is a webpush payload (§4.9.3), its members in the order of
// their names: message, left out of a push that only unread selects, and
// read, only in a push of a read cursor.
type pushEnvelope struct {
	Message *pushMessage `json:"message,omitzero"`
	PushID  string       `json:"push_id,omitzero"`
	Read    *pushRead    `json:"read,omitzero"`
	Unread  int          `json:"unread"`
}

// pushRead is a push payload's read: the read cursor that the push is for
// (§4.6, §4.9.3).
type pushRead struct {
	ReadMessageID string `json:"read_message_id"`
	RoomID        string `json:"room_id"`
}

// pushMessage is the message of a push payload: a message record without
// log_id, format, embeds, or ext, its members in the order of their names.
type pushMessage struct {
	Body      pushBody       `json:"body,omitzero"`
	From      roomlog.Author `json:"from"`
	MessageID string         `json:"message_id"`
	ReplyTo   *roomlog.Ref   `json:"reply_to,omitzero"`
	RoomID    string         `json:"room_id"`
}

// pushBody is a push payload's body: its text and mentions, each left out
// when empty, and the body too when both are.
type pushBody struct {
	Mentions []string `json:"mentions,omitempty"`
	Text     string   `json:"text,omitzero"`
}

// pushedMembersLocked yields the members of r with push registrations: from
// the room's members, or from the users with registrations when they are
// fewer, so that a message in a large room costs what its members who
// push cost, rather than a look at every member.
func (s *Server) pushedMembersLocked(r *roomState) iter.Seq[*userState] {
	return func(yield func(*userState) bool) {
		if s.pushes.Users() < r.MemberCount() {
			for id := range s.pushes.UserIDs() {
				if u := r.Member(id); u != nil && !yield(u) {
					return
				}
			}
			return
		}
		for id, u := range r.Members() {
			if s.pushes.Count(id) > 0 && !yield(u) {
				return
			}
		}
	}
}
