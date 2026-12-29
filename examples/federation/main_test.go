package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond/federation"
)

// The demo's flow: A shares Ops with B, Carol and Bob post on each side,
// and both rooms converge, each in its server's IDs.
func TestShare(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	a, b := startBoth(t, 300*time.Millisecond)
	var out bytes.Buffer
	d, err := share(ctx, a, b, &out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	hostA, hostB := remote.DisplayHost(a.Address), remote.DisplayHost(b.Address)
	for _, want := range []string{
		"Shared host · with " + hostB, "Shared remote · hosted by " + hostA, "bob@" + hostB, "carol@" + hostA,
		// B is connected, unless the short linger has passed already.
		"of " + hostA + ": mirroring, ", "Shared with " + hostB + " (" + b.Address + "): Ops (`" + d.Ops + "`); ",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output has no %q:\n%s", want, out.String())
		}
	}

	// A: Carol's message, and Bob's as his remote user, bob@<B's host>,
	// replying to hers, its mention hers on A, and its text as Bob wrote
	// it.
	onA, err := d.Carol.messages(ctx, d.Ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(onA) != 2 {
		t.Fatalf("A has %d messages: %+v", len(onA), onA)
	}
	carol, bob := onA[0], onA[1]
	if carol.From.UserID != "carol" || bob.From.UserID != "bob@"+hostB || bob.Body.Text != "Thanks @carol@"+hostA+", it looks good here." ||
		!slices.Equal(bob.Body.Mentions, []string{"carol"}) || bob.ReplyTo.MessageID != carol.MessageID {
		t.Fatalf("on A: %+v", onA)
	}
	if origin, _ := remote.Of(bob.Ext); origin.Server != b.Address || origin.UserID != "bob" {
		t.Fatalf("Bob's message's ext.remote on A: %+v", origin)
	}
	if roomRemote, ok := remote.Of(mustRoom(t, d.Carol, d.Ops).Ext); !ok || !roomRemote.Equal(remote.Ext{Links: []string{b.Address}}) {
		t.Fatalf("Ops's ext.remote on A: %+v, %v", roomRemote, ok)
	}

	// B: copies of both, which name A's room and messages, Carol's as her
	// remote user, carol@<A's host>, and Bob's as Bob.
	onB, err := d.Bob.messages(ctx, d.Mirror)
	if err != nil {
		t.Fatal(err)
	}
	if len(onB) != 2 {
		t.Fatalf("B has %d messages: %+v", len(onB), onB)
	}
	for i, m := range onB {
		origin, _ := remote.Of(m.Ext)
		if origin.Server != a.Address || origin.RoomID != d.Ops || origin.MessageID != onA[i].MessageID.String() || origin.At != onA[i].MessageID {
			t.Fatalf("the copy of %q on B: %+v", onA[i].Body.Text, origin)
		}
	}
	if from, _ := remote.Of(onB[0].Ext); onB[0].From.UserID != "carol@"+hostA || from.UserID != "carol" || onB[0].Body.Text != carol.Body.Text {
		t.Fatalf("Carol's copy on B: %+v", onB[0])
	}
	if onB[1].From.UserID != "bob" || onB[1].Body.Text != "Thanks @carol@"+hostA+", it looks good here." ||
		!slices.Equal(onB[1].Body.Mentions, []string{"carol@" + hostA}) || onB[1].ReplyTo.MessageID != onB[0].MessageID {
		t.Fatalf("Bob's message on B: %+v", onB[1])
	}
	room := mustRoom(t, d.Bob, d.Mirror)
	if roomRemote, _ := remote.Of(room.Ext); !roomRemote.Equal(remote.Ext{Server: a.Address, RoomID: d.Ops}) || room.Title != "Ops" {
		t.Fatalf("the mirror room on B: %+v", room)
	}

	// With nothing to do for the linger, B's connection to A closes; A's
	// webhook call wakes it for Carol's next message.
	eventually(t, "B's mirror sleeps", func() bool {
		state, _ := b.Remote.Mirroring(a.Address)
		return state == federation.MirrorAsleep
	})
	if notice, err := d.AdminB.command(ctx, "", "/remote list"); err != nil || !strings.Contains(notice, "mirroring, asleep, until "+hostA+" wakes it") {
		t.Fatalf("/remote list on B: %q, %v", notice, err)
	}
	posted, err := d.Carol.Post(ctx, apron.MessageParams{RoomID: d.Ops, Body: apron.Body{Text: "Are you awake?"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Bob.await(ctx, d.Mirror, func(m apron.Message) bool {
		origin, _ := remote.Of(m.Ext)
		return origin.MessageID == posted.MessageID.String()
	}); err != nil {
		t.Fatalf("Carol's message after B slept: %v", err)
	}
	if sent := a.App.Stats().Pushes["webhook"].Sent; sent == 0 {
		t.Fatal("A called no webhook")
	}
}

// The command runs the demo, and stops.
func TestRun(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--a", "127.0.0.1:0", "--b", "127.0.0.1:0"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Connected: room") || !strings.Contains(out.String(), `mentions ["carol"]`) {
		t.Fatalf("the output:\n%s", out.String())
	}
}

// startBoth starts A and B, with their stores in the test's directory,
// and stops them when it ends.
func startBoth(t *testing.T, linger time.Duration) (a, b *server) {
	t.Helper()
	dir := t.TempDir()
	var servers []*server
	for _, name := range []string{"A", "B"} {
		s, err := start(name, "localhost:0", filepath.Join(dir, name), linger, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		servers = append(servers, s)
	}
	return servers[0], servers[1]
}

// mustRoom is the room record of roomID, as p sees it.
func mustRoom(t *testing.T, p *person, roomID string) apron.RoomView {
	t.Helper()
	room, err := p.room(t.Context(), roomID)
	if err != nil {
		t.Fatal(err)
	}
	return room
}

// eventually waits until ok, or fails the test.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
