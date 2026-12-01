// Command slack-bridge is an Apron server whose room is bridged to a
// Slack channel, both ways, as a link to Slack (aprond.Link), one for the
// Slack app, at https://slack.com (SERVER.md, "Bridging a network"):
//
//   - Slack sends the channel's messages, edits, deletions, and reactions
//     to /slack-bridge/events (the Events API), which checks each
//     request's signature with the app's signing secret, keeps the event
//     in the store, and answers at once, well within Slack's three
//     seconds; the bridge then posts it here, in order. Each Slack user
//     posts as a remote user of the link, whose ID is their workspace and
//     theirs, T0123:U0456, which ext.remote.user_id keeps, and whose
//     user_id here is t0123:u0456@slack.com, with their name and avatar
//     from users.info. A thread's reply replies here to the thread's
//     first message; an edit that changes no text, such as Slack's for a
//     link's preview, is none (bridge.Unchanged); and an event Slack sends
//     again, as it does when it thinks one was lost (X-Slack-Retry-Num),
//     is the same message here, as the link's index says (aprond.Link.Find).
//     What the bridge posted to Slack itself comes back as events of the
//     app's, which it drops.
//   - Each message posted, edited, or deleted in the room, and each
//     reaction, but what came from Slack (aprond.Link.Outbound), goes to
//     the channel with chat.postMessage, chat.update, chat.delete, and
//     reactions.add and reactions.remove: a message as its author, by
//     name and avatar, which the app's chat:write.customize scope lets
//     it set (bridge.Identities), in parts of at most 4,000 bytes
//     (bridge.Split), each of whose ts the bridge records against the
//     message (bridge.Outbox, aprond.Link.Record), so that its edits and
//     deletion reach them, and a reply in the thread of what it replies
//     to, or, when Slack has no copy of that, quoting it (bridge.Quote).
//     A message moved out of the room is deleted there. The channel's
//     limit, about one message a second, and a 429's Retry-After, are
//     the outbox's to keep.
//
// Someone here who is also on Slack runs /slack claim, which gives them
// a link to Sign in with Slack (OpenID Connect): its end at
// /slack-bridge/callback names their Slack user, whom the bridge then
// knows to be them (bridge.Claims.Begin, Complete), and the server asks
// them to let the bridge's link act as them (/delegate https://slack.com):
// from then on, what they say on Slack posts here as them, a copy whose
// ext.remote names the channel and its ts. /slack unclaim, or their own
// /undelegate, ends it: once the grant ends, the bridge lets go of the
// claim too (aprond.Link.OnRevoke), so that granting it again takes a
// new sign-in.
//
// What people here say goes to Slack as the app, with their name: the
// bridge does not post as their Slack account. That takes a user token
// with chat:write of each, which Sign in with Slack does not give (its
// scopes are openid, profile, and email alone), but an OAuth v2 install
// with user_scope=chat:write does: a bridge that asks for one keeps it
// sealed (aprond.Host.Secrets), posts with it while the person grants
// the link, and revokes it with auth.revoke from OnRevoke.
//
// The Slack app needs the bot scopes chat:write, chat:write.customize,
// reactions:read, reactions:write, users:read, and channels:history (or
// groups:history for a private channel), its bot in the channel, event
// subscriptions to message.channels (message.groups), reaction_added,
// and reaction_removed at https://<server>/slack-bridge/events, and, for
// claims, Sign in with Slack's redirect URL
// https://<server>/slack-bridge/callback.
//
//	go run ./examples/slack-bridge --slack-bridge.token xoxb-... \
//	  --slack-bridge.signing-secret ... --slack-bridge.channel C0123456789 \
//	  --slack-bridge.client-id ... --slack-bridge.client-secret ... \
//	  --slack-bridge.redirect-url https://chat.example/slack-bridge/callback \
//	  --delegation slack-bridge
package main

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

func main() { aproncmd.Main(&Bridge{}) }

// address is the link's: one for the Slack app, whatever its workspace,
// which ends its remote users' user_ids, such as t0123:u0456@slack.com.
const address = "https://slack.com"

// maxText bounds the text of each part of a message the bridge posts,
// in bytes: Slack takes up to 40,000 characters, but advises 4,000.
const maxText = 4000

