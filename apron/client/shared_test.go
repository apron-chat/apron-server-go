package client_test

import (
	"encoding/json/jsontext"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/internal/testhook"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/sharecheck"
)

// TestSharedValuesChecked changes a frame OnFrame was given, which is
// OnFrame's own, and sees nothing caught, then the connection's identity,
// as a caller must not, and sees the change caught (package sharecheck).
func TestSharedValuesChecked(t *testing.T) {
	if !sharecheck.Enabled() {
		t.Skip("shared values are not checked in this binary")
	}
	var mu sync.Mutex
	var caught []string
	testhook.SharedChanged = func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		caught = append(caught, msg)
	}
	t.Cleanup(func() { testhook.SharedChanged = nil })
	await := func(what string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			mu.Lock()
			got := caught
			caught = nil
			mu.Unlock()
			if len(got) > 0 {
				if !strings.Contains(got[0], what) {
					t.Fatalf("caught %q, want a change of %s", got, what)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no change of %s caught", what)
			}
		}
	}

	ctx := timeout(t)
	url := newChat(server.Config{}).serve(t)
	ada := dial(t, url, apron.AuthParams{Scheme: "token", Token: "ada"}, client.OnFrame(func(f apron.Frame) {
		if head, err := f.Head(); err == nil && head.Method == "message" {
			head.Params[1] = ' '
		}
	}))
	if _, err := ada.Post(ctx, text("hi")); err != nil {
		t.Fatal(err)
	}
	// The frame changed is OnFrame's own: a request after it is answered,
	// with nothing caught.
	if _, err := ada.Post(ctx, text("again")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(caught) != 0 {
		t.Fatalf("caught %q for a frame of OnFrame's own", caught)
	}
	mu.Unlock()

	if _, err := ada.Me(ctx, apron.MeParams{Ext: apron.Ext{"x": jsontext.Value(`{"a":1}`)}}); err != nil {
		t.Fatal(err)
	}
	u := ada.Identity()
	if len(u.Ext["x"]) == 0 {
		t.Fatalf("identity %+v has no ext", u)
	}
	u.Ext["x"][1] = ' '
	ada.Close()
	await("a connection's identity")
}
