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
	host   *aprond.Host
	link   *aprond.Link
	claims *bridge.Claims
}

func (*linking) Name() string { return "bridge" }

func (l *linking) Init(r *aprond.Registrar) error {
	var err error
	l.link, err = r.Remote("ircs://irc.example:6697", aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: "general", Remote: "#general", Direction: aprond.LinkBoth}}})
	l.host, l.claims = r.Host, bridge.New(r.Host, l.link)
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
	if err != nil || person || actor.UserID() != "Ada_IRC@irc.example:6697" {
		t.Fatalf("an unclaimed ID: %v, %v, %v", actor, person, err)
	}
	// IDs are as the bridge gives them, case and all: one that differs in
	// case is another, which the bridge folds itself where its network
	// does.
	code, err := claims.Start("ada", "general", "ada_irc")
	if err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []string{"", "x", code + "x"} {
		if _, ok, err := claims.Prove(ctx, "ada_irc", wrong); ok || err != nil {
			t.Fatalf("Prove(%q) = %v, %v", wrong, ok, err)
		}
	}
	for _, other := range []string{"someone", "ADA_IRC"} {
		if _, ok, _ := claims.Prove(ctx, other, code); ok {
			t.Fatalf("%s proved the claim", other)
		}
	}
	if userID, ok, err := claims.Prove(ctx, "ada_irc", code); !ok || err != nil || userID != "ada" {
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
	// A claim is of the ID on the link's own network: the same ID of a
	// server the link relays is another user, which it does not reach.
	relayed, err := l.link.User(ctx, aprond.RemoteUserKey{Server: "wss://c.example/ws", ID: "ada_irc"}, aprond.RemoteUserOptions{})
	if err != nil || relayed.UserID() != "ada_irc@c.example" {
		t.Fatalf("a relayed user of the claimed ID: %v, %v", relayed, err)
	}
	if userID, ok := l.link.UserID(aprond.RemoteUserKey{ID: "ada_irc"}); !ok || userID == "ada" || userID == relayed.UserID() {
		t.Fatalf("the network's own user of the claimed ID: %q, %v", userID, ok)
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

// A sign-in's claim: Begin's state, carried through the network's
// sign-in, ties its end to the person, once, and only while it is fresh;
// Complete records the ID the network named, and asks for the grant.
func TestClaimsBySignIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l := &linking{}
	config := aprond.DefaultConfig()
	config.Delegation = []string{"bridge"}
	server := aprondtest.Serve(t, config, l)
	server.Member("ada")
	claims := l.claims

	state, err := claims.Begin("ada", "general")
	if err != nil || state == "" {
		t.Fatalf("Begin = %q, %v", state, err)
	}
	for _, wrong := range []string{"", "x", state + "x"} {
		if _, err := claims.Complete(ctx, wrong, "T1:U1"); !errors.Is(err, bridge.ErrUnknownState) {
			t.Fatalf("Complete(%q) = %v", wrong, err)
		}
	}
	if userID, err := claims.Complete(ctx, state, "T1:U1"); userID != "ada" || err != nil {
		t.Fatalf("Complete = %q, %v", userID, err)
	}
	if _, err := claims.Complete(ctx, state, "T1:U2"); !errors.Is(err, bridge.ErrUnknownState) {
		t.Fatalf("a state used twice: %v", err)
	}
	if owner, ok := claims.Owner("T1:U1"); !ok || owner != "ada" {
		t.Fatalf("Owner = %q, %v", owner, ok)
	}
	if _, err := claims.Start("ada", "general", "ada_irc"); err != nil {
		t.Fatal(err)
	}
	if err := claims.Confirm(ctx, "Ada_IRC", "ada", "general"); err != nil {
		t.Fatal(err)
	}
	if _, ok := claims.Owner("t1:u1"); ok {
		t.Fatal("an ID owned in another case")
	}
	if ids := claims.IDs("ada"); len(ids) != 2 || ids[0] != "Ada_IRC" || ids[1] != "T1:U1" {
		t.Fatalf("IDs = %q", ids)
	}
	if ids := claims.IDs("bob"); len(ids) != 0 {
		t.Fatalf("Bob's IDs = %q", ids)
	}

	// An expired one is no claim, and goes with the next Begin.
	expired := "claim-state " + l.link.Address() + " old"
	if err := l.host.Store().Put(expired, map[string]any{"user_id": "ada", "room_id": "general", "expires": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := claims.Complete(ctx, "old", "T1:U3"); !errors.Is(err, bridge.ErrUnknownState) {
		t.Fatalf("an expired state: %v", err)
	}
}