// Bridge relays between a room and a Slack channel.
type Bridge struct {
	Settings struct {
		Token         string        `long:"token" description:"The Slack app's bot token, xoxb-..."`
		SigningSecret string        `long:"signing-secret" description:"The Slack app's signing secret, which signs the events Slack sends"`
		Channel       string        `long:"channel" description:"The Slack channel's ID, such as C0123456789"`
		Room          string        `long:"room" default:"general" description:"The Apron room bridged to the channel"`
		Label         string        `long:"label" default:"apron" description:"What names of people here end with on Slack: Ada (apron)"`
		ClientID      string        `long:"client-id" description:"The Slack app's client ID, for Sign in with Slack (/slack claim)"`
		ClientSecret  string        `long:"client-secret" description:"The Slack app's client secret"`
		RedirectURL   string        `long:"redirect-url" description:"Sign in with Slack's redirect URL, https://<this server>/slack-bridge/callback"`
		Every         time.Duration `long:"every" default:"1s" description:"Post to the channel once each this long at most, after a burst of three"`
		Slack         string        `long:"slack-url" default:"https://slack.com" description:"Slack's URL, whose /api/ is its Web API (for tests)"`
	}
	host   *aprond.Host
	link   *aprond.Link
	claims *bridge.Claims
	outbox *bridge.Outbox
	ids    bridge.Identities
	client *http.Client

	// wake wakes the inbox's goroutine (work).
	wake chan struct{}

	mu sync.Mutex
	// lastKey is the store key of the event last kept in the inbox.
	lastKey string
	// bot is the app's bot on Slack (auth.test), once the bridge asked.
	bot *slackSelf
	// users are the Slack users the bridge asked users.info of lately.
	users map[string]slackUser
}

