package feed_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/feed"
	"github.com/apron-chat/apron-server-go/apron/internal/benchchat"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// A network connection and an in-process one are apron.Conns.
var (
	_ apron.Conn = (*client.Conn)(nil)
	_ apron.Conn = (*server.Local)(nil)
)

// serve returns a backend of rooms with one log, whose server shuts down
// when the test ends.
func serve(t *testing.T) *benchchat.Chat {
	t.Helper()
	chat := benchchat.New(server.Config{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		chat.Server.Shutdown(ctx)
	})
	return chat
}

// dialer connects to chat in process as the user agent, in the room
// general.
func dialer(chat *benchchat.Chat) apron.Dialer {
	return func(_ context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
		return chat.Server.Local(server.LocalOptions{User: apron.User{UserID: "agent", Name: "Agent"}, OnFrame: onFrame})
	}
}

// poster is someone else in the room general, who posts.
type poster struct{ conn *server.Local }

func newPoster(t *testing.T, chat *benchchat.Chat) poster {
	t.Helper()
	conn, err := chat.Server.Local(server.LocalOptions{User: apron.User{UserID: "ada", Name: "Ada"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return poster{conn}
}

// open opens a Feed on chat, closed when the test ends.
func open(t *testing.T, chat *benchchat.Chat, o feed.Options) *feed.Feed {
	t.Helper()
	f, err := feed.Open(t.Context(), dialer(chat), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// message returns the next message record f yields, its gaps aside, or
// fails the test after ten seconds.
func message(t *testing.T, f *feed.Feed) feed.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		ev, err := f.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for a message: %v", err)
		}
		if ev.Message != nil {
			return ev
		}
	}
}

// expect checks that the next message is text, live or not.
func expect(t *testing.T, f *feed.Feed, text string, live bool) feed.Event {
	t.Helper()
	ev := message(t, f)
	if ev.Message.Body.Text != text || ev.Live != live {
		t.Fatalf("message %q (live %t), want %q (live %t)", ev.Message.Body.Text, ev.Live, text, live)
	}
	if ev.LogID != ev.Message.LogID {
		t.Fatalf("event log_id %v, message log_id %v", ev.LogID, ev.Message.LogID)
	}
	return ev
}

// quiet checks that f has nothing more to yield for a moment.
func quiet(t *testing.T, f *feed.Feed) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	for {
		ev, err := f.Next(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if ev.Message != nil {
			t.Fatalf("unexpected message %q", ev.Message.Body.Text)
		}
	}
}

// post posts each of texts, and returns the last one's message_id.
func post(t *testing.T, p poster, texts ...string) apron.LogID {
	t.Helper()
	var last apron.LogID
	for _, text := range texts {
		raw, err := p.conn.Call(t.Context(), "message", apron.MessageParams{Body: apron.Body{Text: text}})
		if err != nil {
			t.Fatal(err)
		}
		var sent apron.MessageResult
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Fatal(err)
		}
		last = sent.MessageID
	}
	return last
}

func TestCatchUpThenLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		post(t, ada, "one", "two")

		f := open(t, chat, feed.Options{From: feed.Beginning, PageSize: 2})
		expect(t, f, "one", false)
		expect(t, f, "two", false)
		post(t, ada, "three")
		expect(t, f, "three", true)
		quiet(t, f)
	})
}

func TestFromNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		post(t, ada, "before")

		f := open(t, chat, feed.Options{})
		post(t, ada, "after")
		expect(t, f, "after", true)
		quiet(t, f)
	})
}

func TestResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		path := filepath.Join(t.TempDir(), "state", "agent.cursor")
		post(t, ada, "one", "two")

		f := open(t, chat, feed.Options{Cursor: feed.File(path), From: feed.Beginning})
		one := expect(t, f, "one", false)
		if err := f.Ack(t.Context(), one.LogID); err != nil {
			t.Fatal(err)
		}
		// Read, but not acknowledged: the next run yields it again.
		expect(t, f, "two", false)
		f.Close()
		if _, err := f.Next(t.Context()); !errors.Is(err, apron.ErrClosed) {
			t.Fatalf("Next after Close: %v", err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("cursor file: %v, %v", info, err)
		}

		post(t, ada, "three")
		f = open(t, chat, feed.Options{Cursor: feed.File(path), From: feed.Beginning})
		expect(t, f, "two", false)
		expect(t, f, "three", false)
		post(t, ada, "four")
		expect(t, f, "four", true)
		quiet(t, f)
	})
}

func TestReconnectCatchesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)

		f := open(t, chat, feed.Options{})
		post(t, ada, "first")
		expect(t, f, "first", true)

		conn, err := f.Conn()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		<-conn.Done()
		post(t, ada, "while away")
		expect(t, f, "while away", false)
		post(t, ada, "back")
		expect(t, f, "back", true)
		quiet(t, f)
	})
}

func TestFallingBehindCatchesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer feed.SetMaxLive(2)()
		chat := serve(t)
		ada := newPoster(t, chat)

		f := open(t, chat, feed.Options{})
		conn, err := f.Conn()
		if err != nil {
			t.Fatal(err)
		}
		post(t, ada, "1", "2", "3", "4", "5")
		// More live records than the Feed holds end its connection.
		select {
		case <-conn.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("the connection did not end")
		}
		for i := 1; i <= 5; i++ {
			expect(t, f, fmt.Sprint(i), false)
		}
		quiet(t, f)
	})
}

func TestGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		cursor := &feed.Memory{}
		post(t, ada, "zero")

		f := open(t, chat, feed.Options{Cursor: cursor, From: feed.Beginning})
		zero := expect(t, f, "zero", false)
		if err := f.Ack(t.Context(), zero.LogID); err != nil {
			t.Fatal(err)
		}
		f.Close()

		post(t, ada, "1", "2", "3")
		four := post(t, ada, "4")
		post(t, ada, "5")
		// History retention discards what came before 4.
		chat.Discard(four)
		f = open(t, chat, feed.Options{Cursor: cursor})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		ev, err := f.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := (feed.Gap{From: zero.LogID + 1, To: four - 1}); ev.Gap == nil || *ev.Gap != want || ev.LogID != want.To || ev.Message != nil {
			t.Fatalf("first event %+v, want the gap %+v", ev, want)
		}
		expect(t, f, "4", false)
		expect(t, f, "5", false)
		quiet(t, f)
	})
}

func TestFatalDialEndsFeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		dial := dialer(chat)
		var dials atomic.Int32
		f, err := feed.Open(t.Context(), func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
			if dials.Add(1) > 1 {
				return nil, fmt.Errorf("revoked: %w", apron.ErrClosed)
			}
			return dial(ctx, onFrame)
		}, feed.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		conn, err := f.Conn()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		<-conn.Done()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if _, err := f.Next(ctx); !errors.Is(err, apron.ErrClosed) {
			t.Fatalf("Next: %v, want the Dialer's error", err)
		}
		// It stays failed.
		if _, err := f.Next(ctx); !errors.Is(err, apron.ErrClosed) || dials.Load() != 2 {
			t.Fatalf("Next again: %v, after %d dials", err, dials.Load())
		}
	})
}

func TestDeniedSignInEndsFeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err := feed.Open(t.Context(), func(context.Context, func(apron.Frame)) (apron.Conn, error) {
			return nil, apron.Denied("This token was revoked")
		}, feed.Options{})
		if apron.CodeOf(err) != apron.CodeDenied {
			t.Fatalf("Open: %v", err)
		}
	})
}

func TestTransientDialRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		dial := dialer(chat)
		var dials atomic.Int32
		f, err := feed.Open(t.Context(), func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
			if dials.Add(1) == 2 {
				return nil, apron.RetryAfter("At capacity", 0)
			}
			return dial(ctx, onFrame)
		}, feed.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		conn, err := f.Conn()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		<-conn.Done()
		post(t, ada, "later")
		expect(t, f, "later", false)
		if n := dials.Load(); n != 3 {
			t.Fatalf("%d dials, want 3", n)
		}
	})
}

func TestAckOnlyMovesForward(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		cursor := &feed.Memory{}
		f := open(t, chat, feed.Options{Cursor: cursor})
		for _, id := range []apron.LogID{5, 3, 7, 7} {
			if err := f.Ack(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := cursor.Load(t.Context()); got != 7 {
			t.Fatalf("saved %v, want 7", got)
		}
	})
}

func TestFileCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "a", "b", "cursor")
		c := feed.File(path)
		if id, err := c.Load(ctx); id != 0 || err != nil {
			t.Fatalf("Load of no file: %v, %v", id, err)
		}
		for _, id := range []apron.LogID{1733750400123, 1733750400124} {
			if err := c.Save(ctx, id); err != nil {
				t.Fatal(err)
			}
			if got, err := c.Load(ctx); got != id || err != nil {
				t.Fatalf("Load: %v, %v, want %v", got, err, id)
			}
		}
		if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
			t.Fatalf("the directory holds %d files, want only the cursor", len(entries))
		}
		if err := os.WriteFile(path, []byte("nope\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Load(ctx); err == nil {
			t.Fatal("Load of a file without a log_id did not fail")
		}
	})
}

// next returns the next event f yields, or fails the test after ten
// seconds.
func next(t *testing.T, f *feed.Feed) feed.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ev, err := f.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return ev
}

// describe is what an event is, for comparing: a message's text, or a
// frame's method.
func describe(t *testing.T, ev feed.Event) string {
	t.Helper()
	switch {
	case ev.Message != nil:
		return ev.Message.Body.Text
	case ev.Frame != nil:
		head, err := ev.Frame.Head()
		if err != nil {
			t.Fatal(err)
		}
		return head.Method
	}
	return fmt.Sprintf("%+v", ev.Record)
}

// typing has ada type in general, which the room's others get as an
// activity frame.
func (p poster) typing(t *testing.T) {
	t.Helper()
	if err := p.conn.Notify(t.Context(), "activity", &apron.ActivityParams{Typing: apron.TypingFor(time.Second)}); err != nil {
		t.Fatal(err)
	}
}

// With Frames, the frames that carry no record come in the order they
// arrived among the live records, after the catch-up.
func TestFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		post(t, ada, "before")
		f := open(t, chat, feed.Options{Frames: true, From: feed.Beginning})
		ada.typing(t)
		post(t, ada, "one")
		ada.typing(t)
		post(t, ada, "two")
		synctest.Wait()
		var got []string
		for len(got) == 0 || got[len(got)-1] != "two" {
			ev := next(t, f)
			if d := describe(t, ev); d == "before" || d == "one" || d == "two" || d == "activity" {
				got = append(got, d)
			}
			if ev.Frame != nil && (ev.LogID != 0 || !ev.Live) {
				t.Fatalf("frame event %+v", ev)
			}
		}
		if want := []string{"before", "activity", "one", "activity", "two"}; !slices.Equal(got, want) {
			t.Fatalf("events %q, want %q", got, want)
		}
	})
}

// The live events of a connection that ended come before the next
// connection's, frames and all.
func TestFramesCarriedAcrossReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		f := open(t, chat, feed.Options{Frames: true})
		quiet(t, f)
		post(t, ada, "a")
		ada.typing(t)
		synctest.Wait()
		conn, err := f.Conn()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		<-conn.Done()
		post(t, ada, "while away")
		var got []string
		for len(got) == 0 || got[len(got)-1] != "while away" {
			if d := describe(t, next(t, f)); d == "a" || d == "activity" || d == "while away" {
				got = append(got, d)
			}
		}
		if want := []string{"a", "activity", "while away"}; !slices.Equal(got, want) {
			t.Fatalf("events %q, want %q", got, want)
		}
	})
}

// flaky refuses the first history request that has an after with
// retry_after.
type flaky struct {
	apron.Conn
	refused *atomic.Bool
}

func (c flaky) Call(ctx context.Context, method string, params any) (jsontext.Value, error) {
	if p, ok := params.(apron.HistoryParams); ok && method == "history" && p.After.Set && c.refused.CompareAndSwap(false, true) {
		return nil, apron.RetryAfter("Slow down", 2*time.Second)
	}
	return c.Conn.Call(ctx, method, params)
}

// A page of history that fails is read again, after OnError gets its
// error, and the wait it asks for.
func TestCatchUpRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := serve(t)
		ada := newPoster(t, chat)
		post(t, ada, "one")
		var refused atomic.Bool
		var errs []error
		dial := dialer(chat)
		f, err := feed.Open(t.Context(), func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
			conn, err := dial(ctx, onFrame)
			return flaky{conn, &refused}, err
		}, feed.Options{From: feed.Beginning, OnError: func(err error) { errs = append(errs, err) }})
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		start := time.Now()
		expect(t, f, "one", false)
		if len(errs) != 1 || apron.CodeOf(errs[0]) != apron.CodeRetryAfter {
			t.Fatalf("OnError got %v", errs)
		}
		if waited := time.Since(start); waited != 2*time.Second {
			t.Fatalf("waited %v, want the 2s retry_after asked for", waited)
		}
	})
}
