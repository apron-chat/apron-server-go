package aprond

import (
	"context"
	"slices"
	"sync"
	"testing"
)

// An extension takes over writes in the rooms it chooses: it answers them
// with a result or an error of its own, and saves nothing, while the
// server saves the others, and a link's writes are never taken over.
func TestTakeOver(t *testing.T) {
	var link *Link
	var taken []Write
	var mu sync.Mutex
	config := extensionConfig(testExtension{"mirror", func(r *Registrar) error {
		var err error
		link, err = r.Remote("wss://a.example/ws", LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "g", Direction: LinkIn, Hosted: true}}})
		r.TakeOver(func(_ context.Context, w *Write) (WriteResult, bool, error) {
			mu.Lock()
			taken = append(taken, *w)
			mu.Unlock()
			switch {
			case w.Method == "message" && w.Message.Body.Text == "mine":
				return WriteResult{}, false, nil
			case w.Method == "message":
				return WriteResult{MessageID: 42}, true, nil
			case w.Method == "reactions":
				return WriteResult{}, false, &Error{Code: CodeDenied, Message: "Refused there", Data: map[string]any{"ext": map[string]any{"remote": "removed"}}}
			}
			return WriteResult{RoomID: "thread-there"}, true, nil
		})
		return err
	}})
	_, httpServer := newTestServer(t, config)
	ctx := testContext(t)
	ada := dialTestClient(t, httpServer)
	if result := ada.result(t, "message", "m1", map[string]any{"room_id": "general", "body": map[string]any{"text": "taken"}}); result["message_id"] != "42" {
		t.Fatalf("taken over: %#v", result)
	}
	id, _ := save(t, ada, "m2", map[string]any{"room_id": "general", "body": map[string]any{"text": "mine"}})
	_, refused := replyAfter(t, ada, "reactions", "r1", map[string]any{"message_id": id, "emojis": []any{"👍"}})
	if code, remote := errorOf(refused); code != CodeDenied || remote != "removed" {
		t.Fatalf("reactions: %#v", refused)
	}
	if result := ada.result(t, "room_set", "s1", map[string]any{"parent_room_id": "general", "title": "T"}); result["room_id"] != "thread-there" {
		t.Fatalf("room_set: %#v", result)
	}
	// The link completes Ada's taken message, which the server granted
	// it, as Ada: not taken over.
	if _, err := link.Actor(ctx, ada.userID); err == nil {
		t.Fatal("the link acts as Ada, who granted it nothing")
	}
	actor, err := link.ApplyAs(ctx, ada.userID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := actor.Post(ctx, "general", "a copy"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var methods []string
	for _, w := range taken {
		methods = append(methods, w.Method)
		if w.UserID != ada.userID {
			t.Fatalf("taken %+v", w)
		}
	}
	if !slices.Equal(methods, []string{"message", "message", "reactions", "room_set"}) {
		t.Fatalf("taken: %v", methods)
	}
	if taken[2].Author != ada.userID || !slices.Equal(taken[2].Rooms, []string{"general"}) || taken[0].RequestID != "m1" {
		t.Fatalf("the reactions taken: %+v", taken[2])
	}
}

// A write that the writer's tier does not let it make is not taken over:
// the server refuses it, as without a takeover, so a user that may not
// write here writes nowhere else through a mirror either.
func TestTakeOverLeavesRefusedWrites(t *testing.T) {
	var taken int
	var mu sync.Mutex
	config := extensionConfig(testExtension{"mirror", func(r *Registrar) error {
		_, err := r.Remote("wss://a.example/ws", LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "g", Direction: LinkIn, Hosted: true}}})
		r.TakeOver(func(context.Context, *Write) (WriteResult, bool, error) {
			mu.Lock()
			taken++
			mu.Unlock()
			return WriteResult{MessageID: 42, RoomID: "there"}, true, nil
		})
		return err
	}})
	config.Access = newTestPolicy(Tiers{Guest: NewTier("guest", EveryRoom(""), TierOptions{Capabilities: []Capability{CapCreateRoom}, Refusal: "Read only"})})
	_, httpServer := newTestServer(t, config)
	guest := dialTestClient(t, httpServer)
	for _, request := range []struct {
		method string
		params map[string]any
	}{
		{"message", map[string]any{"room_id": "general", "body": map[string]any{"text": "hi"}}},
		{"room_set", map[string]any{"parent_room_id": "general", "title": "T"}},
		{"room_set", map[string]any{"room_id": "general", "title": "Mine"}},
	} {
		_, refused := replyAfter(t, guest, request.method, guest.nextID(request.method), request.params)
		if failure, _ := refused["error"].(map[string]any); failure["message"] != "Read only" {
			t.Fatalf("%s %v: %#v", request.method, request.params, refused)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if taken != 0 {
		t.Fatalf("%d refused writes were taken over", taken)
	}
}