// slackSelf is the app's bot on Slack: its workspace, user, and bot.
type slackSelf struct {
	TeamID string `json:"team_id"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
}

// slackUser is a Slack user as users.info gives them, and when.
type slackUser struct {
	name, avatar string
	fetched      time.Time
}

func (*Bridge) Name() string { return "slack-bridge" }
func (b *Bridge) Flags() any { return &b.Settings }

func (b *Bridge) Init(r *aprond.Registrar) error {
	s := &b.Settings
	if s.Token == "" || s.SigningSecret == "" || s.Channel == "" {
		return errors.New("set --slack-bridge.token, --slack-bridge.signing-secret, and --slack-bridge.channel")
	}
	// The link acts in the room alone, which it bridges both ways, with
	// its edits, deletions, and reactions: Slack shows no typing of an
	// app's, nor joins of people who are not on it.
	link, err := r.Remote(address, aprond.LinkOptions{
		Rooms:        map[string]aprond.LinkRoom{s.Room: {Remote: s.Channel}},
		Capabilities: aprond.CapEdits | aprond.CapReactions,
	})
	if err != nil {
		return err
	}
	b.host, b.link, b.claims = r.Host, link, bridge.New(r.Host, link)
	b.outbox = bridge.NewOutbox(r.Host, link, bridge.Limit{Every: s.Every, Burst: 3})
	b.ids = bridge.Identities{Local: s.Label, MaxName: 80}
	b.client = &http.Client{Timeout: 30 * time.Second}
	b.wake = make(chan struct{}, 1)
	b.users = make(map[string]slackUser)
	r.Handle("POST /slack-bridge/events", http.HandlerFunc(b.events))
	r.Handle("GET /slack-bridge/callback", http.HandlerFunc(b.callback))
	r.Command(aprond.Command{
		Name: "slack", Group: aprond.GroupMember,
		// Only people's accounts claim Slack users, with Sign in with Slack.
		Available: func(u aprond.User, _ aprond.Room) bool {
			return u.Account && u.Owner == "" && s.ClientID != "" && s.RedirectURL != ""
		},
		Forms: []aprond.Form{
			{Name: "slack claim", Usage: "/slack claim", Help: "sign in with Slack, to have what you say there posted as you, here", Run: b.claim},
			{Name: "slack unclaim", Usage: "/slack unclaim", Help: "post what you say on Slack as your Slack user again", Run: b.unclaim},
		},
	})
	// A grant that ends ends the claim it was asked for: a new grant
	// takes a new sign-in.
	link.OnRevoke(b.revoked)
	r.FollowBy(link.Outbound, b.outbound)
	r.Go(b.work)
	return nil
}

// Inbound: the Events API.

// events takes a request of Slack's Events API: the URL's verification,
// or an event, which it keeps in the store and answers at once.
func (b *Bridge) events(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || !b.signed(r.Header, body) {
		http.Error(w, "not signed by Slack", http.StatusUnauthorized)
		return
	}
	var envelope struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		http.Error(w, "not an event", http.StatusBadRequest)
		return
	}
	switch envelope.Type {
	case "url_verification":
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, envelope.Challenge)
		return
	case "event_callback":
	default:
		w.WriteHeader(http.StatusOK)
		return
	}
	// Kept, it is posted once the inbox's goroutine gets to it, also
	// after a restart, and Slack, answered, does not send it again. One
	// it does send again, X-Slack-Retry-Num, is the same message here.
	if err := b.keep(r.Context(), body); err != nil {
		b.host.Logger().Error("keeping an event from Slack", "error", err)
		http.Error(w, "not kept", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// signed reports whether Slack signed the request, with the app's
// signing secret, within five minutes.
func (b *Bridge) signed(header http.Header, body []byte) bool {
	timestamp := header.Get("X-Slack-Request-Timestamp")
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || time.Since(time.Unix(seconds, 0)).Abs() > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(b.Settings.SigningSecret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(body)
	want := "v0=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(header.Get("X-Slack-Signature")), []byte(want))
}

// inboxPrefix starts the store keys of the events kept, which sort in
// the order they came.
const inboxPrefix = "inbox "

// keep keeps the event in the store, once it is stored, and wakes the
// inbox's goroutine.
func (b *Bridge) keep(ctx context.Context, event []byte) error {
	b.mu.Lock()
	key := fmt.Sprintf("%s%020d", inboxPrefix, time.Now().UnixNano())
	if key <= b.lastKey {
		next, _ := strconv.ParseInt(strings.TrimPrefix(b.lastKey, inboxPrefix), 10, 64)
		key = fmt.Sprintf("%s%020d", inboxPrefix, next+1)
	}
	b.lastKey = key
	b.mu.Unlock()
	if err := b.host.Store().Put(key, jsontext.Value(event)); err != nil {
		return err
	}
	if err := b.host.Sync(ctx); err != nil {
		return err
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
	return nil
}

// work handles the events in the inbox, in order, each until it is
// posted, or can never be, until ctx is done.
func (b *Bridge) work(ctx context.Context) {
	kv := b.host.Store()
	for {
		for _, key := range kv.Keys(inboxPrefix) {
			var event jsontext.Value
			if ok, _ := kv.Get(key, &event); ok && !b.handle(ctx, event) {
				return
			}
			if err := kv.Delete(key); err != nil {
				return // the store is closed
			}
		}
		select {
		case <-b.wake:
		case <-ctx.Done():
			return
		}
	}
}

// handle posts the event, retrying a failure after a delay that doubles
// up to a minute, but one that can never succeed, which it logs and
// drops, until ctx is done, which it reports false for.
func (b *Bridge) handle(ctx context.Context, event jsontext.Value) bool {
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		err := b.inbound(ctx, event)
		switch {
		case err == nil:
			return true
		case errors.Is(err, aprond.ErrDenied), errors.Is(err, aprond.ErrInvalidParams), errors.Is(err, aprond.ErrMayNotAct):
			b.host.Logger().Warn("dropping an event from Slack that cannot be posted", "error", err)
			return true
		}
		b.host.Logger().Error("posting an event from Slack failed; retrying", "error", err, "retry_in", delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return false
		}
	}
}

// slackEvent is an event of the Events API, of the kinds the bridge
// takes: a message, with its subtype, and a reaction.
type slackEvent struct {
	Type     string `json:"type"`
	Subtype  string `json:"subtype"`
	Channel  string `json:"channel"`
	User     string `json:"user"`
	Team     string `json:"team"`
	Text     string `json:"text"`
	TS       string `json:"ts"`
	ThreadTS string `json:"thread_ts"`
	BotID    string `json:"bot_id"`
	AppID    string `json:"app_id"`
	// A message_changed's message and previous_message, and a
	// message_deleted's deleted_ts.
	Message   *slackEvent `json:"message"`
	Previous  *slackEvent `json:"previous_message"`
	DeletedTS string      `json:"deleted_ts"`
	// A reaction's.
	Reaction string `json:"reaction"`
	Item     struct {
		Type    string `json:"type"`
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	} `json:"item"`
}

// inbound posts an event of the channel's here.
func (b *Bridge) inbound(ctx context.Context, raw jsontext.Value) error {
	var envelope struct {
		TeamID   string     `json:"team_id"`
		APIAppID string     `json:"api_app_id"`
		Event    slackEvent `json:"event"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("%w: %v", aprond.ErrInvalidParams, err)
	}
	e, team := envelope.Event, envelope.TeamID
	self, err := b.self(ctx)
	if err != nil {
		return err
	}
	// What the app sent is what came from here.
	ours := func(e *slackEvent) bool {
		return e.AppID == envelope.APIAppID && e.AppID != "" || e.BotID != "" && e.BotID == self.BotID || e.User == self.UserID
	}
	switch {
	case e.Type == "message" && e.Channel == b.Settings.Channel:
		switch e.Subtype {
		case "", "thread_broadcast", "me_message", "file_share":
			if ours(&e) {
				return nil
			}
			return b.post(ctx, team, e)
		case "message_changed":
			if e.Message == nil || ours(e.Message) || e.Previous != nil && bridge.Unchanged(e.Previous.Text, e.Message.Text) {
				return nil // such as a link's preview
			}
			return b.edit(ctx, team, *e.Message)
		case "message_deleted":
			if e.Previous == nil || ours(e.Previous) {
				return nil
			}
			return b.delete(ctx, team, e.Previous.User, e.DeletedTS)
		}
	case (e.Type == "reaction_added" || e.Type == "reaction_removed") && e.Item.Type == "message" && e.Item.Channel == b.Settings.Channel:
		if ours(&e) {
			return nil
		}
		return b.react(ctx, team, e)
	}
	return nil
}

