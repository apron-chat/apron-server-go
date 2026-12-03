package server

import (
	"encoding/json/jsontext"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// A Decoder keeps its first error, in the order of the reads, and reads
// zero values after it.
func TestDecoder(t *testing.T) {
	d := req(`{"kind":"web","n":3,"on":true,"ext":{"a":{"b": 1}},"after":"7"}`).Decoder()
	kind := d.String("kind", Required)
	n := d.Count("n", Required)
	on := d.Bool("on", Optional)
	title, off := d.Change("kind"), d.Change("off")
	after, before := d.Bound("after"), d.Bound("before")
	ext := d.Ext("ext", Optional)
	if err := d.Err(); err != nil || kind != "web" || n != 3 || !on || title != apron.To("web") || off.Set || after != apron.At(7) || before.Set || string(ext["a"]) != `{"b":1}` {
		t.Fatalf("got %q %d %v %v %v %v %v %s, %v", kind, n, on, title, off, after, before, ext["a"], d.Err())
	}

	d = req(`{"kind":5,"n":0}`).Decoder()
	if kind := d.String("kind", Required); kind != "" {
		t.Fatalf("kind = %q", kind)
	}
	if n := d.Count("n", Required); n != 0 {
		t.Fatalf("n = %d after an error", n)
	}
	var none *apron.Error
	d.Fail(none)
	d.Fail(apron.InvalidParams("later"))
	if err := d.Err(); !errors.Is(err, apron.ErrInvalidParams) || !strings.Contains(err.Error(), "kind must be a string") {
		t.Fatalf("Err = %v, want the first", err)
	}
	if got := d.Bound("n"); got.Set {
		t.Fatalf("Bound after an error = %v", got)
	}

	d = req(`{}`).Decoder()
	d.Fail(none)
	d.ID("room_id", Optional)
	if d.Err() != nil {
		t.Fatalf("an optional param: %v", d.Err())
	}
	d.ID("room_id", Required)
	if err := d.Err(); err == nil || !strings.Contains(err.Error(), "Missing room_id") {
		t.Fatalf("a required param: %v", err)
	}
}

// Each parser reports the first param that is not well formed, with what it
// is meant to be.
func TestParsers(t *testing.T) {
	for _, tc := range []struct {
		name, params, want string
		parse              func(*Request) error
	}{
		{"command", `{"deleted":false,"body":{"text":"/x"}}`, "A command has no deleted", errOf(parseCommand)},
		{"auth", `{}`, "Missing scheme", errOf(parseAuth)},
		{"auth", `{"scheme":""}`, "Missing scheme", errOf(parseAuth)},
		{"auth", `{"scheme":5}`, "scheme must be a string", errOf(parseAuth)},
		{"auth", `{"scheme":"guest","name":5}`, "name must be a string", errOf(parseAuth)},
		{"auth", `{"scheme":"guest","ext":[]}`, "ext must be an object", errOf(parseAuth)},
		{"auth", `{"scheme":"email","email":5}`, "email must be a string", errOf(parseAuth)},
		{"auth", `{"scheme":"email","state":[]}`, "state must be a string", errOf(parseAuth)},
		{"auth", `{"scheme":"guest","user_id":"a b","credential":{}}`, "", errOf(parseAuth)},
		{"me", `{"avatar":null}`, "avatar must be a string", errOf(parseMe)},
		{"room_list", `{"filter":"some"}`, "filter must be joined", errOf(parseRoomList)},
		{"room_join", `{"user_id":"ada"}`, "Missing room_id", errOf(parseRoomJoin)},
		{"room_leave", `{"room_id":"general","user_id":""}`, "user_id must be an ID", errOf(parseRoomLeave)},
		{"room_set", `{"private":"yes"}`, "private must be a boolean", errOf(parseRoomSet)},
		{"history", `{"limit":-1}`, "limit must be a positive integer", errOf(parseHistory)},
		{"status", `{"room_id":"general","idle":5}`, "room_id scopes a mute", errOf(parseStatus)},
		{"reactions", `{"message_id":"0","emojis":[]}`, "message_id must be a positive", errOf(parseReact)},
		{"reactions", `{"message_id":"1"}`, "Missing emojis", errOf(parseReact)},
		{"activity", `{"typing":null}`, "typing must be a non-negative integer", errOf(parseActivity)},
		{"activity", `{"read_message_id":"0"}`, "read_message_id must be a positive", errOf(parseActivity)},
	} {
		err := tc.parse(req(tc.params))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s %s: %v", tc.name, tc.params, err)
		case tc.want != "" && (!errors.Is(err, apron.ErrInvalidParams) || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s %s: %v, want %q", tc.name, tc.params, err, tc.want)
		}
	}

	p, err := parseAuth(req(`{"scheme":"token","token":"t","ext":{"x": [1, 2]}}`))
	if err != nil || p.Scheme != "token" || p.Token != "t" || string(p.Ext["x"]) != "[1,2]" {
		t.Fatalf("parseAuth: %+v %v", p, err)
	}
	if p, err := parseAuth(req(`{"scheme":"email","email":"ada@example.com","state":"s"}`)); err != nil || p.Email != "ada@example.com" || p.State != "s" {
		t.Fatalf("parseAuth: %+v %v", p, err)
	}
	if p, err := parseReact(req(`{"message_id":"4","emojis":[]}`)); err != nil || p.Emojis == nil {
		t.Fatalf("parseReact: %+v %v", p, err)
	}
}

func errOf[P any](parse func(*Request) (P, error)) func(*Request) error {
	return func(r *Request) error {
		_, err := parse(r)
		return err
	}
}

// recording records a detached request's reply.
type recording struct {
	sent any
	raw  jsontext.Value
	err  error
}

func (r *recording) Record(sent any, raw jsontext.Value, err error, _ [][]byte) {
	r.sent, r.raw, r.err = sent, raw, err
}

// NewReply does what the Server does with the result of the request's
// method, for the method's result type.
func TestNewReply(t *testing.T) {
	send := func(method, params string, f func(*Request)) *recording {
		rec := &recording{}
		r, err := detachedRequest(method, jsontext.Value(params), rec)
		if err != nil {
			t.Fatal(err)
		}
		f(r)
		return rec
	}
	rec := send("me", `{}`, func(r *Request) {
		_ = replyFor[apron.CurrentUser](r, nil).Send(apron.CurrentUser{UserID: "ada", Cleared: []string{"avatar"}})
	})
	if string(rec.raw) != `{"you":{"user_id":"ada","avatar":""}}` {
		t.Fatalf("me: %s", rec.raw)
	}
	if you, ok := rec.sent.(apron.CurrentUser); !ok || you.UserID != "ada" {
		t.Fatalf("me sent %#v", rec.sent)
	}
	rec = send("room_list", `{"filter":"joined"}`, func(r *Request) { _ = replyFor[apron.RoomListResult](r, nil).Send(apron.RoomListResult{}) })
	if string(rec.raw) != `{"joined":[]}` {
		t.Fatalf("room_list: %s", rec.raw)
	}
	rec = send("x", `{}`, func(r *Request) {
		_ = replyFor[apron.CurrentUser](r, nil).Send(apron.CurrentUser{UserID: "ada"})
	})
	if string(rec.raw) != `{"user_id":"ada"}` {
		t.Fatalf("another method: %s", rec.raw)
	}
	rec = send("auth", `{"scheme":"guest"}`, func(r *Request) {
		if err := replyFor[apron.AuthResult](r, nil).Send(apron.AuthResult{You: apron.CurrentUser{UserID: "a b"}}); apron.CodeOf(err) != apron.CodeInternalError {
			t.Errorf("an invalid user_id: %v", err)
		}
	})
	if rec.err == nil {
		t.Fatal("an invalid auth result was not recorded as an error")
	}
	send("x", `{}`, func(r *Request) {
		if err := replyFor[apron.OK](r, nil).Send(apron.OK{}); err != nil {
			t.Fatal(err)
		}
		if err := replyFor[apron.OK](r, nil).Send(apron.OK{}); err != ErrReplied {
			t.Fatalf("a second reply: %v", err)
		}
	})
}

// A request's params are decoded once, and safe to read from goroutines of
// the handler's own.
func TestFieldsShared(t *testing.T) {
	r := req(`{"a":"x","b":true}`)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			d := r.Decoder()
			if v := d.String("a", Required); v != "x" || d.Err() != nil {
				t.Errorf("String: %q %v", v, d.Err())
			}
			if !d.Has("b") {
				t.Error("Has")
			}
		})
	}
	wg.Wait()
}

// Object reads an object, the zero Fields when it is left out, which Has
// tells from one sent empty.
func TestDecoderObject(t *testing.T) {
	f, _ := ParseFields(jsontext.Value(`{"empty":{},"full":{"a":1},"bad":[]}`))
	d := f.Decoder()
	if missing := d.Object("missing", Optional); missing.Len() != 0 || d.Has("missing") {
		t.Error("an object left out is there")
	}
	if empty := d.Object("empty", Optional); empty.Len() != 0 || !d.Has("empty") {
		t.Errorf("empty: %v", empty)
	}
	if full := d.Object("full", Optional); full.Len() != 1 {
		t.Errorf("full: %v", full)
	}
	if d.Object("bad", Optional); d.Err() == nil {
		t.Error("an array is an object")
	}
	if d := f.Decoder(); d.Object("missing", Required).Len() != 0 || d.Err() == nil {
		t.Error("a required object left out is no error")
	}
}
