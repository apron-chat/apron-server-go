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
	maxPushTokenLen  = 4096
	// maxPushPayloadBytes bounds the JSON payload every kind delivers (§4.9).
	maxPushPayloadBytes = 2048
	// maxWakeScopes and maxWakeScopeBytes bound the wake names a server
	// reads: those beyond the first maxWakeScopes, and longer ones, are
	// ignored.
	maxWakeScopes     = 16
	maxWakeScopeBytes = 64
	// pushExpiry is how long a registration lasts unless registered again
	// (§4.9, push.Expiry). pushSweepInterval is how often expired
	// registrations are looked for.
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
	wakeBadge    = push.Badge
	defaultWake  = push.DefaultWake
	urgentScopes = push.Urgent
)

// pushIDPattern is the shape of a client's push_id (§4.9).
var pushIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// removePushLocked forgets a registration, if it is still the one kept. A
// user left without registrations has no unread counts kept, nor badge
// push pending (push.Table.Remove).
func (s *Server) removePushLocked(p *pushRegistration) {
	s.mustHoldLock()
	if !s.pushes.Remove(p) || s.pushes.Count(p.User) > 0 {
		return
	}
	if u := s.users.Get(p.User); u != nil {
		u.unread = nil
	}
}

// registerPush records a push endpoint for the caller (§4.9), of one of
// pushKinds, which reads the fields of its own: kind relay, with an
// optional bearer token, or webpush, with the subscription's keys; a relay
// with keys gets the payload encrypted as for webpush. Registering a url
// again replaces the caller's registration of it and renews it; other
// users' registrations of the same url are their own. A user holds at most
// maxPushesPerUser: another replaces the one least recently registered.
// It answers {} once the registration is kept.
func (s *Server) registerPush(c *client, r *server.Request, reply server.Reply[any]) *Error {
	if c.service != [32]byte{} {
		// A service token's client is a program, which push does not wake;
		// a registration would outlive the token's revocation.
		return &Error{Code: CodeDenied, Message: "A service token's connection does not register for push"}
	}
	d := r.Decoder()
	name := d.String("kind", required)
	kind, known := pushKindNamed(name)
	if d.Err() == nil && !known {
		d.Fail(invalidParams("Unknown push kind %q; this server supports %s", name, pushKindNames()))
	}
	endpoint := d.String("url", required)
	token := d.String("token", optional)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	endpoint, problem := webpush.CheckURL(endpoint, s.config.AllowInsecurePush)
	if problem != "" {
		return invalidParams("%s", problem)
	}
	if len(endpoint) > maxPushURLBytes || len(token) > maxPushTokenLen {
		return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("url is at most %d bytes and token at most %d", maxPushURLBytes, maxPushTokenLen)}
	}
	pushID := d.String("push_id", optional)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	if d.Has("push_id") && !pushIDPattern.MatchString(pushID) {
		return invalidParams("push_id is 1 to 64 letters, digits, _ or -")
	}
	p := pushRegistration{Kind: kind.Name, URL: endpoint, Token: token, PushID: pushID}
	if err := kind.register(r, &p); err != nil {
		return err
	}
	wake, err := parseWake(r, kind)
	if err != nil {
		return err
	}
	p.Wake = wake

	s.mu.Lock()
	defer s.unlock()
	if c.conn.Closing() {
		return connectionClosing()
	}
	u := c.user
	now := time.Now()
	s.expirePushesLocked(u, now)
	if s.pushes.Get(u.id, endpoint) == nil && s.pushes.Count(u.id) >= maxPushesPerUser {
		s.removePushLocked(s.pushes.Oldest(u.id))
	}
	p.User, p.Device, p.Session, p.Renewed = u.id, c.device, c.sessionKeyLocked(), now
	s.pushes.Add(push.New(p))
	return nil
}