// post posts a message from Slack, as its user: a thread's reply in reply
// to the thread's first message, if the bridge has it.
func (b *Bridge) post(ctx context.Context, team string, e slackEvent) error {
	actor, err := b.actor(ctx, cmp.Or(e.Team, team), e.User)
	if err != nil {
		return err
	}
	options := []aprond.PostOption{aprond.WithRemote(apron.Remote{RoomID: e.Channel, MessageID: e.TS, At: tsMillis(e.TS)})}
	if e.ThreadTS != "" && e.ThreadTS != e.TS {
		if parent, ok := b.link.Find(e.Channel, e.ThreadTS); ok && !parent.Deleted {
			options = append(options, aprond.ReplyTo(parent.MessageID))
		}
	}
	_, err = actor.Post(ctx, b.Settings.Room, b.fromSlack(ctx, e.Text), options...)
	return err
}

// edit edits the message of a message_changed, as its user, who alone
// may: one the bridge does not know is dropped, never posted as new.
func (b *Bridge) edit(ctx context.Context, team string, m slackEvent) error {
	linked, ok := b.link.Find(b.Settings.Channel, m.TS)
	if !ok || linked.Deleted {
		return nil
	}
	actor, err := b.actor(ctx, cmp.Or(m.Team, team), m.User)
	if err != nil {
		return err
	}
	return actor.Edit(ctx, linked.MessageID, b.fromSlack(ctx, m.Text))
}

// delete deletes the message ts of the Slack user user, as them.
func (b *Bridge) delete(ctx context.Context, team, user, ts string) error {
	linked, ok := b.link.Find(b.Settings.Channel, ts)
	if !ok || linked.Deleted {
		return nil
	}
	actor, err := b.actor(ctx, team, user)
	if err != nil {
		return err
	}
	return actor.Delete(ctx, linked.MessageID)
}

// react adds or takes away a reaction, as its user, of an emoji the
// bridge knows by its Slack name.
func (b *Bridge) react(ctx context.Context, team string, e slackEvent) error {
	linked, ok := b.link.Find(e.Item.Channel, e.Item.TS)
	emoji := emojiOf(e.Reaction)
	if !ok || linked.Deleted || emoji == "" {
		return nil
	}
	actor, err := b.actor(ctx, team, e.User)
	if err != nil {
		return err
	}
	return actor.React(ctx, linked.MessageID, emoji, e.Type == "reaction_added")
}

// actor is whom to post as for the Slack user user of the workspace
// team: the person who claimed them, while they grant the link, or else
// their remote user, with their name and avatar from users.info.
func (b *Bridge) actor(ctx context.Context, team, user string) (*aprond.Actor, error) {
	if team == "" || user == "" {
		return nil, fmt.Errorf("%w: no Slack user", aprond.ErrInvalidParams)
	}
	profile, changed, err := b.user(ctx, user)
	if err != nil {
		return nil, err
	}
	actor, person, err := b.claims.Actor(ctx, remoteID(team, user), aprond.RemoteUserOptions{Name: profile.name, Avatar: profile.avatar})
	if err != nil || person || !changed {
		return actor, err
	}
	// Keep the remote user's name and avatar in step with Slack's.
	if err := actor.SetProfile(ctx, apron.MeParams{Name: apron.To(profile.name), Avatar: apron.To(profile.avatar)}); err != nil {
		b.host.Logger().Warn("keeping a Slack user's profile", "user", user, "error", err)
	}
	return actor, nil
}

