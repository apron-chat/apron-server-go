package aprond

import (
	"bytes"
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

	"github.com/apron-chat/apron-server-go/apron/server"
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
	// maxWakeScopes and maxWakeScopeBytes bound the wake names a server
	// reads: those beyond the first maxWakeScopes, and longer ones, are
	// ignored.
	maxWakeScopes     = 16
	maxWakeScopeBytes = 64
	// pushExpiry is how long a webpush registration lasts unless
	// registered again (§4.9.3, push.Expiry). pushSweepInterval is how
	// often expired registrations are looked for.
	pushExpiry        = push.Expiry
	pushSweepInterval = time.Hour
	// maxPushesPerUserDay bounds the pushes delivered to one user in a UTC
	// day, counting only those the endpoint accepted (2xx).
	maxPushesPerUserDay = 1000
)

// pushRegistration is one push endpoint of a user (§4.9), and wakeScope a
// set of wake scopes (push).
type (
	pushRegistration = push.Registration
	wakeScope        = push.Wake
)

const (
	wakeMentions = push.Mentions
	wakeReplies  = push.Replies
	wakePrivate  = push.Private
	wakeJoined   = push.Joined
	wakeRecords  = push.Records
	urgentScopes = push.Urgent
)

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
// it, also one of another kind, and renews it; other users' registrations
// of the same url are their own. A user holds at most maxPushesPerUser:
// another replaces the one least recently registered. A webpush
// registration answers {} once it is kept; a webhook its endpoint_id and
// state.
func (s *Server) registerPush(c *client, r *server.Request, reply server.Reply[any]) *Error {
	d := r.Decoder()
	kind := d.String("kind", required)
	if d.Err() == nil && !s.offersKind(kind) {
		d.Fail(invalidParams("Unknown push kind %q; this server offers %s", kind, strings.Join(s.offeredKinds(), " and ")))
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
	endpoint, problem := webpush.CheckURL(endpoint, s.config.AllowInsecurePush)
	if problem != "" {
		return invalidParams("%s", problem)
	}
	if len(endpoint) > maxPushURLBytes {
		return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("url is at most %d bytes", maxPushURLBytes)}
	}
	// Scopes the server does not support for the kind are ignored, and a
	// wake left with none is invalid_params (§4.9.2).
	supported := push.Supported(kind)
	wake := push.Default(kind) & supported
	if raw, has := r.Fields().Get("wake"); has {
		var names []string
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &names) != nil || names == nil {
			return invalidParams("wake must be an array of scope names")
		}
		// Past the bounds, names are ignored like unknown scopes.
		names = names[:min(len(names), maxWakeScopes)]
		names = slices.DeleteFunc(names, func(name string) bool { return len(name) > maxWakeScopeBytes })
		if wake = push.ParseWake(names) & supported; wake == 0 {
			return invalidParams("wake selects none of the scopes this server supports for %s: %s", kind, strings.Join(supported.Names(), ", "))
		}
	}
	if kind == push.Webhook {
		return s.registerWebhook(c, r, reply, endpoint, wake)
	}
	pushID := d.String("push_id", optional)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	if d.Has("push_id") && !pushIDPattern.MatchString(pushID) {
		return invalidParams("push_id is 1 to 64 letters, digits, _ or -")
	}
	keys, err := parseKeysParam(r)
	if err != nil {
		return err
	}
	if keys == nil {
		return invalidParams("A webpush registration needs keys with p256dh and auth")
	}

	s.mu.Lock()
	defer s.unlock()
	if c.conn.Closing() {
		return connectionClosing()
	}
	u := c.user
	now := time.Now()
	s.expirePushesLocked(u, now)
	s.makeRoomForPushLocked(u, endpoint)
	if old := s.pushes.Get(u.id, endpoint); old != nil {
		s.removePushLocked(old)
	}
	s.pushes.Add(push.New(pushRegistration{
		User: u.id, Kind: push.WebPush, URL: endpoint, PushID: pushID, Device: c.device, Session: c.sessionKeyLocked(),
		Keys: keys, Wake: wake, Renewed: now,
	}))
	return nil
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

// parseKeysParam reads a webpush registration's keys (§4.9.3).
func parseKeysParam(r *server.Request) (*webpush.Keys, *Error) {
	d := r.Decoder()
	raw := d.Object("keys", optional)
	if d.Err() != nil {
		return nil, invalidParams("keys must be an object with p256dh and auth")
	}
	if !d.Has("keys") {
		return nil, nil
	}
	p256dh, err := parseString(raw, "p256dh", required)
	if err != nil {
		return nil, invalidParams("keys.p256dh must be a string")
	}
	auth, err := parseString(raw, "auth", required)
	if err != nil {
		return nil, invalidParams("keys.auth must be a string")
	}
	keys, problem := webpush.ParseKeys(p256dh, auth)
	if problem != nil {
		return nil, invalidParams("%s", problem.Error())
	}
	return &keys, nil
}

