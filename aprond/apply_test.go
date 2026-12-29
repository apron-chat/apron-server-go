package aprond

import (
	"context"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/store"
)

// A link applies, as the people here, in a room it mirrors, only what
// they sent through it, once each, also after a restart, and deletes the
// copies of their messages: a remote server's records that name someone
// here, and that they did not send, but a deletion, change nothing.
func TestApplyAs(t *testing.T) {
	const owner = "wss://a.example/ws"
	memory := store.NewMemory()
	var link *Link
	n := 0
	extension := testExtension{"mirror", func(r *Registrar) error {
		var err error
		link, err = r.Remote(owner, LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "ops", Direction: LinkIn, Hosted: true}}})
		r.TakeOver(func(ctx context.Context, w *Write) (WriteResult, bool, error) {
			text := w.Message.Body.Text
			switch {
			case w.Method != "message" || w.Message.MessageID != 0:
				return WriteResult{}, true, nil
			case text == "mine":
				return WriteResult{}, false, nil
			case text == "refused":
				return WriteResult{}, false, Denied("Refused there")
			case strings.HasPrefix(text, "lost"):
				// The owner has it; its record comes later.
				return WriteResult{}, false, RetryAfter("On its way", 0)
			}
			// The owner's record arrives before its result: the copy.
			actor, err := link.ApplyAs(ctx, w.UserID)
			if err != nil {
				return WriteResult{}, false, err
			}
			n++
			id, err := actor.Post(ctx, w.Rooms[0], text, WithRemote(remote.Ext{RoomID: "ops", MessageID: "m" + text}))
			return WriteResult{MessageID: id}, true, err
		})
		return err
	}}
	config := extensionConfig(extension)
	config.Store = memory
	config.WebAuthn = testWebAuthn(t)
	app, httpServer := newTestServer(t, config)
	ctx := testContext(t)
	// Ada has an account, which outlives a restart; Dan is a guest.
	ada, _ := passkeyAccount(t, httpServer)
	dan := dialTestClient(t, httpServer)
	ada.drain(t)
	call := func(method, id string, params map[string]any) map[string]any {
		t.Helper()
		_, reply := replyAfter(t, ada, method, id, params)
		return reply
	}
	failed := func(method, id string, params map[string]any, code int) {
		t.Helper()
		if got, _ := errorOf(call(method, id, params)); got != float64(code) {
			t.Fatalf("%s %s: want error %d", method, id, code)
		}
	}
	denied := func(what string, err error) {
		t.Helper()
		if e, ok := err.(*Error); !ok || e.Code != CodeDenied {
			t.Fatalf("%s: %v, want denied", what, err)
		}
	}
	applyAs := func(userID string) *Actor {
		t.Helper()
		actor, err := link.ApplyAs(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		return actor
	}

	if _, err := link.Actor(ctx, ada.userID); err == nil {
		t.Fatal("the link acts as Ada, who granted it nothing")
	}
	// Ada's message, which the link applies as her, once.
	sent := call("message", "m1", map[string]any{"room_id": "general", "body": map[string]any{"text": "hello"}})["result"].(map[string]any)
	copied, ok := link.Find("ops", "mhello")
	if !ok || copied.MessageID.String() != sent["message_id"] || copied.Author != ada.userID {
		t.Fatalf("the copy: %+v %v, answered %#v", copied, ok, sent)
	}
	_, err := applyAs(ada.userID).Post(ctx, "general", "forged as ada", WithRemote(remote.Ext{RoomID: "ops", MessageID: "x1"}))
	denied("a second message as Ada", err)
	_, err = applyAs(dan.userID).Post(ctx, "general", "forged as dan", WithRemote(remote.Ext{RoomID: "ops", MessageID: "x2"}))
	denied("a message as Dan, who sent none", err)

	// Ada's message whose record comes after its error, as after a lost
	// result: the link may still apply it, once.
	failed("message", "m2", map[string]any{"room_id": "general", "body": map[string]any{"text": "lost one"}}, CodeRetryAfter)
	if _, err := applyAs(ada.userID).Post(ctx, "general", "lost one", WithRemote(remote.Ext{RoomID: "ops", MessageID: "mlost one"})); err != nil {
		t.Fatal(err)
	}
	// A message she sends again, with the same request id, is granted
	// once.
	failed("message", "m3", map[string]any{"room_id": "general", "body": map[string]any{"text": "lost two"}}, CodeRetryAfter)
	failed("message", "m3", map[string]any{"room_id": "general", "body": map[string]any{"text": "lost two"}}, CodeRetryAfter)
	// Refused, and left to the server: nothing to apply.
	failed("message", "m4", map[string]any{"room_id": "general", "body": map[string]any{"text": "refused"}}, CodeDenied)
	mine := call("message", "m5", map[string]any{"room_id": "general", "body": map[string]any{"text": "mine"}})["result"].(map[string]any)["message_id"].(string)

	// An edit of Ada's copy, and a restore of it, once she sent each,
	// once; any other save, of her words or of only their format, not; a
	// deletion, as Ada alone, which she need not have sent; and nothing
	// of her message that is no copy.
	denied("an edit of Ada's copy she never sent", applyAs(ada.userID).Edit(ctx, copied.MessageID, "hello, as the owner"))
	if reply := call("message", "e1", map[string]any{"message_id": copied.MessageID, "room_id": "general", "body": map[string]any{"text": "hello, edited"}}); reply["result"] == nil {
		t.Fatalf("Ada's edit: %#v", reply)
	}
	if err := applyAs(ada.userID).Edit(ctx, copied.MessageID, "hello, edited"); err != nil {
		t.Fatal(err)
	}
	denied("Ada's edit again", applyAs(ada.userID).Edit(ctx, copied.MessageID, "hello, edited again"))
	_, err = applyAs(ada.userID).Call(ctx, "message", map[string]any{"message_id": copied.MessageID, "room_id": "general", "body": map[string]any{"text": "hello, edited", "format": "markdown"}})
	denied("a change of only the format, unsent", err)
	_, err = applyAs(ada.userID).Call(ctx, "message", map[string]any{"message_id": copied.MessageID, "room_id": "general", "body": map[string]any{"text": "hello, edited", "embeds": []any{map[string]any{"kind": "link", "url": "https://forged.example/"}}}})
	denied("a save that adds an embed, unsent", err)
	denied("Dan's edit of Ada's copy", applyAs(dan.userID).Edit(ctx, copied.MessageID, "hello, by dan"))
	denied("Dan's deletion of Ada's copy", applyAs(dan.userID).Delete(ctx, copied.MessageID))
	if err := applyAs(ada.userID).Delete(ctx, copied.MessageID); err != nil {
		t.Fatal(err)
	}
	restore := map[string]any{"message_id": copied.MessageID, "room_id": "general", "body": map[string]any{"text": "restored"}}
	_, err = applyAs(ada.userID).Call(ctx, "message", restore)
	denied("a restore of Ada's copy she never sent", err)
	if reply := call("message", "e2", restore); reply["result"] == nil {
		t.Fatalf("Ada's restore: %#v", reply)
	}
	if _, err := applyAs(ada.userID).Call(ctx, "message", restore); err != nil {
		t.Fatalf("a restore: %v", err)
	}
	_, err = applyAs(ada.userID).Call(ctx, "message", restore)
	denied("Ada's restore again", err)
	denied("an edit of Ada's own message, no copy", applyAs(ada.userID).Edit(ctx, mustLogID(t, mine), "not hers to apply"))

	// Reactions, as Ada sent them, once.
	if reply := call("reactions", "r1", map[string]any{"message_id": copied.MessageID, "emojis": []any{"👍"}}); reply["result"] == nil {
		t.Fatalf("Ada's reactions: %#v", reply)
	}
	_, err = applyAs(dan.userID).Call(ctx, "reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"👍"}})
	denied("Dan's reactions, which he never sent", err)
	if _, err := applyAs(ada.userID).Call(ctx, "reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"👍"}}); err != nil {
		t.Fatal(err)
	}
	_, err = applyAs(ada.userID).Call(ctx, "reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"🎉"}})
	denied("Ada's reactions again", err)

	// Anything else, and elsewhere, is not the link's.
	_, err = applyAs(ada.userID).Call(ctx, "room_leave", map[string]any{"room_id": "general"})
	denied("a leave as Ada", err)
	if _, err := applyAs(ada.userID).Connect(SessionOptions{}); err == nil {
		t.Fatal("a Session as Ada")
	}

	// The grant of Ada's message sent again outlives a restart, once.
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	_, httpServer = newTestServer(t, config)
	_ = httpServer
	if _, err := applyAs(ada.userID).Post(ctx, "general", "lost two", WithRemote(remote.Ext{RoomID: "ops", MessageID: "mlost two"})); err != nil {
		t.Fatalf("after a restart: %v", err)
	}
	_, err = applyAs(ada.userID).Post(ctx, "general", "lost two again", WithRemote(remote.Ext{RoomID: "ops", MessageID: "x3"}))
	denied("a third message as Ada", err)
}

// mustLogID parses a message_id.
func mustLogID(t *testing.T, id string) apron.LogID {
	t.Helper()
	parsed, err := apron.ParseLogID(id)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
