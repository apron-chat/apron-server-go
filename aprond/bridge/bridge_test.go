package bridge_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

// linking is an extension that links to a remote server, and keeps its
// claims.
type linking struct {
	link   *aprond.Link
	claims *bridge.Claims
}

func (*linking) Name() string { return "bridge" }

func (l *linking) Init(r *aprond.Registrar) error {
	var err error
	l.link, err = r.Remote("ircs://irc.example:6697", aprond.LinkOptions{Rooms: map[string]aprond.LinkRoom{"general": {Remote: "#general"}}})
	l.claims = bridge.New(r.Host, l.link)
	return err
}

// A claim is proved by its code alone, once, and asks for the grant only
// then; its ID posts as the person only while they grant the link, and a
// release of their last claim revokes the grant.
func TestClaims(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l := &linking{}
	config := aprond.DefaultConfig()
	config.Delegation = []string{"bridge"}
	server := aprondtest.Serve(t, config, l)
	ada := server.Member("ada")
	claims := l.claims

	actor, person, err := claims.Actor(ctx, "Ada_IRC", aprond.RemoteUserOptions{Name: "ada_irc"})
	if err != nil || person || actor.UserID() != "ada_irc@irc.example:6697" {
		t.Fatalf("an unclaimed ID: %v, %v, %v", actor, person, err)
	}
	code := claims.Start("ada", "general", "ada_irc")
	for _, wrong := range []string{"", "x", code + "x"} {
		if _, ok, err := claims.Prove(ctx, "ada_irc", wrong); ok || err != nil {
			t.Fatalf("Prove(%q) = %v, %v", wrong, ok, err)
		}
	}
	if _, ok, _ := claims.Prove(ctx, "someone", code); ok {
		t.Fatal("another ID proved the claim")
	}
	if userID, ok, err := claims.Prove(ctx, "ADA_IRC", code); !ok || err != nil || userID != "ada" {
		t.Fatalf("Prove = %q, %v, %v", userID, ok, err)
	}
	if _, ok, _ := claims.Prove(ctx, "ada_irc", code); ok {
		t.Fatal("a code proved twice")
	}
	if owner, ok := claims.Owner("ada_irc"); !ok || owner != "ada" {
		t.Fatalf("Owner = %q, %v", owner, ok)
	}
	// Proved, but not granted: the remote user posts.
	if _, person, _ := claims.Actor(ctx, "ada_irc", aprond.RemoteUserOptions{}); person {
		t.Fatal("the person before the grant")
	}
	if _, err := ada.Command("general", "/delegate ircs://irc.example:6697"); err != nil {
		t.Fatal(err)
	}
	if actor, person, err := claims.Actor(ctx, "ada_irc", aprond.RemoteUserOptions{}); !person || err != nil || actor.UserID() != "ada" {
		t.Fatalf("once granted: %v, %v, %v", actor, person, err)
	}
	// A proof the bridge made itself, such as the network's account of
	// the ID, of someone who granted the link already, asks nothing more;
	// a release of one of two claims keeps the grant.
	if err := claims.Confirm(ctx, "ada_away", "ada", "general"); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if err := claims.Release(ctx, "ada_away", "ada"); err != nil || !l.link.Delegated("ada") {
		t.Fatalf("a release of one of two: %v, delegated %v", err, l.link.Delegated("ada"))
	}

	if err := claims.Release(ctx, "ada_irc", "bob"); !errors.Is(err, bridge.ErrNotClaimed) {
		t.Fatalf("a release by another: %v", err)
	}
	if err := claims.Release(ctx, "ada_irc", "ada"); err != nil {
		t.Fatal(err)
	}
	if l.link.Delegated("ada") {
		t.Fatal("the grant stays once Ada claims nothing")
	}
	if _, ok := claims.Owner("ada_irc"); ok {
		t.Fatal("released, still owned")
	}
}
