package server_test

import (
	"context"
	"encoding/json/jsontext"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// A backend that keeps results past the Server's memory, as across a
// restart, reads each with Result, and answers a resend with Replay: the
// resend gets the same result, and the handler runs no more; another
// request of the same id is told apart by its Fingerprint.
func TestReplay(t *testing.T) {
	var (
		mu    sync.Mutex
		kept  = map[string]jsontext.Value{}
		print = map[string][32]byte{}
		calls int
	)
	newServer := func() *server.Server {
		s := wired(&backend{}, server.Config{})
		s.Handle("ext:write", server.Handler{Serve: func(_ context.Context, _ *server.Conn, r *server.Request, reply server.Reply[any]) error {
			mu.Lock()
			defer mu.Unlock()
			if result, ok := kept[r.ID]; ok {
				if print[r.ID] != r.Fingerprint() {
					return apron.InvalidParams("another operation")
				}
				return r.Replay(result)
			}
			if _, ok := r.Result(); ok {
				t.Error("a result before the reply")
			}
			calls++
			if err := reply.Send(map[string]any{"call": calls}); err != nil {
				return err
			}
			result, ok := r.Result()
			if !ok {
				t.Fatal("no result after the reply")
			}
			kept[r.ID], print[r.ID] = result, r.Fingerprint()
			return nil
		}})
		return s
	}
	call := func(s *server.Server, id, params string) (string, *apron.Error) {
		t.Helper()
		c := aprontest.Connect(t, s)
		signIn(t, c)
		send(t, c, `{"method":"ext:write","id":"`+id+`","params":`+params+`}`)
		f := next(t, c)
		if f.Error != nil {
			return "", f.Error
		}
		return string(f.Result), nil
	}
	first, err := call(newServer(), "w1", `{"a":1,"b":2}`)
	if err != nil || first != `{"call":1}` {
		t.Fatalf("the first write: %s, %v", first, err)
	}
	// Another Server, which has none of the first's memory (§1.2).
	again := newServer()
	if got, err := call(again, "w1", `{"b":2, "a":1}`); err != nil || got != first {
		t.Fatalf("the resend: %s, %v, want %s", got, err, first)
	}
	if _, err := call(again, "w1", `{"a":2}`); err == nil || err.Code != apron.CodeInvalidParams {
		t.Fatalf("another write with the id: %v", err)
	}
	if calls != 1 {
		t.Fatalf("the handler wrote %d times", calls)
	}
}