// remoteID is the ID of the Slack user user of the workspace team, as
// the link's remote user's: T0123:U0456, which its user_id holds
// lowercased.
func remoteID(team, user string) string { return team + ":" + user }

// user is the Slack user's name and avatar, from users.info, which the
// bridge asks again ten minutes later, and whether they changed since it
// last asked, or it had not.
func (b *Bridge) user(ctx context.Context, id string) (slackUser, bool, error) {
	b.mu.Lock()
	cached, ok := b.users[id]
	b.mu.Unlock()
	if ok && time.Since(cached.fetched) < 10*time.Minute {
		return cached, false, nil
	}
	var info struct {
		User struct {
			Name    string `json:"name"`
			Profile struct {
				DisplayName string `json:"display_name"`
				RealName    string `json:"real_name"`
				Image       string `json:"image_192"`
			} `json:"profile"`
		} `json:"user"`
	}
	if err := b.api(ctx, "users.info", url.Values{"user": {id}}, &info); err != nil {
		return slackUser{}, false, err
	}
	p := info.User.Profile
	u := slackUser{name: cmp.Or(p.DisplayName, p.RealName, info.User.Name, id), fetched: time.Now()}
	if strings.HasPrefix(p.Image, "https://") {
		u.avatar = p.Image
	}
	b.mu.Lock()
	if len(b.users) >= 1000 {
		clear(b.users)
	}
	b.users[id] = u
	b.mu.Unlock()
	return u, !ok || cached.name != u.name || cached.avatar != u.avatar, nil
}

// self is the app's bot on Slack, which auth.test says, asked once.
func (b *Bridge) self(ctx context.Context) (slackSelf, error) {
	b.mu.Lock()
	bot := b.bot
	b.mu.Unlock()
	if bot != nil {
		return *bot, nil
	}
	var answer slackSelf
	if err := b.api(ctx, "auth.test", url.Values{}, &answer); err != nil {
		return slackSelf{}, err
	}
	b.mu.Lock()
	b.bot = &answer
	b.mu.Unlock()
	return answer, nil
}

// mrkdwnEntity is one of Slack's <...> in a message's text: a mention, a
// channel, a special mention, or a link.
var mrkdwnEntity = regexp.MustCompile(`<([^<>]+)>`)

// fromSlack is a message's text from Slack as text here: its mentions
// and links spelled out, and its &, <, and > unescaped. Nothing in it
// pings anyone here, as text never does (§3.5.5).
func (b *Bridge) fromSlack(ctx context.Context, text string) string {
	text = mrkdwnEntity.ReplaceAllStringFunc(text, func(entity string) string {
		inner := entity[1 : len(entity)-1]
		target, label, _ := strings.Cut(inner, "|")
		switch {
		case strings.HasPrefix(target, "@U"), strings.HasPrefix(target, "@W"):
			if label != "" {
				return "@" + label
			}
			if u, _, err := b.user(ctx, target[1:]); err == nil {
				return "@" + u.name
			}
			return "@" + target[1:]
		case strings.HasPrefix(target, "#C"):
			return "#" + cmp.Or(label, target[1:])
		case strings.HasPrefix(target, "!"):
			special, _, _ := strings.Cut(target[1:], "^")
			return "@" + special
		case label != "":
			return label + " (" + target + ")"
		}
		return target
	})
	return html.UnescapeString(text)
}

// toSlack escapes text for Slack, which reads &, <, and > as its own:
// so that no one here writes a Slack mention, such as <!channel>.
func toSlack(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
}

// tsMillis is the time of a Slack ts, seconds and microseconds, in Unix
// milliseconds, 0 for none.
func tsMillis(ts string) int64 {
	seconds, micros, _ := strings.Cut(ts, ".")
	s, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return 0
	}
	us, _ := strconv.ParseInt((micros + "000000")[:6], 10, 64)
	return s*1000 + us/1000
}

// Outbound.

