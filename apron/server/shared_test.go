package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/testhook"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/sharecheck"
)

// catchShared has package sharecheck report each change it catches to the
// test, rather than panic, until it ends; it returns what was caught.
func catchShared(t *testing.T) func() []string {
	t.Helper()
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
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), caught...)
	}
}

// wantCaught fails unless exactly one change was caught, of what.
func wantCaught(t *testing.T, caught []string, what string) {
	t.Helper()
	if len(caught) != 1 || !strings.Contains(caught[0], what) || !strings.Contains(caught[0], "copy it first") {
		t.Fatalf("caught %q, want one change of %s", caught, what)
	}
}

// TestSharedValuesChecked changes each value the Server shares with a
// backend, as a backend must not, and sees the change caught where the
// value was handed over.
func TestSharedValuesChecked(t *testing.T) {
	open := func(t *testing.T, onFrame func(apron.Frame)) (*server.Server, *server.Local) {
		t.Helper()
		s := wired(&backend{}, server.Config{})
		t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
		l, err := s.Local(server.LocalOptions{User: apron.User{UserID: "bot", Roles: []string{"admin"}, Ext: apron.Ext{"x": []byte(`{"a":1}`)}}, OnFrame: onFrame})
		if err != nil {
			t.Fatal(err)
		}
		return s, l
	}
	handle := func(s *server.Server, serve func(r *server.Request, reply server.Reply[any]) error) {
		s.Handle("ext:change", server.Handler{Serve: func(ctx context.Context, c *server.Conn, r *server.Request, reply server.Reply[any]) error {
			return serve(r, reply)
		}})
	}
	params := map[string]any{"text": "hello"}

	t.Run("params", func(t *testing.T) {
		caught := catchShared(t)
		s, l := open(t, nil)
		handle(s, func(r *server.Request, reply server.Reply[any]) error {
			text, _ := r.Fields().Get("text")
			text[1] = 'j'
			return nil
		})
		if _, err := l.Call(context.Background(), "ext:change", params); err != nil {
			t.Fatal(err)
		}
		wantCaught(t, caught(), "a request's params")
	})

	t.Run("params answered later", func(t *testing.T) {
		caught := catchShared(t)
		s, l := open(t, nil)
		answer := make(chan func())
		handle(s, func(r *server.Request, reply server.Reply[any]) error {
			if err := reply.Later(); err != nil {
				return err
			}
			go func() {
				answer <- func() {
					r.Params()[1] = ' '
					_ = reply.Send(nil)
				}
			}()
			return nil
		})
		s.Handle("ext:noop", server.Handler{Serve: func(_ context.Context, _ *server.Conn, _ *server.Request, reply server.Reply[any]) error {
			return reply.Send(nil)
		}})
		done := make(chan error)
		go func() {
			_, err := l.Call(context.Background(), "ext:change", params)
			done <- err
		}()
		change := <-answer
		// The connection takes its requests in order, each once the one
		// before is done with, its params checked as its handler returned:
		// once the next request's reply is in, the params are changed after
		// that check, so that only the one where the reply is sent sees it.
		if _, err := l.Call(context.Background(), "ext:noop", nil); err != nil {
			t.Fatal(err)
		}
		change()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		wantCaught(t, caught(), "a request's params")
	})

	t.Run("identity", func(t *testing.T) {
		caught := catchShared(t)
		s, l := open(t, nil)
		handle(s, func(r *server.Request, reply server.Reply[any]) error {
			u := r.Conn().Identity()
			u.Roles[0] = "owner"
			return nil
		})
		if _, err := l.Call(context.Background(), "ext:change", params); err != nil {
			t.Fatal(err)
		}
		wantCaught(t, caught(), "a connection's identity")
	})

	t.Run("identity as the connection ends", func(t *testing.T) {
		caught := catchShared(t)
		_, l := open(t, nil)
		u := l.Identity()
		u.Ext["x"][1] = ' '
		l.Close()
		waitFor(t, func() bool { return len(caught()) > 0 })
		wantCaught(t, caught(), "a connection's identity")
	})

	t.Run("identity cloned", func(t *testing.T) {
		caught := catchShared(t)
		s, l := open(t, nil)
		handle(s, func(r *server.Request, reply server.Reply[any]) error {
			u := r.Conn().Identity()
			u = u.Clone()
			u.Roles[0] = "owner"
			u.Ext["x"][1] = ' '
			return nil
		})
		if _, err := l.Call(context.Background(), "ext:change", params); err != nil {
			t.Fatal(err)
		}
		l.Close()
		<-l.Done()
		if c := caught(); len(c) != 0 {
			t.Fatalf("caught %q in a clone", c)
		}
	})

	t.Run("frame", func(t *testing.T) {
		caught := catchShared(t)
		_, l := open(t, func(f apron.Frame) {
			if head, err := f.Head(); err == nil && head.Method == "ext:hello" {
				head.Params[1] = ' '
			}
		})
		if !l.Conn().NotifyRaw("ext:hello", map[string]any{"a": 1}) {
			t.Fatal("not sent")
		}
		waitFor(t, func() bool { return len(caught()) > 0 })
		wantCaught(t, caught(), "a frame given to OnFrame")
	})

	t.Run("frame kept", func(t *testing.T) {
		caught := catchShared(t)
		kept := make(chan apron.Frame, 1)
		_, l := open(t, func(f apron.Frame) {
			if head, err := f.Head(); err == nil && head.Method == "ext:hello" {
				kept <- f
			}
		})
		if !l.Conn().NotifyRaw("ext:hello", map[string]any{"a": 1}) {
			t.Fatal("not sent")
		}
		(<-kept)[1] = ' '
		if c := caught(); len(c) != 0 {
			t.Fatalf("caught %q before the connection ended", c)
		}
		l.Close()
		waitFor(t, func() bool { return len(caught()) > 0 })
		wantCaught(t, caught(), "a frame given to OnFrame")
	})
}

// waitFor waits up to a few seconds for ok.
func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}