// parseWake reads the wake of a registration of kind (§4.9.4): the scopes
// it lists that the server implements, or defaultWake without wake. Names
// past maxWakeScopes, and those longer than maxWakeScopeBytes, are ignored
// like unknown scopes. A wake that selects none of the scopes kind
// supports, an empty one included, wakes for nothing; the scopes it lists
// are kept as registered.
func parseWake(r *server.Request, kind pushKind) (wakeScope, *Error) {
	raw, has := r.Fields().Get("wake")
	if !has {
		return defaultWake, nil
	}
	var names []string
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &names) != nil || names == nil {
		return 0, invalidParams("wake must be an array of scope names")
	}
	names = names[:min(len(names), maxWakeScopes)]
	names = slices.DeleteFunc(names, func(name string) bool { return len(name) > maxWakeScopeBytes })
	return push.ParseWake(names), nil
}

// parseKeysParam reads a registration's optional keys (§4.9).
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

// unregisterPush removes the caller's registration of a url; an unknown url
// is already unregistered (§4.9). It answers {} once it is.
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

// expirePushesLocked forgets the user's registrations that were not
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

// wakeLocked pushes a message to the users it concerns (§4.9). previous is
// the snapshot the save replaced, nil for a new message.
//
// A new message concerns the users its body.mentions lists (scope
// mentions) and the author of the message it replies to (replies), in any
// room they can see, the room's members (joined), and, in a private room
// or a thread of one, the users who joined every private room on the way
// up, members of the thread or not (private). An edit concerns only the
// users it adds to body.mentions. Nobody is woken by their own message.
//
// Each concerned user is woken only when no connection of theirs is
// attended (§4.5). Their unscoped mute or a dnd status silences every
// scope; their mute of the room, or of a room it is a thread of, every
// scope but mentions, as in other chat apps. What is silenced reaches them
// only as a badge push (badgeLocked).
// Each live registration whose wake scopes select the message gets the
// payload with its push_id and the user's unread count, with the most
// urgent Urgency of the scopes that select it.
func (s *Server) wakeLocked(m *messageState, snapshot, previous *roomlog.Message) {
	s.mustHoldLock()
	// Transient notices, which have no message_id, are never pushed (§4.9).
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
		// in their threads (§4.9): those who can see a private room's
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
	for _, id := range slices.Sorted(maps.Keys(reasons)) {
		u := s.users.Get(id)
		if u == nil || s.pushes.Count(id) == 0 || !r.VisibleTo(u) || u.attended() || u.silenced(now) {
			continue
		}
		why := reasons[id]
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
			if scopes == 0 {
				continue
			}
			if unread < 0 {
				unread = s.unreadLocked(u, now)
			}
			urgency := "normal"
			if scopes&urgentScopes != 0 {
				urgency = "high"
			}
			s.deliverPushLocked(p, unread, pushPayload(p.PushID, unread, snapshot), urgency, false)
		}
	}
}

// deliverPushLocked hands a payload carrying the count unread to the
// deliverer of the registration's kind (pushKind.deliver), unless the user
// has had maxPushesPerUserDay pushes today. A push the endpoint accepts,
// with a 2xx, counts toward them and records unread as the count the
// endpoint has; one answered 404 or 410 forgets the registration. A badge
// push replaces one still waiting for the same registration.
func (s *Server) deliverPushLocked(p *pushRegistration, unread int, payload []byte, urgency string, badge bool) {
	// Once the server is shutting down, Shutdown may already be waiting for
	// the deliveries in progress: none is added, as live text that Shutdown
	// ends could otherwise release a held push.
	if s.closed {
		return
	}
	kind, known := pushKindNamed(p.Kind)
	if u := s.users.Get(p.User); !known || u == nil || u.pushDay.Count(time.Now()) >= maxPushesPerUserDay {
		return
	}
	seq := p.Sending(unread)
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
		s.countPushLocked(kind.Name, accepted)
		p.Delivered(seq, unread, accepted)
		u := s.users.Get(p.User)
		switch {
		case u == nil:
		case accepted:
			u.pushDay.Accepted(time.Now())
		case gone:
			s.removePushLocked(p)
		}
	}
	latest := ""
	if badge {
		latest = push.Key(p.User, p.URL)
	}
	kind.deliver(s, p, payload, urgency, latest, done)
}

// pushPayload is the payload every kind delivers (§4.9): push_id, unread,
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

// pushEnvelope is a push payload (§4.9), its members in the order of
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
