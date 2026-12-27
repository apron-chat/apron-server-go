package server_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/server"
)

const owner = "wss://owner.example/ws"

// An invite's token binds its link to the address of its first sign-in,
// which the link's identity comes from; with this backend's policy, one
// invite makes one link, so another address is refused, and the link
// signs in again with its address, or none.
func TestLinkBinding(t *testing.T) {
	b := &linkRoom{members: map[*server.Conn]string{}}
	var mu sync.Mutex
	bound := map[string]string{"invite": ""}
	b.s = wired(b, server.Config{
		OnlyRoom:  "general",
		OnConnect: b.connected,
		Address:   owner,
		Links: func(_ context.Context, token, stated string) (string, bool) {
			mu.Lock()
			defer mu.Unlock()
			address, ok := bound[token]
			switch {
			case !ok:
				return "", false
			case address == "" && stated != "":
				bound[token] = stated
				return stated, true
			}
			return address, address != ""
		},
	})
	auth := func(stated string) (apron.AuthResult, error) {
		c := aprontest.Connect(t, b.s)
		params := map[string]any{"scheme": "token", "token": "invite"}
		if stated != "" {
			params["ext"] = map[string]any{"remote": map[string]string{"server": stated}}
		}
		return c.Auth(wait(t), params)
	}

	// Before its first sign-in, an invite that states no address makes
	// no link.
	if _, err := auth(""); err == nil {
		t.Error("an unbound invite signed in without an address")
	}
	result, err := auth("WSS://B.example/ws")
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := result.You.Ext.Remote(); result.You.UserID != "b.example" || r.Server != "wss://b.example/ws" {
		t.Errorf("you %+v, want b.example of wss://b.example/ws", result.You)
	}
	mu.Lock()
	if got := bound["invite"]; got != "wss://b.example/ws" {
		t.Errorf("the invite is bound to %q, want the normalized address", got)
	}
	mu.Unlock()

	for _, stated := range []string{"wss://c.example/ws", owner, "no address"} {
		if result, err := auth(stated); err == nil {
			t.Errorf("stating %q signed in as %+v", stated, result.You)
		}
	}
	for _, stated := range []string{"wss://b.example/ws", ""} {
		if result, err := auth(stated); err != nil || result.You.UserID != "b.example" {
			t.Errorf("stating %q: %+v, %v; want b.example's link", stated, result.You, err)
		}
	}
	if got, want := b.memberIDs(), []string{"b.example"}; !slices.Equal(got, want) {
		t.Errorf("members %v, want %v", got, want)
	}
}

// fakeMirror is a mirror that accepts the owner's connections: it sends
// its server frame, takes the owner's auth with its token, answers with
// the owner as it knows it, and hands the connection to the test.
type fakeMirror struct {
	t     *testing.T
	token string
	auths chan apron.AuthParams
	conns chan *websocket.Conn
}

func newFakeMirror(t *testing.T, token string) (*fakeMirror, string) {
	m := &fakeMirror{t: t, token: token, auths: make(chan apron.AuthParams, 8), conns: make(chan *websocket.Conn, 8)}
	ts := httptest.NewServer(m)
	t.Cleanup(ts.Close)
	return m, "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
}

func (m *fakeMirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx := r.Context()
	write := func(v any) {
		frame, _ := json.Marshal(v)
		_ = ws.Write(ctx, websocket.MessageText, frame)
	}
	write(map[string]any{"method": "server", "params": map[string]any{"apron": apron.Version, "capabilities": []string{"ext:remote"}, "auth": []string{"token"}}})
	_, payload, err := ws.Read(ctx)
	if err != nil {
		return
	}
	var auth struct {
		Method string           `json:"method"`
		ID     string           `json:"id"`
		Params apron.AuthParams `json:"params"`
	}
	if err := json.Unmarshal(payload, &auth); err != nil || auth.Method != "auth" {
		ws.CloseNow()
		return
	}
	m.auths <- auth.Params
	if auth.Params.Token != m.token {
		write(map[string]any{"id": auth.ID, "error": apron.Denied("No such token")})
		ws.Close(websocket.StatusNormalClosure, "")
		return
	}
	remote, _ := auth.Params.Ext.Remote()
	host := apron.IDHost(remote.Server)
	write(map[string]any{"id": auth.ID, "result": map[string]any{"you": map[string]any{
		"user_id": host, "name": host, "ext": map[string]any{"remote": map[string]string{"server": remote.Server}},
	}}})
	m.conns <- ws
	<-ctx.Done()
}

// ownerFrame is a frame the owner sends the fake mirror.
type ownerFrame struct {
	ID     string         `json:"id"`
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
	Result jsontext.Value `json:"result"`
	Error  *apron.Error   `json:"error"`
}

