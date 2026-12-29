// Command webhook-bridge is an Apron server whose room is bridged to a
// network that speaks webhooks, both ways, as a link to the network
// (aprond.Link), such as a chat system with incoming and outgoing
// webhooks:
//
//   - The network POSTs each message of its channel to /webhook-bridge/hook
//     as JSON, {"user": "...", "name": "...", "text": "...", "id": "..."},
//     with the shared secret in X-Hook-Secret. The message posts here as
//     the user's remote user, such as carol@hooks.example, or as the
//     person here who claimed the user and lets the bridge act as them: a
//     copy whose ext.remote names the network, its channel, and the id.
//     Its text is as the network sent it, in the network's IDs, @carol,
//     and mentions those of its users the bridge has a remote user of.
//     A message sent again, with the same id, is posted once. With
//     "edited": true, it edits the message of its id, and with "deleted":
//     true, deletes it; one of an id the bridge does not know is refused,
//     never posted as new. A user is as the network names it, exactly,
//     which the shared secret vouches for: carol is carol@hooks.example,
//     whose ext.remote.user_id is carol, and Carol, another user to the
//     network, is Carol-wlox3c@hooks.example, with a hash of Carol, when
//     carol came first, as user_ids here are told apart ignoring case
//     (aprond.Link.User).
//   - Each message posted, edited, or deleted in the room, but what came
//     from the network, which the server tells the bridge
//     (aprond.Link.Outbound), is POSTed to the network's URL in the same
//     JSON, with the same header, and its message_id here as its id, each
//     @id of a network's user, as its author's origin reads
//     (remote.Mentioned), as their ID there, @carol.
//     The network may answer a new message with {"id": "..."}, its own
//     ID of it, which the bridge records (aprond.Link.Record): a message
//     handed to the bridge again, such as after a restart, is not sent
//     again (bridge.Outbox). A network that answers 429 is sent the
//     message again after its Retry-After, and --every spaces what the
//     bridge sends.
//
// Someone here claims their user on the network with /hook claim <user>,
// which gives them a code to send as that user: once it arrives, the
// server asks them to let the bridge's link act as them (/delegate), and
// from then on their messages post as them. /hook unclaim <user> gives the
// user back to its remote user, as their own /undelegate does.
//
//	go run ./examples/webhook-bridge --webhook-bridge.address https://hooks.example \
//	  --webhook-bridge.secret ... --webhook-bridge.outbound https://hooks.example/in \
//	  --delegation webhook-bridge
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

func main() { aproncmd.Main(append(ext.Defaults(), &Bridge{})...) }

// Bridge relays between a room and a network of webhooks.
type Bridge struct {
	Settings struct {
		Address  string        `long:"address" description:"The network's address, such as https://hooks.example, which its users' user_ids here end with"`
		Secret   string        `long:"secret" description:"The secret both ways' calls carry in X-Hook-Secret"`
		Outbound string        `long:"outbound" description:"The URL each message posted in the room is POSTed to"`
		Channel  string        `long:"channel" default:"main" description:"The network's channel bridged to the room, as ext.remote.room_id names it"`
		Room     string        `long:"room" default:"general" description:"The Apron room bridged to the network"`
		Every    time.Duration `long:"every" description:"Send the network a message each this long at most (default: no limit)"`
	}
	host   *aprond.Host
	link   *aprond.Link
	claims *bridge.Claims
	outbox *bridge.Outbox
	client *http.Client
}

// hookMessage is a message as the network sends and receives it.
type hookMessage struct {
	User    string `json:"user"`
	Name    string `json:"name,omitempty"`
	Text    string `json:"text"`
	ID      string `json:"id,omitempty"`
	Edited  bool   `json:"edited,omitzero"`
	Deleted bool   `json:"deleted,omitzero"`
}

// secretHeader carries the shared secret both ways.
const secretHeader = "X-Hook-Secret"

func (*Bridge) Name() string { return "webhook-bridge" }
func (b *Bridge) Flags() any { return &b.Settings }

