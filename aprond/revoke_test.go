package aprond

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// waitNoWrites waits until the server holds no write for a user, which a
// guest's sign-out may have retired.
func waitNoWrites(t *testing.T, app *Server, userID string) {
	t.Helper()
	app.mu.RLock()
	u := app.users.Get(userID)
	app.mu.RUnlock()
	if u == nil {
		t.Fatalf("no user %s", userID)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		app.mu.RLock()
		n := len(u.writes)
		app.mu.RUnlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still has %d writes", userID, n)
		}
	}
}

// Signing an account out ends the writes it has not finished: a write URL
// not yet used stops working, and live text being written ends with what
// arrived, its writer told why.
func TestSignOutEndsWrites(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]

	_, unusedURL, _ := liveCommand(t, a, "unused", map[string]any{"room_id": "general", "body": map[string]any{"text": "/embed-terminal later"}})
	_, liveURL, _ := liveCommand(t, a, "live", map[string]any{"room_id": "general", "body": map[string]any{"text": "/embed-terminal now"}})
	pipe, writerDone := startLiveWrite(t, app, liveURL, "partial")
	posted := b.notification(t, "message")
	a.notification(t, "message")

	app.mu.Lock()
	u := app.users.Get(a.userID)
	app.signOutLocked(u)
	app.unlock()

	if status := <-writerDone; status != http.StatusForbidden {
		t.Fatalf("live writer status %d", status)
	}
	_, _ = pipe.Write([]byte(" more"))
	_ = pipe.Close()
	finished := b.notification(t, "message")
	embeds := embedsOf(t, finished)
	if finished["message_id"] != posted["message_id"] || embeds[0]["output"] != "partial" {
		t.Fatalf("finished: %#v", finished)
	}
	if status, _, _ := httpDo(t, http.MethodPut, unusedURL, strings.NewReader("late"), ""); status != http.StatusNotFound {
		t.Fatalf("unused write URL after sign-out: %d", status)
	}
	app.mu.RLock()
	n := len(u.writes)
	app.mu.RUnlock()
	if n != 0 {
		t.Fatalf("writes left: %d", n)
	}
}

// Leaving a private room ends the writes into it: the room's members no
// longer include their author.
func TestLeavingAPrivateRoomEndsWritesIntoIt(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)
	roomID, _ := saveRoom(t, a, "secret", map[string]any{"title": "Secret", "private": true})
	_, intoRoom, _ := liveCommand(t, a, "into", map[string]any{"room_id": roomID, "body": map[string]any{"text": "/embed-terminal private"}})
	_, intoGeneral, _ := liveCommand(t, a, "general", map[string]any{"room_id": "general", "body": map[string]any{"text": "/embed-terminal public"}})

	leaveRoom(t, a, roomID)
	if status, _, _ := httpDo(t, http.MethodPut, intoRoom, strings.NewReader("late"), ""); status != http.StatusNotFound {
		t.Fatalf("write into a room left: %d", status)
	}
	// A write elsewhere goes on.
	app.mu.RLock()
	n := len(app.users.Get(a.userID).writes)
	app.mu.RUnlock()
	if n != 1 {
		t.Fatalf("writes left: %d", n)
	}
	if status, _, _ := httpDo(t, http.MethodPut, intoGeneral, strings.NewReader("done"), ""); status != http.StatusNoContent {
		t.Fatalf("write into general: %d", status)
	}
	waitNoWrites(t, app, a.userID)
}

// A write checks its author's access when it starts, as when an extension's
// allowlist dropped the account before it began.
func TestAWriteChecksItsAuthorWhenItStarts(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)
	roomID, _ := saveRoom(t, a, "secret", map[string]any{"title": "Secret", "private": true})
	_, writeURL, _ := liveCommand(t, a, "into", map[string]any{"room_id": roomID, "body": map[string]any{"text": "/embed-append hi"}})
	// Taken out of the room behind the server's back, with no leave to
	// end the write.
	app.mu.Lock()
	u := app.users.Get(a.userID)
	app.rooms.Leave(app.rooms.Get(roomID), u, u.from())
	app.unlock()
	if status, _, body := httpDo(t, http.MethodPut, writeURL, strings.NewReader("late"), ""); status != http.StatusForbidden || !strings.Contains(string(body), "may no longer write") {
		t.Fatalf("write by an author who lost access: %d %s", status, body)
	}
	waitNoWrites(t, app, a.userID)
}

// A guest that leaves, as by reloading its page, keeps writing what it
// started, even in a private room.
func TestAGuestsWriteOutlivesItsConnection(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)
	roomID, _ := saveRoom(t, a, "secret", map[string]any{"title": "Secret", "private": true})
	_, writeURL, _ := liveCommand(t, a, "into", map[string]any{"room_id": roomID, "body": map[string]any{"text": "/embed-terminal build"}})
	pipe, writerDone := startLiveWrite(t, app, writeURL, "step 1\n")
	_ = a.ws.CloseNow()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		app.mu.RLock()
		gone := app.users.Get(a.userID) == nil
		app.mu.RUnlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the guest was never retired")
		}
	}
	_, _ = pipe.Write([]byte("step 2\n"))
	_ = pipe.Close()
	if status := <-writerDone; status != http.StatusNoContent {
		t.Fatalf("writer status %d", status)
	}
}

// A tier change that takes away a capability ends the writes that need it,
// though the author is still admitted and still sees the room.
func TestLosingACapabilityEndsWrites(t *testing.T) {
	t.Parallel()
	mute := NewTier("mute", EveryRoom(""), TierOptions{})
	policy := newTestPolicy(Tiers{Others: []Tier{mute}})
	config := DefaultConfig()
	config.Access = policy
	app, httpServer := newTestServer(t, config)
	a := dialTestClient(t, httpServer)
	_, unusedURL, _ := liveCommand(t, a, "unused", map[string]any{"room_id": "general", "body": map[string]any{"text": "/embed-terminal later"}})
	_, liveURL, _ := liveCommand(t, a, "live", map[string]any{"room_id": "general", "body": map[string]any{"text": "/embed-terminal now"}})
	pipe, writerDone := startLiveWrite(t, app, liveURL, "partial")
	a.notification(t, "message")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := policy.core.SetTier(ctx, a.userID, GuestTier(), mute); err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-writerDone:
		if status != http.StatusForbidden {
			t.Fatalf("live writer status %d", status)
		}
	case <-ctx.Done():
		_ = pipe.Close()
		t.Fatal("the live write went on")
	}
	_ = pipe.Close()
	if status, _, _ := httpDo(t, http.MethodPut, unusedURL, strings.NewReader("late"), ""); status != http.StatusNotFound {
		t.Fatalf("unused write URL after losing write: %d", status)
	}
	waitNoWrites(t, app, a.userID)
}
