package server_test

import (
	"context"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// userOf is a connection's identity, or nil before it signs in.
func userOf(c *server.Conn) *apron.User {
	if u := c.Identity(); u.UserID != "" {
		return &u
	}
	return nil
}

// helloBackend is a Backend of Local connections only.
type helloBackend struct{}

func (helloBackend) ServerInfo(context.Context, *server.Conn) apron.ServerInfo {
	return apron.ServerInfo{Auth: []string{"guest"}}
}

func (helloBackend) Auth(context.Context, *server.Conn, apron.AuthParams, server.Reply[apron.AuthResult]) error {
	return apron.Denied("No sign-in")
}

// viewer is a Local connection and the frames sent to it.
type viewer struct {
	l      *server.Local
	frames chan string
}

func openViewer(t *testing.T, s *server.Server, u apron.User) viewer {
	t.Helper()
	frames := make(chan string, 16)
	l, err := s.Local(server.LocalOptions{User: u, OnFrame: func(f apron.Frame) { frames <- string(f) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if f := <-frames; !strings.HasPrefix(f, `{"method":"server"`) {
		t.Fatalf("first frame %s, want the server frame", f)
	}
	return viewer{l, frames}
}

func (v viewer) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case f := <-v.frames:
		if f != want {
			t.Fatalf("%s got %s, want %s", v.l.Conn().UserID(), f, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s got no frame, want %s", v.l.Conn().UserID(), want)
	}
}

// A remote user's patch carries its ext.remote, as each of its user
// objects does, when only its name changed too (ext:remote).
func TestPublishUserKeepsRemote(t *testing.T) {
	s := server.New(helloBackend{}, server.Config{})
	origin := apron.Ext{"remote": []byte(`{"server":"wss://b.example/ws","user_id":"bob"}`)}
	before := apron.User{UserID: "bob@b.example", Name: "Bob", Ext: origin}
	bob := openViewer(t, s, before)
	ada := openViewer(t, s, apron.User{UserID: "ada"})
	renamed := before.Clone()
	renamed.Name = "Robert"
	if !s.PublishUser(server.UserChange{Before: before, After: renamed}, nil) {
		t.Fatal("no change")
	}
	const patch = `{"user_id":"bob@b.example","name":"Robert","ext":{"remote":{"server":"wss://b.example/ws","user_id":"bob"}}}`
	bob.expect(t, `{"method":"user","params":{"you":`+patch+`}}`)
	ada.expect(t, `{"method":"user","params":{"new":`+patch+`}}`)
}

// PublishUser sends the user's own connections the patch of their
// view, and others the patch of the shown one, each only when it changed.
func TestPublishUserViews(t *testing.T) {
	s := server.New(helloBackend{}, server.Config{})
	chosen := apron.User{UserID: "ada", Name: "Ada", Status: "online"}
	ada := openViewer(t, s, chosen)
	ada2 := openViewer(t, s, chosen)
	bob := openViewer(t, s, apron.User{UserID: "bob"})
	eve := openViewer(t, s, apron.User{UserID: "eve"})
	notEve := func(c *server.Conn) bool { return c.UserID() != "eve" }
	// marker is a change everyone is sent, which shows that nothing was
	// sent before it.
	marker := func(name string) {
		t.Helper()
		if !s.PublishUser(server.UserChange{Before: apron.User{UserID: "carol"}, After: apron.User{UserID: "carol", Name: name}}, nil) {
			t.Fatal("marker: no change")
		}
		for _, v := range []viewer{ada, ada2, bob, eve} {
			v.expect(t, `{"method":"user","params":{"new":{"user_id":"carol","name":"`+name+`"}}}`)
		}
	}

	// A chosen dnd: ada's own connections see it, and others too, as it
	// is shown while she is online (§4.5.1).
	dnd := chosen
	dnd.Status = "dnd"
	if !s.PublishUser(server.UserChange{Before: chosen, After: dnd, ShownBefore: chosen, ShownAfter: dnd}, notEve) {
		t.Fatal("dnd: no change")
	}
	ada.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","status":"dnd"}}}`)
	ada2.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","status":"dnd"}}}`)
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada","status":"dnd"}}}`)
	marker("1")

	// A chosen invisible: others see offline, with seen (§4.5.2).
	invisible := chosen
	invisible.Status = "invisible"
	shownOffline := apron.User{UserID: "ada", Name: "Ada", Status: "offline", Seen: 1724803600000}
	if !s.PublishUser(server.UserChange{Before: dnd, After: invisible, ShownBefore: dnd, ShownAfter: shownOffline}, notEve) {
		t.Fatal("invisible: no change")
	}
	ada.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","status":"invisible"}}}`)
	ada2.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","status":"invisible"}}}`)
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada","status":"offline","seen":"1724803600000"}}}`)
	if u := userOf(ada2.l.Conn()); u.Status != "invisible" || u.Seen != 0 {
		t.Fatalf("ada's identity is %+v, want the chosen object", u)
	}
	marker("2")

	// Others' view alone: the shown status follows her connections while
	// the chosen one stays, so her own connections are sent nothing, and
	// their identity is not set.
	ada.l.Conn().SetIdentity(apron.User{UserID: "ada", Name: "Stale"})
	idle, online := chosen, chosen
	idle.Status = "idle"
	if !s.PublishUser(server.UserChange{Before: chosen, After: chosen, ShownBefore: online, ShownAfter: idle}, notEve) {
		t.Fatal("idle: no change")
	}
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada","status":"idle"}}}`)
	if u := userOf(ada.l.Conn()); u.Name != "Stale" {
		t.Fatalf("a change of others' view set ada's identity: %+v", u)
	}
	marker("3")

	// Her own view alone: others are sent nothing, and shares is not
	// called.
	renamed := invisible
	renamed.Name = "Ada L"
	shownRenamed := shownOffline
	if !s.PublishUser(server.UserChange{Before: invisible, After: renamed, ShownBefore: shownOffline, ShownAfter: shownRenamed},
		func(*server.Conn) bool { t.Error("shares called without a change of others' view"); return true }) {
		t.Fatal("own view: no change")
	}
	ada.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","name":"Ada L"}}}`)
	ada2.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","name":"Ada L"}}}`)
	if u := userOf(ada.l.Conn()); u.Name != "Ada L" {
		t.Fatalf("ada's identity is %+v", u)
	}
	marker("4")

	// Neither: nothing at all.
	if s.PublishUser(server.UserChange{Before: renamed, After: renamed, ShownBefore: shownOffline, ShownAfter: shownOffline},
		func(*server.Conn) bool { t.Error("shares called without a change"); return true }) {
		t.Fatal("reported a change where there was none")
	}
	marker("5")

	// A user_id change: others are sent the shown objects, old too, with
	// Before's and After's user_ids whatever the shown objects hold.
	account := apron.User{UserID: "ada_l", Name: "Ada L", Status: "invisible"}
	if !s.PublishUser(server.UserChange{Before: renamed, After: account, ShownBefore: shownOffline, ShownAfter: apron.User{UserID: "ignored", Name: "Ada L", Status: "offline"}}, notEve) {
		t.Fatal("user_id: no change")
	}
	ada.expect(t, `{"method":"user","params":{"you":{"user_id":"ada_l","name":"Ada L","status":"invisible"}}}`)
	ada2.expect(t, `{"method":"user","params":{"you":{"user_id":"ada_l","name":"Ada L","status":"invisible"}}}`)
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada_l","name":"Ada L","status":"offline"},"old":{"user_id":"ada","name":"Ada","status":"offline","seen":"1724803600000"}}}`)
	if u := userOf(ada2.l.Conn()); u.UserID != "ada_l" {
		t.Fatalf("ada's identity is %+v", u)
	}
	marker("6")

	// Without ShownAfter, everyone sees Before and After, as with PublishUser.
	back := account
	back.Status = "online"
	if !s.PublishUser(server.UserChange{Before: account, After: back, ShownBefore: apron.User{UserID: "x", Name: "unused"}}, nil) {
		t.Fatal("one view: no change")
	}
	ada.expect(t, `{"method":"user","params":{"you":{"user_id":"ada_l","status":"online"}}}`)
	ada2.expect(t, `{"method":"user","params":{"you":{"user_id":"ada_l","status":"online"}}}`)
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada_l","status":"online"}}}`)
	eve.expect(t, `{"method":"user","params":{"new":{"user_id":"ada_l","status":"online"}}}`)
	marker("7")

	// Except, a connection whose own result carries the change, is sent
	// nothing, and keeps its identity.
	named := back
	named.Name = "Ada"
	if !s.PublishUser(server.UserChange{Before: back, After: named, Except: ada.l.Conn()}, nil) {
		t.Fatal("except: no change")
	}
	ada2.expect(t, `{"method":"user","params":{"you":{"user_id":"ada_l","name":"Ada"}}}`)
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada_l","name":"Ada"}}}`)
	eve.expect(t, `{"method":"user","params":{"new":{"user_id":"ada_l","name":"Ada"}}}`)
	if u := userOf(ada.l.Conn()); u.Name != "Ada L" {
		t.Fatalf("the excepted connection's identity is %+v", u)
	}
	marker("8")
}

// ApplyMe merges a me request as the protocol does, and leaves the status
// and what old holds alone; Complete is the whole user, with what the
// change cleared.
func TestApplyMeAndComplete(t *testing.T) {
	old := apron.User{UserID: "ada", Name: "Ada", Avatar: "https://a/1", Roles: []string{"admin"}, Status: "online", Ext: apron.Ext{"tz": []byte(`"UTC"`), "irc": []byte(`{"nick":"ada_"}`)}}
	name, empty, status := "Ada L", "", apron.StatusDND
	cur := server.ApplyMe(old, apron.MeParams{Name: apron.To(name), Avatar: apron.To(empty), Status: apron.To(status), Ext: apron.Ext{"tz": []byte(`""`), "lang": []byte(`"en"`)}})
	if cur.Name != "Ada L" || cur.Avatar != "" || cur.Status != "online" || !slices.Equal(cur.Roles, old.Roles) ||
		len(cur.Ext) != 2 || string(cur.Ext["irc"]) != `{"nick":"ada_"}` || string(cur.Ext["lang"]) != `"en"` {
		t.Fatalf("ApplyMe: %+v", cur)
	}
	if old.Name != "Ada" || old.Avatar == "" || len(old.Ext) != 2 || string(old.Ext["tz"]) != `"UTC"` {
		t.Fatalf("ApplyMe changed old: %+v", old)
	}
	cur.Roles[0] = "changed"
	if old.Roles[0] != "admin" {
		t.Fatal("ApplyMe's result shares old's roles")
	}
	if same := server.ApplyMe(old, apron.MeParams{}); !reflect.DeepEqual(same, old) {
		t.Fatalf("an empty me: %+v", same)
	}

	cur.Roles = nil
	complete := cur.Complete(old)
	if !reflect.DeepEqual(complete.User, cur) || !slices.Equal(complete.Cleared, []string{"avatar", "roles"}) {
		t.Fatalf("Complete: %+v", complete)
	}
	raw, err := apron.Marshal(complete)
	if err != nil || string(raw) != `{"user_id":"ada","name":"Ada L","avatar":"","roles":[],"status":"online","ext":{"irc":{"nick":"ada_"},"lang":"en"}}` {
		t.Fatalf("Complete encodes as %s %v", raw, err)
	}
	if other := cur.Complete(apron.User{UserID: "bob", Avatar: "x"}); len(other.Cleared) != 0 {
		t.Fatalf("Complete for another user clears %v", other.Cleared)
	}
}

// A Server that takes messages but answers no me says so as it starts
// serving.
func TestNoMeWarning(t *testing.T) {
	for _, test := range []struct {
		name     string
		profiles bool
		want     string
	}{
		{"without me", false, "answers no me"},
		{"with me", true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var log logged
			config := server.Config{Messages: &backend{}, Logger: log.logger()}
			if test.profiles {
				config.Profiles = profiles{}
			}
			s := server.New(&backend{}, config)
			c := aprontest.Connect(t, s)
			if err := c.Sync(wait(t)); err != nil {
				t.Fatal(err)
			}
			out := log.String()
			if !strings.Contains(out, "level=DEBUG msg=\"apron: serving\"") {
				t.Errorf("no debug line: %s", out)
			}
			if got := strings.Contains(out, "answers no me"); got != (test.want != "") || strings.Contains(out, "takes no messages") {
				t.Errorf("logged %s", out)
			}
		})
	}
}

type profiles struct{}

func (profiles) Me(_ context.Context, c *server.Conn, p apron.MeParams, reply server.Reply[apron.CurrentUser]) error {
	return reply.Send(apron.CurrentUser{User: *userOf(c)})
}

// PublishUserTo sends the connections the backend names, as PublishUser
// sends those its filter picks: the user's own its view, and others the
// shown one, whichever list names them, but Except.
func TestPublishUserTo(t *testing.T) {
	s := server.New(helloBackend{}, server.Config{})
	old := apron.User{UserID: "ada", Name: "Ada"}
	ada := openViewer(t, s, old)
	ada2 := openViewer(t, s, old)
	ada3 := openViewer(t, s, old)
	bob := openViewer(t, s, apron.User{UserID: "bob"})
	eve := openViewer(t, s, apron.User{UserID: "eve"})
	renamed := apron.User{UserID: "ada", Name: "Ada L."}
	conns := func(vs ...viewer) iter.Seq[*server.Conn] {
		return func(yield func(*server.Conn) bool) {
			for _, v := range vs {
				if !yield(v.l.Conn()) {
					return
				}
			}
		}
	}
	// bob among own, and ada among others, are where they belong.
	if !s.PublishUserTo(server.UserChange{Before: old, After: renamed, Except: ada3.l.Conn()}, server.Audience{Own: conns(ada, ada2, ada3, bob), Others: conns(bob, ada)}) {
		t.Fatal("no change")
	}
	for _, v := range []viewer{ada, ada2} {
		v.expect(t, `{"method":"user","params":{"you":{"user_id":"ada","name":"Ada L."}}}`)
		if got := v.l.Identity(); got.Name != "Ada L." {
			t.Errorf("identity %+v", got)
		}
	}
	bob.expect(t, `{"method":"user","params":{"new":{"user_id":"ada","name":"Ada L."}}}`)
	if got := ada3.l.Identity(); got.Name != "Ada" {
		t.Errorf("Except's identity %+v", got)
	}
	if s.PublishUserTo(server.UserChange{Before: renamed, After: renamed}, server.Audience{Own: conns(ada), Others: conns(bob)}) {
		t.Fatal("a change that changes nothing")
	}
	// Nothing more was sent to anyone.
	for _, v := range []viewer{ada, ada2, ada3, bob, eve} {
		select {
		case f := <-v.frames:
			t.Errorf("%s got %s", v.l.Conn().UserID(), f)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Identity is the connection's identity without a copy: what User copies,
// nothing before sign-in, and a new value after SetIdentity, which the one
// read before does not see.
func TestIdentity(t *testing.T) {
	s := server.New(helloBackend{}, server.Config{})
	ada := apron.User{UserID: "ada", Name: "Ada", Roles: []string{"admin"}}
	v := openViewer(t, s, ada)
	c := v.l.Conn()
	before := c.Identity()
	if !reflect.DeepEqual(before, ada) {
		t.Fatalf("Identity %+v", before)
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = c.Identity() }); allocs != 0 {
		t.Errorf("Identity allocates %v times", allocs)
	}
	c.SetIdentity(apron.User{UserID: "ada", Name: "Ada L."})
	if after := c.Identity(); after.Name != "Ada L." || before.Name != "Ada" || before.Roles[0] != "admin" {
		t.Errorf("after SetIdentity: %+v, before %+v", after, before)
	}
	c.SignOut()
	if u := c.Identity(); !reflect.DeepEqual(u, apron.User{}) || c.UserID() != "" {
		t.Errorf("signed out: %+v", u)
	}
}

// actingAs answers me as another user when the request's ext names one, as
// a server does for a user a link acts as (ext:remote), and else renames
// the connection's own.
type actingAs struct{}

func (actingAs) Me(_ context.Context, c *server.Conn, p apron.MeParams, reply server.Reply[apron.CurrentUser]) error {
	if _, ok := p.Ext["remote"]; ok {
		return reply.Send(apron.CurrentUser{User: apron.User{UserID: "bob@b.example", Name: "Bob"}})
	}
	u := c.Identity().Clone()
	p.Name.Apply(&u.Name)
	return reply.Send(apron.CurrentUser{User: u})
}

// A me result is the connection's identity when it is its own user's, and
// not when the request acted as another.
func TestMeResultOfAnotherUser(t *testing.T) {
	s := server.New(helloBackend{}, server.Config{Profiles: actingAs{}})
	ada := openViewer(t, s, apron.User{UserID: "ada", Name: "Ada"})
	ctx := t.Context()
	if _, err := ada.l.Call(ctx, "me", map[string]any{"ext": map[string]any{"remote": map[string]any{"user_id": "bob"}}}); err != nil {
		t.Fatal(err)
	}
	if got := ada.l.Identity(); got.UserID != "ada" || got.Name != "Ada" {
		t.Fatalf("acting as another made the connection %+v", got)
	}
	if _, err := ada.l.Call(ctx, "me", map[string]any{"name": "Ada L."}); err != nil {
		t.Fatal(err)
	}
	if got := ada.l.Identity(); got.Name != "Ada L." {
		t.Fatalf("a rename left the connection %+v", got)
	}
}