func (b *Bridge) Init(r *aprond.Registrar) error {
	if b.Settings.Address == "" || b.Settings.Secret == "" || b.Settings.Outbound == "" {
		return errors.New("set --webhook-bridge.address, --webhook-bridge.secret, and --webhook-bridge.outbound")
	}
	// The link acts in the room alone, which it bridges both ways, with
	// its edits and deletions.
	link, err := r.Remote(b.Settings.Address, aprond.LinkOptions{
		Rooms:        []aprond.LinkRoom{{Room: b.Settings.Room, Remote: b.Settings.Channel, Direction: aprond.LinkBoth}},
		Capabilities: aprond.CapEdits | aprond.CapDeletes,
	})
	if err != nil {
		return err
	}
	b.host, b.link, b.claims = r.Host, link, bridge.New(r.Host, link)
	b.outbox = bridge.NewOutbox(r.Host, link, bridge.Limit{Every: b.Settings.Every, Burst: 1})
	b.client = &http.Client{Timeout: 30 * time.Second}
	r.Handle("POST /webhook-bridge/hook", http.HandlerFunc(b.inbound))
	r.Command(aprond.Command{
		Name: "hook", Group: aprond.GroupMember,
		// Only people's accounts claim users.
		Available: func(u aprond.User, _ aprond.Room) bool { return u.Account && u.Owner == "" },
		Forms: []aprond.Form{
			{Name: "hook claim", Usage: "/hook claim <user>", Help: "prove that <user> on the network is you, to have what you send there posted as you, here", Run: b.claim},
			{Name: "hook unclaim", Usage: "/hook unclaim <user>", Help: "post what <user> sends on the network as its remote user again", Run: b.unclaim},
		},
	})
	r.FollowBy(link.Outbound, b.outbox.Handle(b.outbound))
	return nil
}

// claim gives the code to send as the user, which proves it is the
// person's; only then does the server ask them to let the bridge act as
// them.
func (b *Bridge) claim(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
	user := call.Args
	if !validUser(user) {
		return nil, call.UsageError("")
	}
	code, err := b.claims.Start(call.User.ID, call.Room.ID, user)
	if err != nil {
		return nil, err
	}
	call.Notice("To prove that **" + user + "** is you, send `!apron " + code + "` as " + user +
		" within ten minutes. The server then asks you to let the bridge post what you send there as you.")
	return nil, nil
}

// unclaim gives a user the person claimed back to its remote user, and
// revokes the link's grant once they claim no other.
func (b *Bridge) unclaim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	err := b.claims.Release(ctx, call.Args, call.User.ID)
	if errors.Is(err, bridge.ErrNotClaimed) {
		return nil, aprond.InvalidParams("You have not claimed " + call.Args)
	}
	return nil, err
}