// readUntil takes the frames the owner sends on ws until one that keep
// accepts.
func readUntil(t *testing.T, ws *websocket.Conn, keep func(ownerFrame) bool) ownerFrame {
	t.Helper()
	for {
		_, payload, err := ws.Read(wait(t))
		if err != nil {
			t.Fatalf("reading the owner's frames: %v", err)
		}
		var f ownerFrame
		if err := json.Unmarshal(payload, &f); err != nil {
			t.Fatal(err)
		}
		if keep(f) {
			return f
		}
	}
}

func writeFrame(t *testing.T, ws *websocket.Conn, v any) {
	t.Helper()
	frame, _ := json.Marshal(v)
	if err := ws.Write(wait(t), websocket.MessageText, frame); err != nil {
		t.Fatal(err)
	}
}

// The owner connects to the mirror with the mirror's invite: it signs in
// with the token and its own address, and once the mirror answers, the
// roles swap, and the owner serves the connection as the mirror's link,
// with its server frame first; it dials again when the connection ends.
func TestDialLink(t *testing.T) {
	server.SetLinkRetry(t, 10*time.Millisecond)
	fake, address := newFakeMirror(t, "lnk_1")
	b := &linkRoom{members: map[*server.Conn]string{}}
	b.s = wired(b, server.Config{OnlyRoom: "general", OnConnect: b.connected, Address: owner})
	s := b.s
	ada, err := s.Local(server.LocalOptions{User: apron.User{UserID: "ada", Name: "Ada"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ada.Close()

	states := make(chan server.LinkState, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.DialLink(ctx, apron.Link{Server: address, Token: "lnk_1"}.Apron(), func(st server.LinkState) { states <- st })
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("DialLink returned %v, want context.Canceled", err)
		}
	}()

	auth := <-fake.auths
	if r, _ := auth.Ext.Remote(); auth.Scheme != "token" || auth.Token != "lnk_1" || r.Server != owner {
		t.Errorf("the owner's auth: %+v, want the token and ext.remote.server %s", auth, owner)
	}
	ws := <-fake.conns
	if st := <-states; !st.Connected || st.Mirror != address {
		t.Errorf("state %+v, want connected to %s", st, address)
	}
	// The owner's server frame comes first, after the swap.
	if f := readUntil(t, ws, func(ownerFrame) bool { return true }); f.Method != "server" {
		t.Fatalf("first frame %+v, want the owner's server frame", f)
	}
	host := apron.IDHost(address)
	waitFor(t, func() bool { return slices.Contains(b.memberIDs(), host) })

	// The mirror reads the room's records, and acts as its users, as on
	// a connection that it opened.
	if _, err := ada.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "hi"}}); err != nil {
		t.Fatal(err)
	}
	if f := readUntil(t, ws, func(f ownerFrame) bool { return f.Method == "message" }); !strings.Contains(string(f.Params), `"user_id":"ada"`) {
		t.Errorf("message %s, want ada's", f.Params)
	}
	writeFrame(t, ws, map[string]any{"method": "message", "id": "bob:1", "params": map[string]any{
		"room_id": "general", "body": map[string]string{"text": "hello"},
		"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}},
	}})
	// The message and its reply, in either order: the link is sent its
	// member's frames on a goroutine of their own.
	var m apron.Message
	for gotMessage, gotReply := false, false; !gotMessage || !gotReply; {
		f := readUntil(t, ws, func(f ownerFrame) bool { return f.Method == "message" || f.ID == "bob:1" })
		if f.ID == "bob:1" {
			gotReply = true
			if f.Error != nil {
				t.Errorf("message reply %+v, want a result", f)
			}
			continue
		}
		gotMessage = true
		if err := json.Unmarshal(f.Params, &m); err != nil {
			t.Fatal(err)
		}
	}
	if r, _ := m.From.Ext.Remote(); m.From.UserID != "bob@"+host || r.Server != address || r.UserID != "bob" {
		t.Errorf("message from %+v, want bob@%s", m.From, host)
	}

	// A connection that ends is dialed again, as the same link.
	ws.Close(websocket.StatusNormalClosure, "")
	if st := <-states; st.Connected || st.Err == nil || st.Retry <= 0 {
		t.Errorf("state %+v, want an error and a wait", st)
	}
	<-fake.auths
	ws = <-fake.conns
	if st := <-states; !st.Connected {
		t.Errorf("state %+v, want connected", st)
	}
	readUntil(t, ws, func(f ownerFrame) bool { return f.Method == "server" })
	if _, err := ada.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "again"}}); err != nil {
		t.Fatal(err)
	}
	readUntil(t, ws, func(f ownerFrame) bool { return f.Method == "message" })
	if got, want := b.memberIDs(), []string{host, "ada", "bob@" + host}; !slices.Equal(got, want) {
		t.Errorf("members %v, want %v", got, want)
	}
}

