package client_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// React and Activity reach the server, and the reactions come back.
func TestReactAndActivity(t *testing.T) {
	c := newChat(server.Config{})
	f := make(frames, 64)
	conn := dial(t, c.serve(t), apron.AuthParams{Scheme: "guest"}, f.option())
	ctx := timeout(t)
	posted, err := conn.Post(ctx, text("hi"))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.React(ctx, apron.ReactionsParams{MessageID: posted.MessageID, Emojis: []string{"👍"}}); err != nil {
		t.Fatal(err)
	}
	r := next(t, f, func(r apron.Reactions) bool { return r.MessageID == posted.MessageID })
	if !slices.Equal(r.Reactions[0].Emojis, []string{"👍"}) {
		t.Fatalf("reactions %+v", r)
	}
	if err := conn.Activity(ctx, apron.ActivityParams{RoomID: "general", ReadMessageID: posted.MessageID}); err != nil {
		t.Fatal(err)
	}
	// The notification has no reply: a request after it is answered after
	// the server read it.
	if _, err := conn.History(ctx, apron.HistoryParams{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := []apron.ActivityParams{{RoomID: "general", ReadMessageID: posted.MessageID}}; !slices.Equal(c.activity, want) {
		t.Fatalf("activity %+v, want %+v", c.activity, want)
	}
}

// writes is a write_url's server: it keeps what each PUT wrote, as it
// arrives, and answers with status once the write ends.
type writes struct {
	status int
	mu     sync.Mutex
	got    []string
	chunks chan string
}

func (w *writes) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(rw, "PUT only", http.StatusMethodNotAllowed)
		return
	}
	var all strings.Builder
	buf := make([]byte, 64)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			all.Write(buf[:n])
			w.chunks <- string(buf[:n])
		}
		if err != nil {
			break
		}
	}
	w.mu.Lock()
	w.got = append(w.got, all.String())
	w.mu.Unlock()
	if w.status != http.StatusNoContent {
		http.Error(rw, "Too much text", w.status)
		return
	}
	rw.WriteHeader(w.status)
}

// StreamAppend and StreamTerminal post a message with the embed, and
// write its live text as it comes.
func TestStream(t *testing.T) {
	c := newChat(server.Config{})
	w := &writes{status: http.StatusNoContent, chunks: make(chan string, 64)}
	ws := httptest.NewServer(w)
	t.Cleanup(ws.Close)
	c.writeURL = ws.URL + "/w/1"
	f := make(frames, 64)
	conn := dial(t, c.serve(t), apron.AuthParams{Scheme: "guest"}, f.option())
	ctx := timeout(t)

	lw, err := client.StreamAppend(ctx, conn, apron.MessageParams{Body: apron.Body{Text: "Plan:\n", Format: apron.Markdown}})
	if err != nil {
		t.Fatal(err)
	}
	m := next(t, f, func(m apron.Message) bool { return m.MessageID == lw.MessageID })
	var embed map[string]any
	if len(m.Body.Embeds) != 1 || json.Unmarshal(m.Body.Embeds[0], &embed) != nil || embed["kind"] != "append" || lw.EmbedID != "embed_0" {
		t.Fatalf("message %+v, embed %v", m.Body, lw.EmbedID)
	}
	// Each write arrives before the next is written.
	for _, chunk := range []string{"one ", "two"} {
		if _, err := io.WriteString(lw, chunk); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-w.chunks:
			if got != chunk {
				t.Fatalf("server read %q, want %q", got, chunk)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q did not arrive before Close", chunk)
		}
	}
	if err := lw.Close(); err != nil {
		t.Fatal(err)
	}

	lw, err = client.StreamTerminal(ctx, conn, apron.MessageParams{}, "make test")
	if err != nil {
		t.Fatal(err)
	}
	m = next(t, f, func(m apron.Message) bool { return m.MessageID == lw.MessageID })
	if json.Unmarshal(m.Body.Embeds[0], &embed) != nil || embed["kind"] != "terminal" || embed["title"] != "make test" {
		t.Fatalf("embed %s", m.Body.Embeds[0])
	}
	io.WriteString(lw, "\x1b[32mok\x1b[0m\n")
	if err := lw.Close(); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	if want := []string{"one two", "\x1b[32mok\x1b[0m\n"}; !slices.Equal(w.got, want) {
		t.Fatalf("writes %q, want %q", w.got, want)
	}
	w.mu.Unlock()

	// With the caller's own terminal embed before it, the write is the
	// stream's own, the second.
	own, err := json.Marshal(map[string]string{"kind": "terminal", "title": "theirs"})
	if err != nil {
		t.Fatal(err)
	}
	lw, err = client.StreamTerminal(ctx, conn, apron.MessageParams{Body: apron.Body{Embeds: []jsontext.Value{own}}}, "ours")
	if err != nil {
		t.Fatal(err)
	}
	if lw.EmbedID != "embed_1" {
		t.Fatalf("wrote to %s, want the stream's embed_1", lw.EmbedID)
	}
	io.WriteString(lw, "ok")
	if err := lw.Close(); err != nil {
		t.Fatal(err)
	}

	// A write the server refuses fails with its reason.
	w.status = http.StatusRequestEntityTooLarge
	lw, err = client.StreamAppend(ctx, conn, apron.MessageParams{})
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(lw, "a lot")
	if err := lw.Close(); err == nil || !strings.Contains(err.Error(), "413") || !strings.Contains(err.Error(), "Too much text") {
		t.Fatalf("Close: %v", err)
	}

	// A server without live text reserves no write.
	c.mu.Lock()
	c.writeURL = ""
	c.mu.Unlock()
	if _, err := client.StreamAppend(ctx, conn, apron.MessageParams{}); !errors.Is(err, client.ErrNoEmbed) {
		t.Fatalf("StreamAppend without the capability: %v", err)
	}
}
