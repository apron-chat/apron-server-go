package server_test

import (
	"context"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/internal/allocs"
	"github.com/apron-chat/apron-server-go/apron/internal/benchchat"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// The allocation budgets of the paths PROFILING.md calls cheap (package
// internal/allocs). A budget is what the path costs now: a change that
// lowers it lowers the budget too.

// Sending one frame to many connections allocates nothing for each
// recipient (PROFILING.md, "Encode once, send to many"): Conn.Send to
// each, Server.Broadcast, with a filter or without, and Server.BroadcastTo
// cost what they cost for 10 connections for 100.
func TestBudgetFanout(t *testing.T) {
	allocs.Skip(t)
	frame, err := apron.Encode(apron.Message{MessageID: 1_700_000_000_000, LogID: 1_700_000_000_000, RoomID: "general", From: apron.User{UserID: "guest_1"}, Body: apron.Body{Text: "Hello"}})
	if err != nil {
		t.Fatal(err)
	}
	sends := map[string]struct {
		send func(s *server.Server, conns []*server.Conn)
		// budget is what one send costs, whatever the connections: the
		// list of writers to wake (Broadcast), and BroadcastTo's iterator
		// and loop.
		budget float64
	}{
		"Conn.Send": {func(_ *server.Server, conns []*server.Conn) {
			for _, c := range conns {
				c.Send(frame)
			}
		}, 0},
		"Server.Broadcast": {func(s *server.Server, _ []*server.Conn) { s.Broadcast(frame, nil) }, 1},
		"Server.Broadcast with a filter": {func(s *server.Server, _ []*server.Conn) {
			s.Broadcast(frame, func(c *server.Conn) bool { return c.UserID() != "" })
		}, 1},
		"Server.BroadcastTo": {func(s *server.Server, conns []*server.Conn) { s.BroadcastTo(frame, slices.Values(conns)) }, 4},
	}
	measure := func(t *testing.T, n int, send func(*server.Server, []*server.Conn)) float64 {
		chat := benchchat.New(server.Config{})
		sink := benchchat.NewSink()
		ts := chat.Open(n, sink, nil)
		defer chat.CloseAll(ts)
		conns := chat.Server.Conns()
		target := sink.Total()
		return allocs.Of(func() {
			target += int64(n)
			send(chat.Server, conns)
			sink.Wait(target)
		})
	}
	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			few, many := measure(t, 10, send.send), measure(t, 100, send.send)
			if many > few {
				t.Errorf("%s allocates for each recipient: %v times for 10 connections, %v for 100; budget: 0 for each recipient", name, few, many)
			}
			if few > send.budget {
				t.Errorf("%s allocates %v times for 10 connections; budget: %v", name, few, send.budget)
			}
		})
	}
}

// A server frame encoded once (Server.EncodeServerInfo) costs each
// connection Conn.AnnounceEncoded sends it to nothing, as Conn.Send does:
// the frame is encoded once for 10 connections and for 100, where
// Conn.Announce encodes it for each.
func TestBudgetAnnounceEncoded(t *testing.T) {
	allocs.Skip(t)
	info := apron.ServerInfo{Agent: "apron-go/10", Capabilities: []string{"rooms", "history"}, Auth: []string{"guest"}, Title: "Example"}
	measure := func(t *testing.T, n int, announce func(*server.Server, []*server.Conn)) float64 {
		chat := benchchat.New(server.Config{})
		sink := benchchat.NewSink()
		ts := chat.Open(n, sink, nil)
		defer chat.CloseAll(ts)
		conns := chat.Server.Conns()
		target := sink.Total()
		return allocs.Of(func() {
			target += int64(n)
			announce(chat.Server, conns)
			sink.Wait(target)
		})
	}
	encoded := func(s *server.Server, conns []*server.Conn) {
		e, err := s.EncodeServerInfo(info)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range conns {
			c.AnnounceEncoded(e)
		}
	}
	each := func(_ *server.Server, conns []*server.Conn) {
		for _, c := range conns {
			c.Announce(info)
		}
	}
	few, many := measure(t, 10, encoded), measure(t, 100, encoded)
	if many > few {
		t.Errorf("AnnounceEncoded allocates for each recipient: %v times for 10 connections, %v for 100; budget: 0 for each recipient", few, many)
	}
	// What the one encoding costs: filling the frame in, and encoding it.
	const budget = 6
	if few > budget {
		t.Errorf("EncodeServerInfo and AnnounceEncoded to 10 connections allocate %v times; budget: %d", few, budget)
	}
	t.Logf("encoded once: %v allocations for 10 connections, %v for 100; Announce to each of 10: %v", few, many, measure(t, 10, each))
}

// Reading a frame's head allocates nothing (apron.Frame.Head).
func TestBudgetFrameHead(t *testing.T) {
	allocs.Skip(t)
	frame := apron.Frame(`{"method":"message","params":{"message_id":"1700000000000","body":{"text":"hi"}}}`)
	if n := allocs.Of(func() { _, _ = frame.Head() }); n != 0 {
		t.Errorf("Frame.Head allocates %v times; budget: 0", n)
	}
}

// A request's params, raw or by name, are read in place: Request.Params,
// Request.Fields, and Fields.Get allocate nothing.
func TestBudgetRequestFields(t *testing.T) {
	allocs.Skip(t)
	r := aprontest.NewRequest("ext:x", map[string]any{"text": "hi", "n": 1})
	if n := allocs.Of(func() {
		_ = r.Params()
		_, _ = r.Fields().Get("n")
	}); n != 0 {
		t.Errorf("Request.Params and Fields allocate %v times; budget: 0", n)
	}
}

// Reply.Reserve costs a request 7 allocations more than Send: the state
// of a request answered later, its place in the connection's queue
// (core.Slot), and the context.AfterFunc that abandons the request if its
// connection ends first. Reserve is for a result too large to encode
// under a lock, whose encoding costs far more.
func TestBudgetReserve(t *testing.T) {
	allocs.Skip(t)
	s := wired(&backend{}, server.Config{})
	defer s.Shutdown(context.Background())
	s.Handle("ext:send", server.Handler{Serve: func(_ context.Context, _ *server.Conn, _ *server.Request, reply server.Reply[any]) error {
		return reply.Send(nil)
	}})
	s.Handle("ext:reserve", server.Handler{Serve: func(_ context.Context, _ *server.Conn, _ *server.Request, reply server.Reply[any]) error {
		if err := reply.Reserve(); err != nil {
			return err
		}
		return reply.Send(nil)
	}})
	l, err := s.Local(server.LocalOptions{User: apron.User{UserID: "bot"}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method string) func() {
		return func() {
			if _, err := l.Call(context.Background(), method, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	send, reserve := allocs.Of(call("ext:send")), allocs.Of(call("ext:reserve"))
	t.Logf("a Local.Call answered with Send: %v allocs; with Reserve and Send: %v", send, reserve)
	const budget = 7
	if reserve-send > budget {
		t.Errorf("Reserve costs %v allocations more than Send (%v against %v); budget: %d", reserve-send, reserve, send, budget)
	}
}
