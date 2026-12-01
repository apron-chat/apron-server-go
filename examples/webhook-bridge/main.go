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
//     A message sent again, with the same id, is posted once. With
//     "edited": true, it edits the message of its id, and with "deleted":
//     true, deletes it; one of an id the bridge does not know is refused,
//     never posted as new.
//   - Each message posted, edited, or deleted in the room, but what came
//     from the network, which the server tells the bridge
//     (aprond.Link.Outbound), is POSTed to the network's URL in the same
//     JSON, with the same header, and its message_id here as its id.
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
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

func main() { aproncmd.Main(&Bridge{}) }

// Bridge relays between a room and a network of webhooks.
type Bridge struct {
	Settings struct {
		Address  string `long:"address" description:"The network's address, such as https://hooks.example, which its users' user_ids here end with"`
		Secret   string `long:"secret" description:"The secret both ways' calls carry in X-Hook-Secret"`
		Outbound string `long:"outbound" description:"The URL each message posted in the room is POSTed to"`
		Channel  string `long:"channel" default:"main" description:"The network's channel bridged to the room, as ext.remote.room_id names it"`
		Room     string `long:"room" default:"general" description:"The Apron room bridged to the network"`
	}
	host   *aprond.Host
	link   *aprond.Link
	claims *bridge.Claims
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
		Rooms:        map[string]aprond.LinkRoom{b.Settings.Room: {Remote: b.Settings.Channel}},
		Capabilities: aprond.CapEdits,
	})
	if err != nil {
		return err
	}
	b.host, b.link, b.claims = r.Host, link, bridge.New(r.Host, link)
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
	r.FollowBy(link.Outbound, b.outbound)
	return nil
}

// claim gives the code to send as the user, which proves it is the
// person's; only then does the server ask them to let the bridge act as
// them.
func (b *Bridge) claim(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
	user := call.Args
	if _, err := apron.RemoteUserID(user, b.link.Address()); err != nil {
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
	_, idErr := apron.RemoteUserID(m.User, b.link.Address())
	switch {
	case err != nil, idErr != nil, strings.TrimSpace(m.Text) == "" && !m.Deleted, (m.Edited || m.Deleted) && m.ID == "":
		http.Error(w, "send {user, name, text, id}, with a user an Apron mention holds", http.StatusBadRequest)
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
	actor, _, err := b.claims.Actor(ctx, m.User, aprond.RemoteUserOptions{Name: name})
	if err == nil && (m.Edited || m.Deleted) {
		b.change(w, r, actor, m)
		return
	}
	var messageID apron.LogID
	if err == nil {
		messageID, err = actor.Post(ctx, b.Settings.Room, m.Text, aprond.WithRemote(apron.Remote{RoomID: b.Settings.Channel, MessageID: m.ID}))
	}
	if err != nil {
		b.host.Logger().Error("posting from the network", "user", m.User, "error", err)
		http.Error(w, "not posted", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]string{"message_id": messageID.String()})
}

// change edits or deletes the message of m's id as actor, the user who
// sent it: one the link's index does not know is refused, never posted
// as new, and one of another user's, too.
func (b *Bridge) change(w http.ResponseWriter, r *http.Request, actor *aprond.Actor, m hookMessage) {
	linked, ok := b.link.Find(b.Settings.Channel, m.ID)
	if !ok {
		http.Error(w, "no message has this id", http.StatusNotFound)
		return
	}
	var err error
	if m.Deleted {
		err = actor.Delete(r.Context(), linked.MessageID)
	} else {
		err = actor.Edit(r.Context(), linked.MessageID, m.Text)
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
// network, which the link's Outbound picked: not one from the network,
// which the bridge's link wrote (Event.Link). A failed call fails the
// event, which FollowBy sends again later.
func (b *Bridge) outbound(ctx context.Context, e aprond.Event) error {
	m, ok := aprond.DecodeMessage(e)
	if !ok || strings.HasPrefix(m.From.UserID, "~") {
		return nil
	}
	body, err := json.Marshal(hookMessage{User: m.From.UserID, Name: m.From.Name, Text: m.Body.Text, ID: m.MessageID.String(), Edited: m.PrevLogID != 0 && !m.Deleted, Deleted: m.Deleted})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, b.Settings.Outbound, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(secretHeader, b.Settings.Secret)
	response, err := b.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("the network answered %s", response.Status)
	}
	return nil
}
