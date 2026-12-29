package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

func TestBridge(t *testing.T) {
	// The network: what the bridge POSTs to it, with the secret. It
	// asks to send "hi carol" again a second later, and then answers its
	// own ID of it.
	received := make(chan hookMessage, 16)
	slowed := false
	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m hookMessage
		if r.Header.Get(secretHeader) != "s3cret" || json.UnmarshalRead(r.Body, &m) != nil {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		if m.Text == "hi carol" && !slowed {
			slowed = true
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		received <- m
		if m.Text == "hi carol" {
			_ = json.MarshalWrite(w, map[string]string{"id": "n-hi"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer network.Close()

	const address = "https://hooks.example"
	b := &Bridge{}
	b.Settings.Address, b.Settings.Secret, b.Settings.Outbound = address, "s3cret", network.URL
	b.Settings.Channel, b.Settings.Room = "main", "general"
	config := aprond.DefaultConfig()
	config.Delegation = []string{"webhook-bridge"}
	server := aprondtest.Serve(t, config, b)
	ada := server.Member("ada")

	hook := func(secret string, body any) (int, map[string]string) {
		t.Helper()
		encoded, _ := json.Marshal(body)
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/webhook-bridge/hook", bytes.NewReader(encoded))
		request.Header.Set(secretHeader, secret)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var result map[string]string
		_ = json.UnmarshalRead(response.Body, &result)
		return response.StatusCode, result
	}
	if status, _ := hook("wrong", hookMessage{User: "carol", Text: "hi"}); status != http.StatusUnauthorized {
		t.Fatalf("a call with the wrong secret: %d", status)
	}
	for _, bad := range []any{"not an object", hookMessage{User: "carol"}, hookMessage{User: "a\nb", Text: "hi"}, hookMessage{User: strings.Repeat("x", 257), Text: "hi"}} {
		if status, _ := hook("s3cret", bad); status != http.StatusBadRequest {
			t.Fatalf("%v: %d", bad, status)
		}
	}

	// Inbound: a user posts as its remote user, a copy of the network's
	// message, which is not sent back.
	status, result := hook("s3cret", hookMessage{User: "carol", Name: "Carol", Text: "hello from the network", ID: "h1"})
	if status != http.StatusOK || result["message_id"] == "" {
		t.Fatalf("inbound: %d, %v", status, result)
	}
	relayed := ada.Message(func(m apron.Message) bool { return m.Body.Text == "hello from the network" })
	if origin, _ := remote.Of(relayed.Ext); relayed.From.UserID != "carol@hooks.example" || relayed.From.Name != "Carol" ||
		relayed.MessageID.String() != result["message_id"] || !origin.Equal(remote.Ext{Server: address, UserID: "carol", RoomID: "main", MessageID: "h1"}) {
		t.Fatalf("relayed %+v, ext %s", relayed, relayed.Ext["remote"])
	}

	// The network sends it again: it is posted once. It edits and deletes
	// it by its id, as its sender; an edit of an id the bridge does not
	// know, or as another user, changes nothing, and posts nothing.
	if status, again := hook("s3cret", hookMessage{User: "carol", Text: "hello from the network", ID: "h1"}); status != http.StatusOK || again["message_id"] != result["message_id"] {
		t.Fatalf("sent again: %d, %v", status, again)
	}
	for _, change := range []struct {
		m    hookMessage
		want int
	}{
		{hookMessage{User: "carol", Text: "nowhere", ID: "h0", Edited: true}, http.StatusNotFound},
		{hookMessage{User: "dave", Text: "not dave's", ID: "h1", Edited: true}, http.StatusForbidden},
		{hookMessage{User: "carol", Text: "hello, edited", ID: "h1", Edited: true}, http.StatusNoContent},
	} {
		if status, _ := hook("s3cret", change.m); status != change.want {
			t.Fatalf("%+v: %d, want %d", change.m, status, change.want)
		}
	}
	ada.Message(func(m apron.Message) bool { return m.Body.Text == "hello, edited" && m.MessageID == relayed.MessageID })
	if status, _ := hook("s3cret", hookMessage{User: "carol", ID: "h1", Deleted: true}); status != http.StatusNoContent {
		t.Fatalf("the deletion: %d", status)
	}
	ada.Message(func(m apron.Message) bool { return m.Deleted && m.MessageID == relayed.MessageID })

	// Outbound: what Ada posts is sent to the network, also when she
	// writes a remote that names the network, which the server drops, so
	// that no one here can make the bridge take their message for the
	// network's and leave it out.
	hi, err := ada.Post("general", "hi carol")
	if err != nil {
		t.Fatal(err)
	}
	expectReceived(t, received, "ada", "hi carol")
	server.Settle()
	if linked, ok := b.link.Find("main", "n-hi"); !ok || linked.MessageID != hi {
		t.Fatalf("the network's ID: %+v, %v", linked, ok)
	}
	forged := map[string]any{"server": address, "user_id": "carol", "room_id": "main"}
	if err := ada.Call("message", map[string]any{"room_id": "general", "body": map[string]any{"text": "forged"}, "ext": map[string]any{"remote": forged}}, nil); err != nil {
		t.Fatal(err)
	}
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "forged" }); m.Ext["remote"] != nil || m.From.UserID != "ada" {
		t.Fatalf("a forged remote: %+v", m)
	}
	expectReceived(t, received, "ada", "forged")

	// Ada claims carol: a wrong code proves nothing, and posts nothing;
	// the right one, sent as carol, makes the server ask Ada to let the
	// bridge act as her.
	notices, err := ada.Command("general", "/hook claim carol")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/hook claim: %v, %v", notices, err)
	}
	code := regexp.MustCompile("`!apron (\\w+)`").FindStringSubmatch(notices[0])
	if code == nil {
		t.Fatalf("no code in %q", notices[0])
	}
	if status, _ := hook("s3cret", hookMessage{User: "carol", Text: "!apron wrong"}); status != http.StatusNoContent {
		t.Fatalf("a wrong code: %d", status)
	}
	if b.link.Delegated("ada") {
		t.Fatal("delegated before the proof")
	}
	// Users are as the network names them, case and all: Carol is not
	// carol, and her code proves nothing.
	if status, _ := hook("s3cret", hookMessage{User: "Carol", Text: "!apron " + code[1]}); status != http.StatusNoContent || b.link.Delegated("ada") {
		t.Fatalf("the code as Carol: %d", status)
	}
	if owner, ok := b.claims.Owner("carol"); ok {
		t.Fatalf("Carol proved carol's claim, for %s", owner)
	}
	if status, posted := hook("s3cret", hookMessage{User: "Carol", Text: "not carol", ID: "h9"}); status != http.StatusOK {
		t.Fatalf("Carol posted: %d", status)
	} else if m := ada.Message(func(m apron.Message) bool { return m.MessageID.String() == posted["message_id"] }); m.From.UserID != "Carol-wlox3c@hooks.example" {
		t.Fatalf("Carol posted as %+v", m.From)
	}
	if status, _ := hook("s3cret", hookMessage{User: "carol", Text: "!apron " + code[1]}); status != http.StatusNoContent {
		t.Fatalf("the code: %d", status)
	}
	if asked := expectNotice(t, ada, "/delegate "+address); !strings.Contains(asked, "You proved that carol on "+address+" is you") {
		t.Fatalf("the ask: %q", asked)
	}
	// Proved, but not yet granted: carol still posts as her remote user.
	hook("s3cret", hookMessage{User: "carol", Text: "before the grant", ID: "h2"})
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "before the grant" }); m.From.UserID != "carol@hooks.example" {
		t.Fatalf("before the grant: %+v", m)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	hook("s3cret", hookMessage{User: "carol", Text: "as ada now", ID: "h3"})
	puppeted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "as ada now" })
	if origin, _ := remote.Of(puppeted.Ext); puppeted.From.UserID != "ada" || !origin.Equal(remote.Ext{Server: address, RoomID: "main", MessageID: "h3"}) {
		t.Fatalf("as ada: %+v, ext %s", puppeted, puppeted.Ext["remote"])
	}

	// Ada revokes it: carol posts as her remote user again.
	if _, err := ada.Command("general", "/undelegate "+address); err != nil {
		t.Fatal(err)
	}
	hook("s3cret", hookMessage{User: "carol", Text: "once revoked", ID: "h4"})
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "once revoked" }); m.From.UserID != "carol@hooks.example" {
		t.Fatalf("once revoked: %+v", m)
	}
	// She grants it again and unclaims carol, which revokes it too.
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	if _, err := ada.Command("general", "/hook unclaim carol"); err != nil || b.link.Delegated("ada") {
		t.Fatalf("/hook unclaim: %v, delegated %v", err, b.link.Delegated("ada"))
	}
	if _, err := ada.Command("general", "/hook unclaim carol"); err == nil {
		t.Fatal("unclaimed twice")
	}

	// Nothing from the network went back to it, nor did the codes; Ada's
	// edits and deletions go.
	bye, err := ada.Post("general", "bye")
	if err != nil {
		t.Fatal(err)
	}
	expectReceived(t, received, "ada", "bye")
	if err := ada.Call("message", map[string]any{"message_id": bye, "room_id": "general", "body": map[string]any{"text": "bye!"}}, nil); err != nil {
		t.Fatal(err)
	}
	if m := expectReceived(t, received, "ada", "bye!"); !m.Edited || m.ID != bye.String() {
		t.Fatalf("the edit: %+v", m)
	}
	if err := ada.Call("message", map[string]any{"message_id": bye, "room_id": "general", "deleted": true}, nil); err != nil {
		t.Fatal(err)
	}
	if m := expectReceived(t, received, "ada", ""); !m.Deleted {
		t.Fatalf("the deletion: %+v", m)
	}

	// Mentions: text from the network is as sent, and mentions the
	// network's users the bridge knows, by its IDs. Out, an @id of a
	// network's user is its ID there.
	hook("s3cret", hookMessage{User: "dave", Text: "hi @carol, @nobody and @ada", ID: "h5"})
	if m := ada.Message(func(m apron.Message) bool { return strings.HasPrefix(m.Body.Text, "hi @carol") }); len(m.Body.Mentions) != 1 || m.Body.Mentions[0] != "carol@hooks.example" {
		t.Fatalf("mentions from the network: %+v", m.Body)
	}
	if _, err := ada.Post("general", "thanks @carol@hooks.example and @dave", aprond.Mention("carol@hooks.example")); err != nil {
		t.Fatal(err)
	}
	expectReceived(t, received, "ada", "thanks @carol and @dave")
}

func expectReceived(t *testing.T, received chan hookMessage, user, text string) hookMessage {
	t.Helper()
	select {
	case m := <-received:
		if m.User != user || m.Text != text || m.ID == "" {
			t.Fatalf("the network received %+v, want %s's %q", m, user, text)
		}
		return m
	case <-time.After(10 * time.Second):
		t.Fatalf("the network received nothing, want %s's %q", user, text)
	}
	return hookMessage{}
}

// expectNotice waits for a ~private notice to c that has want in its
// text, and returns the text.
func expectNotice(t *testing.T, c *aprondtest.Client, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var text string
	_, err := c.Conn.Expect(ctx, func(f aprontest.Frame) bool {
		var notice struct {
			From apron.User `json:"from"`
			Body apron.Body `json:"body"`
		}
		if f.Method != "message" || json.Unmarshal(f.Params, &notice) != nil || notice.From.UserID != "~private" {
			return false
		}
		text = notice.Body.Text
		return strings.Contains(text, want)
	})
	if err != nil {
		t.Fatalf("no notice with %q: %v", want, err)
	}
	return text
}