// unregisterPush removes the caller's registration of a url, of any kind;
// an unknown url is already unregistered (§4.9.1). It answers {} once it
// is.
func (s *Server) unregisterPush(c *client, r *server.Request, reply server.Reply[any]) *Error {
	endpoint, err := parseString(r.Fields(), "url", required)
	if err != nil {
		return err
	}
	if normalized, problem := webpush.NormalizeURL(endpoint); problem == "" {
		endpoint = normalized
	}
	s.mu.Lock()
	defer s.unlock()
	if registration := s.pushes.Get(c.user.id, endpoint); registration != nil {
		s.removePushLocked(registration)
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

// wakeLocked pushes a message to the users it concerns (§4.9.2). previous
// is the snapshot the save replaced, nil for a new message.
//
// A new message concerns the users its body.mentions lists (scope
// mentions) and the author of the message it replies to (replies), in any
// room they can see, the room's members (joined), and, in a private room
// or a thread of one, the users who joined every private room on the way
// up, members of the thread or not (private). An edit concerns only the
// users it adds to body.mentions. Nobody is woken by their own message.
//
// Each concerned user's webhooks whose scopes select the message call with
// it (wakeWebhooksLocked), whoever attends them. Their webpush
// registrations are woken only when no connection of theirs is attended
// (§4.5): their unscoped mute or a dnd status silences every scope; their
// mute of the room, or of a room it is a thread of, every scope but
// mentions, as in other chat apps (§4.9.3). Each live webpush
// registration whose wake scopes select the message gets the payload with
// its push_id and the user's unread count, with the most urgent Urgency of
// the scopes that select it.
func (s *Server) wakeLocked(m *messageState, snapshot, previous *roomlog.Message) {
	s.mustHoldLock()
	// Transient notices, which have no message_id, are never pushed (§4.9.2).
	if s.config.DisablePush || s.pushes.Len() == 0 || snapshot.Deleted || snapshot.MessageID == "" {
		return
	}
	r := s.rooms.Get(m.RoomID())
	reasons := make(map[string]wakeScope)
	for _, id := range snapshot.Mentions() {
		reasons[id] |= wakeMentions
	}
	if previous == nil {
		if replyID := snapshot.ReplyID(); replyID != "" {
			if target := s.rooms.Message(replyID); target != nil {
				reasons[target.Owner()] |= wakeReplies
			}
		}
		for u := range s.pushedMembersLocked(r) {
			reasons[u.id] |= wakeJoined
		}
		// private selects messages in the private rooms the user joined and
		// in their threads (§4.9.2): those who can see a private room's
		// thread joined every private room above it.
		if everyone, audience := r.Audience(); !everyone {
			for id := range audience {
				if s.pushes.Count(id) > 0 {
					reasons[id] |= wakePrivate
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
			if why &= wakeMentions; why == 0 {
				continue
			}
		}
		s.expirePushesLocked(u, now)
		unread := -1
		for _, p := range s.pushes.Of(id) {
			scopes := why & p.Wake
			if p.Kind != push.WebPush || scopes == 0 {
				continue
			}
			if unread < 0 {
				unread = s.unreadLocked(u, now)
			}
			urgency := "normal"
			if scopes&urgentScopes != 0 {
				urgency = "high"
			}
			s.deliverPushLocked(p, pushPayload(p.PushID, unread, snapshot), urgency)
		}
	}
}

// deliverPushLocked hands a webpush payload to the deliverer, unless the
// user has had maxPushesPerUserDay pushes today. A push the endpoint
// accepts, with a 2xx, counts toward them; one answered 404 or 410
// forgets the registration (§4.9.1).
func (s *Server) deliverPushLocked(p *pushRegistration, payload []byte, urgency string) {
	// Once the server is shutting down, Shutdown may already be waiting for
	// the deliveries in progress: none is added, as live text that Shutdown
	// ends could otherwise release a held push.
	if s.closed {
		return
	}
	if u := s.users.Get(p.User); u == nil || u.pushDay.Count(time.Now()) >= maxPushesPerUserDay {
		return
	}
	fault := FaultCode("push:" + pushHost(p.URL))
	done := func(status int) {
		accepted := status >= 200 && status < 300
		gone := status == http.StatusNotFound || status == http.StatusGone
		// A host that answers 5xx, or nothing, for a while is a fault.
		switch {
		case status == 0:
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
		case u == nil:
		case accepted:
			u.pushDay.Accepted(time.Now())
		case gone:
			s.removePushLocked(p)
		}
	}
	s.push.Deliver(p.Target(), payload, urgency, done)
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

// pushEnvelope is a webpush payload (§4.9.3), its members in the order of
// their names.
type pushEnvelope struct {
	Message *pushMessage `json:"message"`
	PushID  string       `json:"push_id,omitzero"`
	Unread  int          `json:"unread"`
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