// outbound sends to Slack a message posted, edited, or deleted in the
// room, or its reactions, which the link's Outbound picked: not what
// came from Slack, which the bridge's link wrote (Event.Link).
func (b *Bridge) outbound(ctx context.Context, e aprond.Event) error {
	if e.Kind == aprond.EventReactions {
		return b.sendReactions(ctx, e)
	}
	m, ok := aprond.DecodeMessage(e)
	if !ok || strings.HasPrefix(m.From.UserID, "~") {
		return nil
	}
	channel := b.Settings.Channel
	var parts []apron.Remote
	for _, remote := range b.link.Remotes(m.MessageID) {
		if remote.RoomID == channel {
			parts = append(parts, remote)
		}
	}
	switch {
	case m.Deleted || b.link.Moved(e):
		for _, part := range parts {
			if err := b.send(ctx, "chat.delete", url.Values{"channel": {channel}, "ts": {part.MessageID}}, "message_not_found"); err != nil {
				return err
			}
		}
		return nil
	case m.PrevLogID != 0 && len(parts) == 0 && m.PrevRoomID == "":
		return nil // an edit of a message Slack has no copy of
	case m.PrevLogID != 0 && len(parts) > 0:
		return b.update(ctx, m, parts)
	}
	return b.postOut(ctx, m)
}

// postOut posts a new message to the channel, as its author, in parts,
// each once (Outbox.Post).
func (b *Bridge) postOut(ctx context.Context, m apron.Message) error {
	channel, who := b.Settings.Channel, b.author(m)
	text, thread := m.Body.Text, ""
	if !m.ReplyTo.IsZero() {
		thread = b.thread(m.ReplyTo.MessageID)
		if parent, ok := b.link.Message(m.ReplyTo.MessageID); ok && thread == "" {
			text = bridge.Quote(parent, b.ids.Of(parent.From).Name, text)
		}
	}
	parts := bridge.Split(toSlack(text), maxText)
	return b.outbox.Post(ctx, channel, m.MessageID, parts, func(ctx context.Context, _ int, part string) (string, error) {
		params := url.Values{"channel": {channel}, "text": {part}, "username": {who.Name}}
		if who.Avatar != "" {
			params.Set("icon_url", who.Avatar)
		}
		if thread != "" {
			params.Set("thread_ts", thread)
		}
		var posted struct {
			TS string `json:"ts"`
		}
		if err := b.api(ctx, "chat.postMessage", params, &posted); err != nil {
			return "", err
		}
		return posted.TS, nil
	})
}

// author is how the message's author is shown on Slack: by the name the
// message has, and the avatar they have now, which a message does not
// carry.
func (b *Bridge) author(m apron.Message) bridge.Identity {
	from := m.From
	if u, ok := b.host.User(from.UserID); ok {
		from.Avatar = u.Avatar
	}
	return b.ids.Of(from)
}

// thread is the ts of the Slack thread a reply to the message id goes
// in: that of the first message of its thread here, which Slack's
// threads have one level of, and "" when Slack has no copy of it.
func (b *Bridge) thread(id apron.LogID) string {
	for range 16 {
		parent, ok := b.link.Message(id)
		if !ok || parent.ReplyTo.IsZero() {
			break
		}
		id = parent.ReplyTo.MessageID
	}
	for _, remote := range b.link.Remotes(id) {
		if remote.RoomID == b.Settings.Channel {
			return remote.MessageID
		}
	}
	return ""
}

// update sends an edit: each part Slack has gets the edit's part, the
// parts it has no more are deleted, and the new ones posted.
func (b *Bridge) update(ctx context.Context, m apron.Message, parts []apron.Remote) error {
	channel := b.Settings.Channel
	texts := bridge.Split(toSlack(m.Body.Text), maxText)
	for i, part := range parts {
		var err error
		if i < len(texts) {
			// One deleted on Slack meanwhile stays so.
			err = b.send(ctx, "chat.update", url.Values{"channel": {channel}, "ts": {part.MessageID}, "text": {texts[i]}}, "message_not_found")
		} else {
			err = b.send(ctx, "chat.delete", url.Values{"channel": {channel}, "ts": {part.MessageID}}, "message_not_found")
		}
		if err != nil {
			return err
		}
	}
	if len(texts) <= len(parts) {
		return nil
	}
	who := b.author(m)
	return b.outbox.Post(ctx, channel, m.MessageID, texts, func(ctx context.Context, _ int, part string) (string, error) {
		var posted struct {
			TS string `json:"ts"`
		}
		err := b.api(ctx, "chat.postMessage", url.Values{"channel": {channel}, "text": {part}, "username": {who.Name}, "icon_url": {who.Avatar}, "thread_ts": {parts[0].MessageID}}, &posted)
		return posted.TS, err
	})
}

// reactedPrefix starts the store keys of the reactions people here have
// on each message, by its message_id, which the app shows on Slack:
// Slack shows one reaction of each emoji of an app's, so the app shows
// those someone here has, and takes one away once no one has.
const reactedPrefix = "reacted "