// A mirror that refuses the token is dialed again, after a wait; an
// invite DialLink cannot use fails at once.
func TestDialLinkRefused(t *testing.T) {
	server.SetLinkRetry(t, 10*time.Millisecond)
	fake, address := newFakeMirror(t, "lnk_1")
	b := &linkRoom{members: map[*server.Conn]string{}}
	b.s = wired(b, server.Config{OnlyRoom: "general", OnConnect: b.connected, Address: owner})

	for _, invite := range []string{
		"wss://b.example/ws",
		apron.Link{Server: address}.Apron(),
		apron.Link{Server: address, Room: "ops", Token: "x"}.Apron(),
		apron.Link{Server: owner, Token: "x"}.Apron(),
		apron.Link{Server: "https://b.example", Token: "x"}.Apron(),
	} {
		if err := b.s.DialLink(t.Context(), invite, nil); err == nil || errors.Is(err, context.Canceled) {
			t.Errorf("DialLink(%q) = %v, want an error", invite, err)
		}
	}
	none := wired(&linkRoom{}, server.Config{})
	if err := none.DialLink(t.Context(), apron.Link{Server: address, Token: "x"}.Apron(), nil); err == nil {
		t.Error("DialLink without Config.Address: no error")
	}

	states := make(chan server.LinkState, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.s.DialLink(ctx, apron.Link{Server: address, Token: "wrong"}.URL(apron.LinkPage), func(st server.LinkState) { states <- st })
	for range 2 {
		<-fake.auths
		st := <-states
		if e, ok := errors.AsType[*apron.Error](st.Err); st.Connected || !ok || e.Code != apron.CodeDenied {
			t.Errorf("state %+v, want the mirror's denied", st)
		}
	}
	if got := b.memberIDs(); len(got) != 0 {
		t.Errorf("members %v, want none", got)
	}
}

// swapMirror is a mirror on a Server of its own, whose Auth turns an
// owner's connection around (Conn.Swap), and runs a client on it.
type swapMirror struct {
	backend
	conns  chan *client.Conn
	frames chan apron.Frame
}

func (*swapMirror) ServerInfo(context.Context, *server.Conn) apron.ServerInfo {
	return apron.ServerInfo{Auth: []string{"token"}, Agent: "mirror/1"}
}

func (m *swapMirror) Auth(ctx context.Context, c *server.Conn, p apron.AuthParams, reply server.Reply[apron.AuthResult]) error {
	remote, _ := p.Ext.Remote()
	if p.Token != "lnk_1" || remote.Server == "" {
		return apron.Denied("No such token")
	}
	t := c.Swap()
	host := apron.IDHost(remote.Server)
	if err := reply.Send(apron.AuthResult{You: apron.CurrentUser{User: apron.User{UserID: host, Name: host, Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: remote.Server})}}}); err != nil {
		return err
	}
	go func() {
		conn, err := client.Open(context.Background(), t, client.OnFrame(func(f apron.Frame) { m.frames <- f }))
		if err != nil {
			close(m.conns)
			return
		}
		m.conns <- conn
	}()
	return nil
}

// An owner on one Server dials a mirror on another, which turns the
// connection around: the mirror is then the owner's client, signed in as
// its link, whatever its own Server sends.
func TestDialLinkSwap(t *testing.T) {
	m := &swapMirror{conns: make(chan *client.Conn, 1), frames: make(chan apron.Frame, 64)}
	ms := wired(m, server.Config{})
	ts := httptest.NewServer(ms)
	defer ts.Close()
	address := "ws" + strings.TrimPrefix(ts.URL, "http")

	b := &linkRoom{members: map[*server.Conn]string{}}
	b.s = wired(b, server.Config{OnlyRoom: "general", OnConnect: b.connected, Address: owner})
	ada, err := b.s.Local(server.LocalOptions{User: apron.User{UserID: "ada", Name: "Ada"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ada.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.s.DialLink(ctx, apron.Link{Server: address, Token: "lnk_1"}.Apron(), nil)

	conn, ok := <-m.conns
	if !ok {
		t.Fatal("the mirror's client did not open")
	}
	defer conn.Close()
	if info := conn.ServerInfo(); info.Agent != "server-test/1" || !info.Has("ext:remote") {
		t.Errorf("the mirror's client read %+v, want the owner's server frame", info)
	}
	// What the mirror's own Server sends the connection is dropped.
	for _, c := range ms.Conns() {
		c.Notify(apron.Notice("", "not for the owner"))
	}
	if _, err := conn.Call(wait(t), "message", map[string]any{
		"room_id": "general", "body": map[string]string{"text": "hello"},
		"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ada.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "hi"}}); err != nil {
		t.Fatal(err)
	}
	var from []string
	for len(from) < 2 {
		select {
		case f := <-m.frames:
			var msg apron.Message
			if h, _ := f.Head(); h.Method == "message" && json.Unmarshal(h.Params, &msg) == nil {
				from = append(from, msg.From.UserID)
			}
		case <-wait(t).Done():
			t.Fatalf("messages from %v, want two", from)
		}
	}
	host := apron.IDHost(address)
	if want := []string{"bob@" + host, "ada"}; !slices.Equal(from, want) {
		t.Errorf("messages from %v, want %v", from, want)
	}
}
