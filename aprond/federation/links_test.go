package federation

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/store"
)

// An invite of /remote invite is bound to the address of its first
// sign-in: the link's token signs in for that address, or none, and is
// refused for any other.
func TestInviteBinds(t *testing.T) {
	w := setUp(t, false)
	invite, err := apron.ParseLink(w.invite)
	if err != nil || invite.Room != w.ownerRoom || invite.Token == "" {
		t.Fatalf("invite %q: %+v, %v", w.invite, invite, err)
	}
	signIn := func(stated string) (*client.Conn, error) {
		auth := apron.AuthParams{Scheme: "token", Token: invite.Token}
		if stated != "" {
			auth.Ext = apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: stated})
		}
		return client.Dial(testContext(t), w.a.WebSocketURL(), auth)
	}
	if conn, err := signIn(addressC); err == nil {
		conn.Close()
		t.Fatal("the invite signed in for another address")
	}
	for _, stated := range []string{addressB, ""} {
		conn, err := signIn(stated)
		if err != nil {
			t.Fatalf("stating %q: %v", stated, err)
		}
		if remote, _ := conn.Identity().Ext.Remote(); remote.Server != addressB {
			t.Errorf("stating %q signed in as %+v, want b.example's link", stated, conn.Identity())
		}
		conn.Close()
	}
	// A new invite binds its own link: C's.
	notices, err := w.carol.Command(w.ownerRoom, "/remote invite")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := apron.ParseLink(regexp.MustCompile("`(apron:\\?[^`]+)`").FindStringSubmatch(notices[0])[1])
	conn, err := client.Dial(testContext(t), w.a.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: second.Token, Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: addressC})})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if remote, _ := conn.Identity().Ext.Remote(); remote.Server != addressC {
		t.Errorf("the second invite signed in as %+v, want c.example's link", conn.Identity())
	}
}

// acceptInvite has admin run /remote accept, and returns the invite.
func acceptInvite(t *testing.T, admin interface {
	Command(string, string) ([]string, error)
}) string {
	t.Helper()
	notices, err := admin.Command("general", "/remote accept")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/remote accept: %q, %v", notices, err)
	}
	invite := regexp.MustCompile("`(apron:\\?[^`]+)`").FindStringSubmatch(notices[0])
	if invite == nil || strings.Contains(invite[1], "room=") || !strings.HasPrefix(invite[1], "apron:?server=wss://b.example/ws&token=") {
		t.Fatalf("no invite in %q", notices[0])
	}
	return invite[1]
}

// The owner connects to the mirror: the mirror's /remote accept makes an
// invite, which the owner's admin uses with /remote connect in the room to
// share; the owner connects, the mirror turns the connection around, and
// makes a mirror room for each room the link joins, with the admin who
// made the invite in it. Writes go both ways, the owner connects again
// after a restart, and the invite's token is refused for another server.
func TestOwnerConnects(t *testing.T) {
	storeA := store.NewMemory()
	a, fa := serve(t, addressA, storeA)
	carol := a.Member("carol", aprond.RoleAdmin)
	ops, err := carol.CreateRoom("Ops", false)
	if err != nil {
		t.Fatal(err)
	}
	b, fb := serve(t, addressB, nil, addressA+"="+a.WebSocketURL())
	fa.dial[addressB] = b.WebSocketURL()
	dave := b.Member("dave", aprond.RoleAdmin)
	invite := acceptInvite(t, dave)

	notices, err := carol.Command(ops, "/remote connect "+invite)
	if err != nil || len(notices) != 1 || !strings.Contains(notices[0], "shared with b.example") {
		t.Fatalf("/remote connect on the owner: %q, %v", notices, err)
	}
	mirrorOf := func(ownerRoom string) string {
		t.Helper()
		var mirrorRoom string
		eventually(t, "B mirrors "+ownerRoom, func() bool {
			fb.mu.Lock()
			defer fb.mu.Unlock()
			for id, s := range fb.rooms {
				if s.OwnerRoom == ownerRoom && !s.Stopped {
					mirrorRoom = id
					return true
				}
			}
			return false
		})
		return mirrorRoom
	}
	mirrorRoom := mirrorOf(ops)
	eventually(t, "the mirror is connected", func() bool { state, _ := fb.Mirroring(addressA); return state == MirrorConnected })
	eventually(t, "B keeps the connection A opened", func() bool {
		notices, err := dave.Command("general", "/remote list")
		return err == nil && len(notices) == 1 && strings.Contains(notices[0], "mirroring, connected, by a.example")
	})
	room, ok := fb.host.Room(mirrorRoom)
	if !ok || room.Title != "Ops" {
		t.Fatalf("mirror room %+v", room)
	}
	if err := dave.Call("history", apron.HistoryParams{RoomID: mirrorRoom}, nil); err != nil {
		t.Fatalf("the admin who made the invite reads the mirror room: %v", err)
	}

	id, _ := carol.Post(ops, "hello from A")
	find(t, dave, mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
	if _, err := dave.Post(mirrorRoom, "hello from B"); err != nil {
		t.Fatal(err)
	}
	m := find(t, carol, ops, withText("hello from B"))
	if m.From.UserID != "dave@b.example" {
		t.Errorf("B's message on A from %+v, want dave@b.example", m.From)
	}

	// The same invite shares another room, which B mirrors at once.
	dev, _ := carol.CreateRoom("Dev", false)
	if _, err := carol.Command(dev, "/remote connect "+invite); err != nil {
		t.Fatal(err)
	}
	devMirror := mirrorOf(dev)
	id, _ = carol.Post(dev, "in dev")
	find(t, dave, devMirror, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })

	// The invite's token is the link of A's address alone.
	parsed, _ := apron.ParseLink(invite)
	conn, err := client.Dial(testContext(t), b.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: parsed.Token, Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: addressC})})
	if err == nil {
		conn.Close()
		t.Fatal("the mirror took the owner's token from another server")
	}

	// A restarted connects to B again.
	if err := a.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	a2, _ := serve(t, addressA, storeA, addressB+"="+b.WebSocketURL())
	carol = a2.Member("carol2", aprond.RoleAdmin)
	if err := carol.Call("room_join", map[string]string{"room_id": ops}, nil); err != nil {
		t.Fatal(err)
	}
	id, _ = carol.Post(ops, "after a restart")
	find(t, dave, mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
	lines, _ := carol.Command("general", "/remote list")
	if len(lines) != 1 || !strings.Contains(lines[0], "Shared with b.example") || !slices.ContainsFunc(strings.Split(lines[0], "\n"), func(l string) bool { return strings.Contains(l, "connected") }) {
		t.Errorf("/remote list on A: %q", lines)
	}
}