// sendReactions shows on Slack the reactions people here have on a
// message, as the app's: a reactions record replaces its user's set.
func (b *Bridge) sendReactions(ctx context.Context, e aprond.Event) error {
	var record apron.Reactions
	if err := json.Unmarshal(e.Record, &record); err != nil {
		return aprond.SkipEvent(err)
	}
	var ts string
	for _, remote := range b.link.Remotes(record.MessageID) {
		if remote.RoomID == b.Settings.Channel {
			ts = remote.MessageID
			break
		}
	}
	if ts == "" {
		return nil // Slack has no copy of it
	}
	kv := b.host.Store()
	key := reactedPrefix + record.MessageID.String()
	sets := map[string][]string{}
	if _, err := kv.Get(key, &sets); err != nil {
		return err
	}
	before := union(sets)
	for _, reaction := range record.Reactions {
		sets[reaction.From.UserID] = reaction.Emojis
		if len(reaction.Emojis) == 0 {
			delete(sets, reaction.From.UserID)
		}
	}
	after := union(sets)
	for _, emoji := range after {
		if name := slackName(emoji); name != "" && !slices.Contains(before, emoji) {
			if err := b.send(ctx, "reactions.add", url.Values{"channel": {b.Settings.Channel}, "timestamp": {ts}, "name": {name}}, "already_reacted"); err != nil {
				return err
			}
		}
	}
	for _, emoji := range before {
		if name := slackName(emoji); name != "" && !slices.Contains(after, emoji) {
			if err := b.send(ctx, "reactions.remove", url.Values{"channel": {b.Settings.Channel}, "timestamp": {ts}, "name": {name}}, "no_reaction"); err != nil {
				return err
			}
		}
	}
	if len(sets) == 0 {
		return kv.Delete(key)
	}
	return kv.Put(key, sets)
}