// inbound takes a message from the network: a code that proves a claim,
// which posts nothing, or a message, which posts as the person who
// claimed its user, while they let the link act as them, or else as the
// user's remote user, and answers its message_id here.
func (b *Bridge) inbound(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(secretHeader)), []byte(b.Settings.Secret)) != 1 {
		http.Error(w, "wrong secret", http.StatusUnauthorized)
		return
	}
	var m hookMessage
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err == nil {
		err = json.Unmarshal(body, &m)
	}
	switch {
	case err != nil, !validUser(m.User), strings.TrimSpace(m.Text) == "" && !m.Deleted, (m.Edited || m.Deleted) && m.ID == "":
		http.Error(w, "send {user, name, text, id}, with a user of at most 256 bytes", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	if code, ok := strings.CutPrefix(m.Text, "!apron "); ok {
		if _, _, err := b.claims.Prove(ctx, m.User, code); err != nil {
			b.host.Logger().Warn("asking to act as the person who proved a user", "user", m.User, "error", err)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	name := m.Name
	if name == "" {
		name = m.User
	}
	// A remote user's first post joins it to the room.
	actor, person, err := b.claims.Actor(ctx, m.User, aprond.RemoteUserOptions{Name: name})
	mentions := b.mentions(m.Text, person)
	if err == nil && (m.Edited || m.Deleted) {
		b.change(w, r, actor, m, mentions)
		return
	}
	var messageID apron.LogID
	if err == nil {
		messageID, err = actor.Post(ctx, b.Settings.Room, m.Text, aprond.WithRemote(remote.Ext{RoomID: b.Settings.Channel, MessageID: m.ID}), aprond.Mention(mentions...))
	}
	if err != nil {
		b.host.Logger().Error("posting from the network", "user", m.User, "error", err)
		http.Error(w, "not posted", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]string{"message_id": messageID.String()})
}

// mentions are the users that text from the network mentions, of the
// person here who claimed its user (person) or not: its text is as the
// network sent it, which is read relative to its author's origin
// (recipes/trusted_federation.md, "Reading text"), and the bridge
// mentions only the network's users it knows, its remote users here. A
// remote user's @id is the network's, @carol for carol@hooks.example,
// and a person's, this server's, @carol@hooks.example.
func (b *Bridge) mentions(text string, person bool) []string {
	host := remote.IDHost(b.link.Address())
	return bridge.AtMentions(text, func(id string) (string, bool) {
		userID := id
		if !person && !strings.Contains(id, "@") {
			userID = id + "@" + host
		}
		return userID, b.networkID(userID) != ""
	})
}

// networkID is the user's ID on the network, of the user userID here: a
// remote user's of the link, "" for anyone else.
func (b *Bridge) networkID(userID string) string {
	// user_ids are told apart ignoring case: Carol@hooks.example is
	// carol's, but not Carol's, who is Carol-2.
	if u, ok := b.host.User(userID); ok && u.ID == userID && u.Remote.Server == b.link.Address() && u.Remote.Via == "" {
		return u.Remote.UserID
	}
	return ""
}

// hookText is the text of the message m on the network: each @id that
// mentions a user of the network, by the reading of text by its author's
// origin (remote.Mentioned), is @ and their ID there, theirs or
// the one a person here claimed; any other @id stays as it is.
func (b *Bridge) hookText(m apron.Message) string {
	return bridge.MapMentions(m.Body.Text, m.Body.Format == apron.Markdown, func(id string) (string, bool) {
		userID, ok := remote.Mentioned(m, id)
		if !ok {
			return "", false
		}
		if user := b.networkID(userID); user != "" {
			return "@" + user, true
		}
		if claimed := b.claims.IDs(userID); len(claimed) > 0 {
			return "@" + claimed[0], true
		}
		return "", false
	})
}

// validUser reports whether user is a network's user ID that a remote
// user takes (aprond.Link.User): at most 256 bytes of UTF-8, without
// control characters.
func validUser(user string) bool {
	return user != "" && len(user) <= 256 && utf8.ValidString(user) && !strings.ContainsFunc(user, unicode.IsControl)
}

// change edits or deletes the message of m's id as actor, the user who
// sent it: one the link's index does not know is refused, never posted
// as new, and one of another user's, too.
func (b *Bridge) change(w http.ResponseWriter, r *http.Request, actor *aprond.Actor, m hookMessage, mentions []string) {
	linked, ok := b.link.Find(b.Settings.Channel, m.ID)
	if !ok {
		http.Error(w, "no message has this id", http.StatusNotFound)
		return
	}
	var err error
	if m.Deleted {
		err = actor.Delete(r.Context(), linked.MessageID)
	} else {
		err = actor.Edit(r.Context(), linked.MessageID, m.Text, aprond.Mention(mentions...))
	}
	switch {
	case errors.Is(err, aprond.ErrDenied):
		http.Error(w, "the message is another user's", http.StatusForbidden)
	case err != nil:
		b.host.Logger().Error("changing a message from the network", "user", m.User, "error", err)
		http.Error(w, "not changed", http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// outbound POSTs a message posted, edited, or deleted in the room to the
// network's channel, which the link's Outbound picked, and names: not one
// from the network, which the bridge's link wrote (Event.Link). A message
// moved out of the room is gone from it, and is sent as deleted. A new
// message is sent once, through the outbox, which records the network's
// ID of it; a failed call fails the event, which FollowBy sends again
// later.
func (b *Bridge) outbound(ctx context.Context, channel string, e aprond.Event) error {
	m, ok := aprond.DecodeMessage(e)
	if !ok || strings.HasPrefix(m.From.UserID, "~") {
		return nil
	}
	deleted := m.Deleted || b.link.Moved(e, channel)
	out := hookMessage{User: m.From.UserID, Name: m.From.Name, Text: b.hookText(m), ID: m.MessageID.String(), Edited: m.PrevLogID != 0 && !deleted, Deleted: deleted}
	if deleted {
		out.Text = ""
	}
	if m.PrevLogID != 0 {
		return b.outbox.Send(ctx, channel, func(ctx context.Context) error {
			_, err := b.call(ctx, out)
			return err
		})
	}
	return b.outbox.Post(ctx, channel, m.MessageID, []string{m.Body.Text}, func(ctx context.Context, _ int, _ string) (string, error) {
		return b.call(ctx, out)
	})
}

// call POSTs m to the network, and returns the network's ID of it, if it
// answered one, or else m's own: an answer of 429 asks to call again
// after its Retry-After.
func (b *Bridge) call(ctx context.Context, m hookMessage) (string, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Settings.Outbound, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(secretHeader, b.Settings.Secret)
	response, err := b.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return "", bridge.RetryAfter(time.Duration(seconds)*time.Second, errors.New("the network answered "+response.Status))
	case response.StatusCode/100 != 2:
		return "", fmt.Errorf("the network answered %s", response.Status)
	}
	var answer struct {
		ID string `json:"id"`
	}
	if raw, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10)); len(raw) > 0 && json.Unmarshal(raw, &answer) == nil && answer.ID != "" {
		return answer.ID, nil
	}
	return m.ID, nil
}
