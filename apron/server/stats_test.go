package server_test

import (
	"context"
	"net"
	"testing"
	"testing/synctest"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// Stats counts the connections open, opened, refused at capacity, and
// ended for falling behind, network and Local, and the requests served
// and answered as duplicates (§1.2).
func TestStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := wired(&backend{}, server.Config{MaxConnections: 2, OutgoingQueue: 2})
		c := aprontest.Connect(t, s)
		signIn(t, c)
		for _, id := range []string{"a", "a", "b"} {
			send(t, c, `{"method":"message","id":"`+id+`","params":{"body":{"text":"hi"}}}`)
			next(t, c)
		}

		// A client that reads nothing falls behind.
		serverEnd, slow := net.Pipe()
		defer slow.Close()
		go s.ServeTransport(context.Background(), server.LineTransport(serverEnd, 1<<16), nil, nil)
		synctest.Wait()
		if got := s.Stats(); got.Network != 2 || got.Opened != 2 {
			t.Fatalf("with two open got %+v", got)
		}
		refused := aprontest.Connect(t, s)
		if f := next(t, refused); code(f) != apron.CodeRetryAfter {
			t.Fatalf("got %s, want retry_after", f.Raw)
		}
		expectClosed(t, refused)
		var behind *server.Conn
		for _, conn := range s.Conns() {
			if conn.UserID() == "" {
				behind = conn
			}
		}
		frame, _ := server.EncodeRaw("status", map[string]any{})
		for range 10 {
			behind.Send(frame)
		}
		<-behind.Done()

		block := make(chan struct{})
		defer close(block)
		l, err := s.Local(server.LocalOptions{User: apron.User{UserID: "bot"}, Queue: 2, OnFrame: func(apron.Frame) { <-block }})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Stats().Local; got != 1 {
			t.Fatalf("Local %d, want 1", got)
		}
		for range 10 {
			l.Conn().NotifyRaw("x", map[string]any{})
		}
		<-l.Done()
		synctest.Wait()

		want := server.Stats{Network: 1, Local: 0, Opened: 3, Refused: 1, FellBehind: 2, Requests: 2, Duplicates: 1}
		if got := s.Stats(); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		_ = c.Close()
		synctest.Wait()
		if got := s.Stats().Network; got != 0 {
			t.Fatalf("Network %d once every connection ended", got)
		}
	})
}