// union is the emoji of every set, sorted.
func union(sets map[string][]string) []string {
	var all []string
	for _, set := range sets {
		all = append(all, set...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// send calls a method of Slack's Web API that sends something to the
// channel, through the outbox, which keeps the channel's limit: its
// error done, such as message_not_found for a deletion, is no error.
func (b *Bridge) send(ctx context.Context, method string, params url.Values, done string) error {
	return b.outbox.Send(ctx, b.Settings.Channel, func(ctx context.Context) error {
		err := b.api(ctx, method, params, nil)
		if failed, ok := errors.AsType[*slackError](err); ok && done != "" && failed.code == done {
			return nil
		}
		return err
	})
}

// Slack's Web API.

// slackError is an error a method of Slack's Web API answered.
type slackError struct{ method, code string }

func (e *slackError) Error() string { return "slack: " + e.method + ": " + e.code }

// api calls a method of Slack's Web API with params, as the app's bot,
// and decodes its answer into result, if any: an answer of 429 asks to
// call again after its Retry-After (bridge.RetryAfter), and an error of
// the token's, such as token_revoked, is one that calling again does not
// mend (bridge.Unauthorized).
func (b *Bridge) api(ctx context.Context, method string, params url.Values, result any) error {
	return b.call(ctx, method, "Bearer "+b.Settings.Token, params, result)
}

func (b *Bridge) call(ctx context.Context, method, authorization string, params url.Values, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(b.Settings.Slack, "/")+"/api/"+method, strings.NewReader(params.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response, err := b.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	switch {
	case err != nil:
		return err
	case response.StatusCode == http.StatusTooManyRequests:
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return bridge.RetryAfter(time.Duration(seconds)*time.Second, &slackError{method, "ratelimited"})
	case response.StatusCode != http.StatusOK:
		return fmt.Errorf("slack: %s: %s", method, response.Status)
	}
	var answer struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return fmt.Errorf("slack: %s: %w", method, err)
	}
	if !answer.OK {
		err := &slackError{method, answer.Error}
		switch answer.Error {
		case "invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive":
			return bridge.Unauthorized(err)
		case "ratelimited":
			return bridge.RetryAfter(time.Second, err)
		}
		return err
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(body, result)
}

// Claims: Sign in with Slack.

// claim gives the person a link to Sign in with Slack, whose end proves
// which Slack user they are.
func (b *Bridge) claim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	state, err := b.claims.Begin(call.User.ID, call.Room.ID)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"response_type": {"code"},
		"scope":         {"openid profile"},
		"client_id":     {b.Settings.ClientID},
		"state":         {state},
		"redirect_uri":  {b.Settings.RedirectURL},
	}
	if self, err := b.self(ctx); err == nil {
		query.Set("team", self.TeamID)
	}
	link := strings.TrimSuffix(b.Settings.Slack, "/") + "/openid/connect/authorize?" + query.Encode()
	call.Notice("To have what you say on Slack posted as you here, [sign in with Slack](" + link + ") within ten minutes. The server then asks you to let the bridge post as you.")
	return nil, nil
}

// unclaim gives the person's Slack users back to their remote users,
// which revokes the link's grant.
func (b *Bridge) unclaim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	ids := b.claims.IDs(call.User.ID)
	if len(ids) == 0 {
		return nil, aprond.InvalidParams("You have not claimed a Slack user")
	}
	for _, id := range ids {
		if err := b.claims.Release(ctx, id, call.User.ID); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// revoked ends the claims of a person whose grant to the link ended.
func (b *Bridge) revoked(ctx context.Context, userID string) {
	for _, id := range b.claims.IDs(userID) {
		if err := b.claims.Release(ctx, id, userID); err != nil {
			b.host.Logger().Warn("releasing a Slack user once the grant ended", "user", userID, "error", err)
		}
	}
}

// callback is Sign in with Slack's end: it redeems the code for a token,
// asks Slack whose it is, and records that Slack user as the person
// whose state the sign-in carried (Claims.Complete), and lets go of the
// token, which the bridge needs no more.
func (b *Bridge) callback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	state, code := query.Get("state"), query.Get("code")
	if code == "" || state == "" {
		http.Error(w, "Signing in with Slack did not finish: "+query.Get("error"), http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	var token struct {
		AccessToken string `json:"access_token"`
	}
	err := b.call(ctx, "openid.connect.token", "", url.Values{
		"client_id": {b.Settings.ClientID}, "client_secret": {b.Settings.ClientSecret},
		"code": {code}, "redirect_uri": {b.Settings.RedirectURL}, "grant_type": {"authorization_code"},
	}, &token)
	var who struct {
		Team string `json:"https://slack.com/team_id"`
		User string `json:"https://slack.com/user_id"`
	}
	if err == nil {
		err = b.call(ctx, "openid.connect.userInfo", "Bearer "+token.AccessToken, url.Values{}, &who)
		if revoked := b.call(ctx, "auth.revoke", "Bearer "+token.AccessToken, url.Values{}, nil); revoked != nil {
			b.host.Logger().Warn("revoking a sign-in's token", "error", revoked)
		}
	}
	if err == nil && (who.Team == "" || who.User == "") {
		err = errors.New("slack: the sign-in named no user")
	}
	if err != nil {
		b.host.Logger().Error("signing in with Slack", "error", err)
		http.Error(w, "Slack did not say who signed in; try /slack claim again.", http.StatusBadGateway)
		return
	}
	if self, err := b.self(ctx); err == nil && self.TeamID != who.Team {
		http.Error(w, "You signed in to another Slack workspace than the bridge's.", http.StatusForbidden)
		return
	}
	if _, err := b.claims.Complete(ctx, state, remoteID(who.Team, who.User)); errors.Is(err, bridge.ErrUnknownState) {
		http.Error(w, "This sign-in expired, or was used; try /slack claim again.", http.StatusBadRequest)
		return
	} else if err != nil {
		b.host.Logger().Error("claiming a Slack user", "error", err)
		http.Error(w, "The claim was not recorded; try again.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "You signed in with Slack. Back in the chat, the server asks you to let the bridge post what you say on Slack as you.\n")
}

// Emoji: Slack names its emoji, which the bridge knows the commonest
// of; others are not bridged.

var slackEmoji = map[string]string{
	"+1": "👍", "thumbsup": "👍", "-1": "👎", "thumbsdown": "👎", "heart": "❤️", "joy": "😂",
	"smile": "😄", "slightly_smiling_face": "🙂", "laughing": "😆", "tada": "🎉", "eyes": "👀",
	"fire": "🔥", "rocket": "🚀", "white_check_mark": "✅", "x": "❌", "pray": "🙏", "100": "💯",
	"ok_hand": "👌", "wave": "👋", "thinking_face": "🤔", "clap": "👏", "raised_hands": "🙌",
}

// emojiOf is the emoji of a Slack reaction's name, without its skin
// tone, or "" for one the bridge does not know.
func emojiOf(name string) string {
	name, _, _ = strings.Cut(name, "::")
	return slackEmoji[name]
}

// slackName is the Slack name of an emoji, or "" for one the bridge does
// not know.
func slackName(emoji string) string {
	for _, name := range slices.Sorted(maps.Keys(slackEmoji)) {
		if slackEmoji[name] == emoji {
			return name
		}
	}
	return ""
}
