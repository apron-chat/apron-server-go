package aprond

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/internal/authn"
	"github.com/apron-chat/apron-server-go/internal/oauthtest"
	"github.com/apron-chat/apron-server-go/store"
)

// The default tiers grant guests and members the actions everyone has, and
// each role what it adds; a user with no tier stored, or one no tier
// defines, is a guest or a member; and with them the server keeps no view,
// no default room, and hides no room from links. A policy's tiers replace
// them; and the role guest, which nothing grants, shows on a guest only
// where its tier shows it, and never on an account.
func TestDefaultTiers(t *testing.T) {
	app, _ := newTestServer(t, DefaultConfig())
	guest, member := newUserState("guest_1", "Ada"), newUserState("ada", "Ada")
	member.Identities = map[string]string{"email": "ada@example.com"}
	admin, moderator, bot := newUserState("root", "Root"), newUserState("mod", "Mod"), newUserState("bot", "Bot")
	admin.roles, moderator.roles, bot.roles = []string{RoleAdmin}, []string{RoleModerator}, []string{RoleBot}
	for _, u := range []*userState{admin, moderator, bot} {
		u.Identities = map[string]string{"email": u.id + "@example.com"}
	}
	all := []*userState{guest, member, admin, moderator, bot}
	app.mu.Lock()
	if app.tierOfLocked(guest).Tier != GuestTier() || app.tierOfLocked(member).Tier != MemberTier() || app.tierOfLocked(nil).Tier != GuestTier() {
		t.Error("the default tiers are wrong")
	}
	if len(app.access.limited) > 0 || len(app.access.defaultRooms) > 0 || app.access.unshared != nil {
		t.Error("the default tiers limit a view")
	}
	everyone := []Capability{CapWrite, CapCreateRoom, CapCreateThread, CapEditRoom, CapAddMembers, CapAvatar, CapPush, CapEmoji}
	for _, u := range all {
		app.accessLocked(u, app.defaultTierLocked(u))
		if u.view != nil || u.Tier != "" {
			t.Errorf("%s has the view %v and tier %q", u.id, u.view, u.Tier)
		}
		for _, c := range everyone {
			if !app.permitsLocked(u, c) {
				t.Errorf("%s may not %s", u.id, c)
			}
		}
	}
	for c, holders := range map[Capability][]*userState{
		CapRemoveMembers:  {admin, moderator},
		CapDeleteMessages: {admin, moderator},
		CapManageRooms:    {admin, moderator},
		CapServerProfile:  {admin},
		CapManageEmoji:    {admin},
		CapManageWebhooks: {admin},
		CapWebhooks:       {bot},
	} {
		for _, u := range all {
			if got, want := app.permitsLocked(u, c), slices.Contains(holders, u); got != want {
				t.Errorf("%s may %s: %v, want %v", u.id, c, got, want)
			}
		}
	}
	// A stored tier that nothing declares, such as a policy's, is read as
	// none: a member's, then, and the roles' on top.
	admin.Tier, member.Tier = "waiting", "waiting"
	app.refreshCapsLocked(admin)
	app.refreshCapsLocked(member)
	if app.tierOfLocked(member).Tier != MemberTier() || !app.permitsLocked(member, CapWrite) || !app.permitsLocked(admin, CapRemoveMembers) {
		t.Error("an undefined tier is not read as none")
	}
	app.unlock()

	config := DefaultConfig()
	// A guest tier without Roles: its guests show none, as without a policy.
	config.Access = newTestPolicy(Tiers{
		Guest: NewTier("guest", EveryRoom(""), TierOptions{Capabilities: []Capability{CapWrite}}),
		Others: []Tier{
			NewTier("odd", EveryRoom(""), TierOptions{Roles: []string{RoleGuest, "odd"}}),
			NewTier("marked", EveryRoom(""), TierOptions{Roles: []string{RoleGuest}}),
		},
	})
	app, _ = newTestServer(t, config)
	app.mu.Lock()
	defer app.unlock()
	guest.Tier, member.Tier = "", ""
	for _, u := range all {
		app.refreshCapsLocked(u)
		app.refreshShownLocked(u)
	}
	if !app.permitsLocked(guest, CapWrite) || app.permitsLocked(guest, CapAvatar) || !app.permitsLocked(member, CapAvatar) {
		t.Error("the policy did not replace the guest tier alone")
	}
	if !app.reservedLocked(RoleGuest) || len(guest.shownRoles()) != 0 || len(member.shownRoles()) != 0 {
		t.Errorf("guest is grantable %v, or shown as %v of a guest and %v of a member", !app.reservedLocked(RoleGuest), guest.shownRoles(), member.shownRoles())
	}
	// A guest in a tier that shows guest is shown with it, and an account
	// is not.
	guest.Tier, member.Tier = "marked", "odd"
	app.refreshShownLocked(guest)
	app.refreshShownLocked(member)
	if !slices.Equal(guest.shownRoles(), []string{RoleGuest}) || !slices.Equal(member.shownRoles(), []string{"odd"}) {
		t.Errorf("in tiers that show guest, a guest shows %v and an account %v", guest.shownRoles(), member.shownRoles())
	}
}

// everyScheme lists every scheme to sign up with (Access.SignUpSchemes).
var everyScheme = []string{SchemeGuest, SchemeWebAuthn, SchemeEmail, SchemeExternal}

// bindPolicy is a policy that declares the tiers it is, as they are.
type bindPolicy Tiers

func (p bindPolicy) Bind(*AccessCore) Tiers { return Tiers(p) }

func (bindPolicy) SignUpSchemes() []string { return everyScheme }

func (p bindPolicy) SignUp(Newcomer) (Tier, error) { return p.Guest, nil }

func (p bindPolicy) SignIn(u User) (Tier, error) { return u.Tier, nil }

// Open refuses tiers that do not say all they must, or that would start
// their users in a room they cannot see, and names what is wrong.
func TestTiersAreChecked(t *testing.T) {
	declared := func(others ...Tier) Tiers { return Tiers{Guest: GuestTier(), Member: MemberTier(), Others: others} }
	kept := store.NewMemory()
	_, httpServer, stop := startWith(t, kept, t.TempDir(), func(*Config) {})
	c := dialTestClient(t, httpServer)
	private, _ := saveRoom(t, c, "private", map[string]any{"title": "Secret", "private": true})
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": defaultRoomID})
	stop()
	for name, test := range map[string]struct {
		tiers Tiers
		want  string
	}{
		"no guest tier":       {Tiers{Member: MemberTier()}, "Tiers.Guest"},
		"no member tier":      {Tiers{Guest: GuestTier()}, "Tiers.Member"},
		"a zero tier":         {declared(Tier{}), "has no name"},
		"no name":             {declared(NewTier("", EveryRoom(""), TierOptions{})), "has no name"},
		"one name twice":      {declared(NewTier("member", EveryRoom(""), TierOptions{})), `two tiers named "member"`},
		"no view":             {declared(NewTier("lost", View{}, TierOptions{})), "does not say which rooms it sees"},
		"a default of no id":  {declared(NewTier("lost", EveryRoom("not a room_id"), TierOptions{})), "no room_id"},
		"a room of no id":     {declared(NewTier("lost", OnlyRooms("", ""), TierOptions{})), "no room_id"},
		"unknown capability":  {declared(NewTier("sings", EveryRoom(""), TierOptions{Capabilities: []Capability{"sing"}})), `"sing"`},
		"a default not there": {declared(NewTier("lost", OnlyRooms("nowhere"), TierOptions{})), "does not exist"},
		"a private default":   {declared(NewTier("lost", OnlyRooms(private), TierOptions{})), "private or a thread"},
		"a thread as default": {declared(NewTier("lost", OnlyRooms(thread), TierOptions{})), "private or a thread"},
	} {
		t.Run(name, func(t *testing.T) {
			config := DefaultConfig()
			config.Store, config.Access = kept, bindPolicy(test.tiers)
			server, err := openTest(config)
			if err == nil {
				_ = server.Shutdown(context.Background())
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("Open: %v, want an error with %s", err, test.want)
			}
		})
	}

	config := DefaultConfig()
	config.Roles = map[string][]string{RoleGuest: {"ada@example.com"}}
	if server, err := openTest(config); err == nil {
		_ = server.Shutdown(context.Background())
		t.Error("Open granted the role guest")
	}
}

// answer is what a policy answers (Access.SignUp, Access.SignIn).
type answer struct {
	tier Tier
	err  error
}

// answerPolicy answers everyone with answer, which its tests set.
type answerPolicy struct{ answer atomic.Pointer[answer] }

func (p *answerPolicy) Bind(*AccessCore) Tiers {
	return Tiers{Guest: GuestTier(), Member: MemberTier()}
}

func (*answerPolicy) SignUpSchemes() []string { return everyScheme }

func (p *answerPolicy) SignUp(Newcomer) (Tier, error) {
	a := p.answer.Load()
	return a.tier, a.err
}

func (p *answerPolicy) SignIn(User) (Tier, error) { return p.SignUp(Newcomer{}) }

// Whatever a policy leaves out or gets wrong in its answer keeps newcomers
// and accounts out: no tier, or one it did not declare, one of a declared
// tier's name included, and any error, whatever tier is beside it, a nil
// *Error included, as a policy's helper may return it.
func TestAnswersRefuseByDefault(t *testing.T) {
	policy := &answerPolicy{}
	policy.answer.Store(&answer{tier: MemberTier()})
	config := DefaultConfig()
	config.Access = policy
	app, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, token, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	signedIn(t, httpServer, id, token)
	policy.answer.Store(&answer{tier: GuestTier()})
	dialTestClient(t, httpServer)
	var none *Error
	for name, a := range map[string]answer{
		"zero":              {},
		"undeclared":        {tier: NewTier("other", EveryRoom(""), TierOptions{})},
		"same name":         {tier: NewTier("guest", EveryRoom(""), TierOptions{})},
		"an error":          {err: errors.New("Not today")},
		"a tier with one":   {MemberTier(), errors.New("Not today")},
		"a tier with a nil": {MemberTier(), none},
	} {
		policy.answer.Store(&a)
		c, _ := dialRaw(t, httpServer)
		c.expectError(t, "auth", name, map[string]any{"scheme": "guest"}, CodeUnsupported)
		c.expectError(t, "auth", name+", signing in", map[string]any{"scheme": "token", "token": token}, CodeDenied)
		app.mu.Lock()
		if app.admitsNewLocked(authn.Identity{Scheme: "email", Subject: "ada@example.com"}) {
			t.Errorf("%s: a new account was let in", name)
		}
		// So it does while the server restores its state, before it has
		// taken the account's tier.
		u := app.users.Get(id)
		kept := u.tier
		u.tier = Tier{}
		if app.admittedLocked(u) {
			t.Errorf("%s: an account of no tier yet may sign in", name)
		}
		u.tier = kept
		app.mu.Unlock()
	}
}

// testPolicy is an access policy for the tests, which admits everyone the
// server admits, with tiers it is told to give.
type testPolicy struct {
	core  *AccessCore
	tiers Tiers
	mu    sync.Mutex
	// invited is the tier of an invited account.
	invited Tier
	// refuseInvited refuses an invited account.
	refuseInvited error
	// signIn is what an account that exists, by user_id, gets as it signs
	// in, in place of keeping its tier.
	signIn map[string]answer
}

// newTestPolicy is a policy with the tiers, and the default guest and
// member tiers unless they say others.
func newTestPolicy(tiers Tiers) *testPolicy {
	if tiers.Guest == (Tier{}) {
		tiers.Guest = GuestTier()
	}
	if tiers.Member == (Tier{}) {
		tiers.Member = MemberTier()
	}
	return &testPolicy{tiers: tiers, invited: tiers.Member, signIn: make(map[string]answer)}
}

func (p *testPolicy) Bind(core *AccessCore) Tiers {
	p.core = core
	// Until Bind returns there is nothing to change.
	core.SignUpSchemesChanged()
	if err := core.SetTier(context.Background(), "ada", GuestTier(), MemberTier()); err == nil {
		panic("SetTier before the tiers are declared")
	}
	return p.tiers
}

func (*testPolicy) SignUpSchemes() []string { return everyScheme }

func (p *testPolicy) SignUp(n Newcomer) (Tier, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case n.Scheme == SchemeGuest:
		return p.tiers.Guest, nil
	case n.Invited:
		return p.invited, p.refuseInvited
	}
	return p.tiers.Member, nil
}

func (p *testPolicy) SignIn(u User) (Tier, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a, ok := p.signIn[u.ID]; ok {
		return a.tier, a.err
	}
	return u.Tier, nil
}

// signedIn resumes the account id with its token on a new connection.
func signedIn(t *testing.T, httpServer *httptest.Server, id, token string) *testClient {
	t.Helper()
	c, _ := dialRaw(t, httpServer)
	c.result(t, "auth", "resume", map[string]any{"scheme": "token", "token": token})
	c.userID = id
	c.drain(t)
	return c
}

// A user given a tier that sees some rooms alone (OnlyRooms) sees no other
// as soon as SetTier returns: it is taken out of a room it was in, which
// room_update left tells; the room is then unknown to its requests, and
// room_list lists in full for a latest_log_id from before. Nobody who sees
// both may show the room to such users, by a reply in a room they see or a
// move, whoever has the tier; but from one room of its view to another they
// may. A tier that sees it lists it again, and lets the user join it.
func TestOnlyRooms(t *testing.T) {
	narrow := NewTier("narrow", OnlyRooms("", "faq"), TierOptions{Capabilities: everyoneMay})
	policy := newTestPolicy(Tiers{Others: []Tier{narrow}})
	config := DefaultConfig()
	config.Access = policy
	config.Extensions = defaults().Add(testExtension{"faq", func(r *Registrar) error {
		_, err := r.Host.SeedRoom(r.Host.Context(), "faq", "FAQ")
		return err
	}})
	app, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, token, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ada, guest := signedIn(t, httpServer, id, token), dialTestClient(t, httpServer)
	other, _ := saveRoom(t, guest, "other", map[string]any{"title": "Other"})
	saveRoom(t, guest, "thread", map[string]any{"parent_room_id": defaultRoomID, "description": "Side talk"})
	inOther, _ := save(t, guest, "in-other", map[string]any{"room_id": other, "body": map[string]any{"text": "in other"}})
	inGeneral, _ := save(t, guest, "in-general", map[string]any{"body": map[string]any{"text": "hello"}})
	reply := map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inOther}}
	guest.expectError(t, "message", "early", reply, CodeDenied)
	ada.drain(t)
	joinRoom(t, ada, other)
	guest.drain(t)
	since := historyPage(t, ada, other, map[string]any{})["latest_log_id"]

	if err := policy.core.SetTier(ctx, id, MemberTier(), narrow); err != nil {
		t.Fatal(err)
	}
	expectLeft(t, ada, other, id)
	ada.expectQuiet(t)
	ada.expectError(t, "history", "history", map[string]any{"room_id": other}, CodeInvalidParams)
	ada.expectError(t, "room_join", "join", map[string]any{"room_id": other}, CodeInvalidParams)
	// Nor may anyone add it there, as its tier says no more of why.
	guest.drain(t)
	expectFailure(t, guest.call(t, "room_join", "add", map[string]any{"room_id": other, "user_id": id})["error"].(map[string]any), CodeDenied, id+" is limited to other rooms")
	ada.expectError(t, "message", "quote", reply, CodeInvalidParams)
	listed := listRooms(t, ada, map[string]any{"latest_log_id": since})
	if _, ok := listed["left"]; ok || !slices.Equal(roomIDs(t, listed["not_joined"]), []string{"faq"}) || !slices.Equal(roomIDs(t, listed["joined"]), []string{defaultRoomID}) {
		t.Fatalf("listed since %v once the room was out of view: %#v", since, listed)
	}

	// The view's other room is as its default room is: joined, posted in, and with
	// its record left to those who manage rooms.
	joinRoom(t, ada, "faq")
	save(t, ada, "in-faq", map[string]any{"room_id": "faq", "body": map[string]any{"text": "why?"}})
	ada.expectError(t, "room_set", "retitle", map[string]any{"room_id": "faq", "title": "Mine"}, CodeDenied)

	guest.drain(t)
	if listed := listRooms(t, guest, map[string]any{}); !slices.Contains(roomIDs(t, listed["joined"]), other) {
		t.Fatalf("the guest left the room another tier does not see: %#v", listed)
	}
	guest.expectError(t, "message", "quote", reply, CodeDenied)
	guest.expectError(t, "message", "move", map[string]any{"message_id": inGeneral, "room_id": other, "body": map[string]any{"text": "hello"}}, CodeDenied)
	// Between the rooms of the view, either shows nothing ada cannot see; nor
	// does a reply the other way.
	joinRoom(t, guest, "faq")
	save(t, guest, "reply-in-faq", map[string]any{"room_id": "faq", "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inGeneral}})
	save(t, guest, "move-to-faq", map[string]any{"message_id": inGeneral, "room_id": "faq", "body": map[string]any{"text": "hello"}})
	save(t, guest, "reply-in-other", map[string]any{"room_id": other, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inGeneral}})

	ada.drain(t)
	if err := policy.core.SetTier(ctx, id, narrow, MemberTier()); err != nil {
		t.Fatal(err)
	}
	ada.expectQuiet(t)
	if listed := listRooms(t, ada, map[string]any{}); !slices.Contains(roomIDs(t, listed["not_joined"]), other) {
		t.Fatalf("listed once the room is in view: %#v", listed)
	}
	joinRoom(t, ada, other)
}

// SetTier changes what a user may do as soon as it returns: a tier without
// a capability refuses it, with the tier's Refusal, and the tier is kept
// with the user; it takes only tiers the policy declared. A tier that SignUp gives an
// invited account, or SetTier an account, is stored with it, and outlives
// a restart; and as the account signs in, SignIn may keep
// it, refuse the account with a text, or give it another.
func TestSetTier(t *testing.T) {
	const hush = "Hush: you may not do that here"
	quiet := NewTier("quiet", EveryRoom(""), TierOptions{Capabilities: []Capability{CapWrite}, Refusal: hush})
	mute := NewTier("mute", EveryRoom(""), TierOptions{Refusal: hush})
	away := NewTier("away", EveryRoom("away"), TierOptions{Capabilities: []Capability{CapWrite}})
	held := NewTier("held", JoinedRooms(), TierOptions{})
	declared := Tiers{Others: []Tier{quiet, mute, away, held}}
	policy := newTestPolicy(declared)
	kept := store.NewMemory()
	configure := func(config *Config) {
		config.Access = policy
		config.Extensions = defaults().Add(testExtension{"away", func(r *Registrar) error {
			_, err := r.Host.SeedRoom(r.Host.Context(), "away", "Away")
			return err
		}})
	}
	app, httpServer, stop := startWith(t, kept, t.TempDir(), configure)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	if err := policy.core.SetTier(ctx, c.userID, GuestTier(), quiet); err != nil {
		t.Fatal(err)
	}
	// A guest shows guest whatever its tier: nothing changed to tell.
	c.expectQuiet(t)
	type request struct {
		method string
		params map[string]any
	}
	hushed := func(requests map[string]request) {
		t.Helper()
		for name, request := range requests {
			frame := c.call(t, request.method, name, request.params)
			failure, _ := frame["error"].(map[string]any)
			if errorCode(frame) != CodeDenied || failure["message"] != hush {
				t.Errorf("%s: %#v, want the tier's refusal", name, frame)
			}
		}
	}
	hushed(map[string]request{
		"room":   {"room_set", map[string]any{"title": "Mine"}},
		"thread": {"room_set", map[string]any{"parent_room_id": defaultRoomID}},
		"edit":   {"room_set", map[string]any{"room_id": defaultRoomID, "title": "Mine"}},
		"avatar": {"me", map[string]any{"avatar": "https://example.com/a.png"}},
	})
	if _, reply := runCommand(t, c, "/emoji remove :x:"); reply["error"] == nil {
		t.Fatalf("/emoji remove: %#v", reply)
	}
	// It still may write.
	posted, _ := save(t, c, "post", map[string]any{"body": map[string]any{"text": "still here"}})
	app.mu.RLock()
	tier := app.users.Get(c.userID).Tier
	app.mu.RUnlock()
	if tier != quiet.Name() {
		t.Fatalf("tier %q", tier)
	}
	// Without CapWrite it writes in no way: a message, an edit, a reaction,
	// or live text.
	if err := policy.core.SetTier(ctx, c.userID, quiet, mute); err != nil {
		t.Fatal(err)
	}
	hushed(map[string]request{
		"message":  {"message", map[string]any{"body": map[string]any{"text": "hi"}}},
		"revise":   {"message", map[string]any{"message_id": posted, "body": map[string]any{"text": "hi"}}},
		"reaction": {"reactions", map[string]any{"message_id": posted, "emojis": []any{"👍"}}},
		"live":     {"command", map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "/embed-append"}}},
	})
	if err := policy.core.SetTier(ctx, c.userID, mute, quiet); err != nil {
		t.Fatal(err)
	}
	// A SetTier that expected another tier changes nothing.
	if err := policy.core.SetTier(ctx, c.userID, GuestTier(), MemberTier()); !errors.Is(err, ErrTierChanged) {
		t.Fatalf("SetTier from a tier the user does not have: %v", err)
	}
	// Nor does one of a tier the policy did not declare, whatever its name;
	// from the zero Tier, which only an account of a tier the policy no
	// longer declares has (TestStoredTiersAndDefaultRooms), the user's tier
	// changed.
	for _, tiers := range [][2]Tier{{quiet, {}}, {quiet, NewTier("mute", EveryRoom(""), TierOptions{})}, {NewTier("quiet", EveryRoom(""), TierOptions{}), mute}} {
		if err := policy.core.SetTier(ctx, c.userID, tiers[0], tiers[1]); err == nil || errors.Is(err, ErrTierChanged) {
			t.Errorf("SetTier from %q to %q, one of them undeclared: %v", tiers[0], tiers[1], err)
		}
	}
	if err := policy.core.SetTier(ctx, c.userID, Tier{}, mute); !errors.Is(err, ErrTierChanged) {
		t.Errorf("SetTier from the zero Tier: %v", err)
	}
	if err := policy.core.SetTier(ctx, c.userID, quiet, GuestTier()); err != nil {
		t.Fatal(err)
	}
	c.expectQuiet(t)
	saveRoom(t, c, "after", map[string]any{"title": "Mine"})
	if err := policy.core.SetTier(ctx, "nobody", GuestTier(), quiet); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("SetTier of no user: %v", err)
	}

	// A tier's new user joins its default room, but one that sees joined rooms alone
	// joins it nowhere, not even in the server's default room. Live text
	// asked for as a reply before then, which starts after, names no message
	// the user cannot see.
	leaveRoom(t, c, defaultRoomID)
	if err := policy.core.SetTier(ctx, c.userID, GuestTier(), away); err != nil {
		t.Fatal(err)
	}
	other := dialTestClient(t, httpServer)
	joinRoom(t, other, "away")
	inGeneral, _ := save(t, other, "in-general", map[string]any{"body": map[string]any{"text": "hello"}})
	_, writeURL, _ := liveCommand(t, other, "live", map[string]any{"room_id": "away", "body": map[string]any{"text": "/embed-append"}, "reply_to": map[string]any{"message_id": inGeneral}})
	if err := policy.core.SetTier(ctx, c.userID, away, held); err != nil {
		t.Fatal(err)
	}
	c.drain(t)
	if listed := listRooms(t, c, map[string]any{}); slices.Contains(roomIDs(t, listed["joined"]), defaultRoomID) || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("a user that sees joined rooms alone lists %#v", listed)
	}
	if status, _, _ := httpDo(t, http.MethodPut, writeURL, strings.NewReader("live"), ""); status != http.StatusNoContent {
		t.Fatalf("live text: status %d", status)
	}
	if posted := c.notification(t, "message"); posted["room_id"] != "away" || posted["reply_to"] != nil {
		t.Fatalf("live text that replies to a message the user cannot see: %#v", posted)
	}
	// One that had no default room joins that of its new tier, general
	// included.
	if err := policy.core.SetTier(ctx, c.userID, held, GuestTier()); err != nil {
		t.Fatal(err)
	}
	c.drain(t)
	if listed := listRooms(t, c, map[string]any{}); !slices.Contains(roomIDs(t, listed["joined"]), defaultRoomID) {
		t.Fatalf("a user whose tier saw joined rooms alone is not in its new default room: %#v", listed)
	}

	policy.invited = quiet
	invited, token, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	policy.invited, policy.refuseInvited = MemberTier(), errors.New("No more invitations")
	if _, _, err := app.member(ctx, InvitationOptions{}, "cy@example.com"); err == nil || !strings.Contains(err.Error(), "No more invitations") {
		t.Fatalf("an invited account the policy refuses: %v", err)
	}
	policy.refuseInvited = nil
	set, _, err := app.member(ctx, InvitationOptions{}, "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.core.SetTier(ctx, set, MemberTier(), quiet); err != nil {
		t.Fatal(err)
	}
	stop()
	policy = newTestPolicy(declared)
	app, httpServer, _ = startWith(t, kept, t.TempDir(), configure)
	app.mu.RLock()
	for _, id := range []string{invited, set} {
		if u := app.users.Get(id); app.tierOfLocked(u).Tier != quiet || app.permitsLocked(u, CapAvatar) {
			t.Errorf("%s after a restart: tier %q", id, u.Tier)
		}
	}
	app.mu.RUnlock()

	avatar := map[string]any{"avatar": "https://example.com/a.png"}
	signedIn(t, httpServer, invited, token).expectError(t, "me", "kept", avatar, CodeDenied)
	policy.mu.Lock()
	policy.signIn[invited] = answer{err: errors.New("Not today")}
	policy.mu.Unlock()
	refused, _ := dialRaw(t, httpServer)
	frame := refused.call(t, "auth", "refused", map[string]any{"scheme": "token", "token": token})
	if failure, _ := frame["error"].(map[string]any); errorCode(frame) != CodeDenied || failure["message"] != "Not today" {
		t.Fatalf("a refused sign-in: %#v", frame)
	}
	policy.mu.Lock()
	policy.signIn[invited] = answer{tier: MemberTier()}
	policy.mu.Unlock()
	signedIn(t, httpServer, invited, token).result(t, "me", "given", avatar)
	app.mu.RLock()
	defer app.mu.RUnlock()
	if tier := app.users.Get(invited).Tier; tier != "" {
		t.Fatalf("signed in with tier %q stored", tier)
	}
}

// Host.Join joins any user to a room it sees, as its room_join would, and
// refuses a room it does not. Host.Public answers from the start, as the
// extensions start (Init).
func TestHostJoin(t *testing.T) {
	var host *Host
	var public bool
	_, httpServer := newTestServer(t, extensionConfig(testExtension{"joiner", func(r *Registrar) error {
		host = r.Host
		public = host.Public(defaultRoomID)
		return nil
	}}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !public || !host.Public(defaultRoomID) {
		t.Errorf("Host.Public(general) in Init %v, after %v", public, host.Public(defaultRoomID))
	}
	a := dialTestClient(t, httpServer)
	b := dialTestClient(t, httpServer)
	expectMembership(t, a, defaultRoomID, b.userID, true)
	other, _ := saveRoom(t, a, "other", map[string]any{"title": "Other"})
	private, _ := saveRoom(t, a, "private", map[string]any{"title": "Secret", "private": true})

	if err := host.Join(ctx, b.userID, other); err != nil {
		t.Fatal(err)
	}
	if record := joinedRecord(t, b.read(t), b.userID); record["room_id"] != other {
		t.Fatalf("joined %#v", record)
	}
	expectMembership(t, a, other, b.userID, true)
	// Joining again changes nothing.
	if err := host.Join(ctx, b.userID, other); err != nil {
		t.Fatal(err)
	}
	for name, roomID := range map[string]string{"private": private, "unknown": "nowhere"} {
		if err := host.Join(ctx, b.userID, roomID); err == nil {
			t.Errorf("%s: joined", name)
		}
	}
	if err := host.Join(ctx, "nobody", other); err == nil {
		t.Error("joined no user")
	}
	b.expectQuiet(t)
	a.expectQuiet(t)
}

// visitorPolicy is an intercom-style support server's policy, to check
// that tiers allow one: each guest arrives as a visitor, which sees the
// rooms it is in alone, and a bot gives it a thread of its own under
// general, the support room; members see everything.
type visitorPolicy struct {
	host *Host
	bot  *Bot
}

var visitorTier = NewTier("visitor", JoinedRooms(), TierOptions{Capabilities: []Capability{CapWrite}})

func (*visitorPolicy) Bind(*AccessCore) Tiers {
	return Tiers{Guest: visitorTier, Member: MemberTier()}
}

func (*visitorPolicy) SignUpSchemes() []string { return everyScheme }

func (*visitorPolicy) SignUp(n Newcomer) (Tier, error) {
	if n.Scheme == SchemeGuest || n.From != nil && n.From.Tier == visitorTier {
		// A visitor's sign-up keeps it a visitor: the guest becomes the
		// account in place, in its thread.
		return visitorTier, nil
	}
	return MemberTier(), nil
}

func (*visitorPolicy) SignIn(u User) (Tier, error) { return u.Tier, nil }

func (p *visitorPolicy) Arrived(ctx context.Context, u User) {
	if u.Account {
		return
	}
	raw, err := p.bot.Call(ctx, "room_set", map[string]any{"parent_room_id": defaultRoomID, "title": "Visit of " + u.ID})
	var made struct {
		RoomID string `json:"room_id"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &made)
	}
	if err == nil {
		err = p.host.Join(ctx, u.ID, made.RoomID)
	}
	if err != nil {
		p.host.Logger().Error("visitor", "error", err)
	}
}

// A policy can give each guest a thread of its own, which is all it sees,
// as an intercom does: the guest arrives seeing nothing, its policy
// (Arriver) makes its thread and joins it there, after which it reads and
// posts there alone; a member's reply there may not quote what the visitor
// cannot see. It sees another room once someone adds it
// there, until it leaves; it joins none itself.
func TestVisitorThread(t *testing.T) {
	policy := &visitorPolicy{}
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Extensions = defaults().Add(testExtension{"support", func(r *Registrar) error {
			policy.host = r.Host
			var err error
			policy.bot, err = r.Bot("support", BotOptions{Name: "Support"})
			return err
		}})
		config.Access = policy
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inGeneral, err := policy.bot.Post(ctx, defaultRoomID, "staff only")
	if err != nil {
		t.Fatal(err)
	}

	if policy.host.Public(defaultRoomID) {
		t.Error("newcomers, who see no room, are said to see general")
	}

	visitor, _ := dialRaw(t, httpServer)
	before, result := visitor.request(t, "auth", "auth", map[string]any{"scheme": "guest"})
	visitor.userID = result["you"].(map[string]any)["user_id"].(string)
	if len(before) != 0 {
		t.Fatalf("frames before the auth result: %#v", before)
	}
	joined := visitor.read(t)
	record := joinedRecord(t, joined, visitor.userID)
	thread := record["room_id"].(string)
	if record["parent_room_id"] != defaultRoomID || !slices.Equal(slices.Sorted(slices.Values(memberIDs(record))), []string{visitor.userID, "support"}) {
		t.Fatalf("joined %#v", record)
	}
	visitor.drain(t)

	listed := listRooms(t, visitor, map[string]any{})
	if !slices.Equal(roomIDs(t, listed["joined"]), []string{thread}) || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("the visitor lists %#v", listed)
	}
	save(t, visitor, "hello", map[string]any{"room_id": thread, "body": map[string]any{"text": "hello?"}})
	visitor.expectError(t, "message", "general", map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "hi"}}, CodeInvalidParams)
	visitor.expectError(t, "history", "history", map[string]any{"room_id": defaultRoomID}, CodeInvalidParams)
	visitor.expectError(t, "room_set", "thread", map[string]any{"parent_room_id": thread}, CodeDenied)
	if page := historyPage(t, visitor, thread, map[string]any{}); len(records(t, page, "messages")) != 1 {
		t.Fatalf("the thread's history: %#v", page)
	}
	// Staff see it, and reply there, but not quoting general.
	if _, err := policy.bot.Post(ctx, thread, "how can we help?"); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.bot.Post(ctx, thread, "see this", ReplyTo(inGeneral)); err == nil {
		t.Fatal("a reply in the visitor's thread quoted general")
	}
	if snapshot := notificationParams(t, visitor.read(t), "message"); snapshot["room_id"] != thread {
		t.Fatalf("the visitor got %#v", snapshot)
	}
	visitor.expectQuiet(t)

	// The visitor's sign-up keeps its thread: the guest becomes the
	// account in place, which sees the thread alone.
	if result := visitor.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "ada@example.com", "user_id": "ada"}); len(result) != 0 {
		t.Fatalf("proposal result: %#v", result)
	}
	_, result = approve(t, visitor, mailbox.receive(t).Code, nil)
	if you := result["you"].(map[string]any); you["user_id"] != visitor.userID {
		t.Fatalf("signed up as %#v", you)
	}
	visitor.drain(t)
	listed = listRooms(t, visitor, map[string]any{})
	if !slices.Equal(roomIDs(t, listed["joined"]), []string{thread}) || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("the visitor's account lists %#v", listed)
	}
	app.mu.RLock()
	account := app.users.Get(visitor.userID)
	tier, isAccount := account.Tier, account.Account()
	app.mu.RUnlock()
	if tier != visitorTier.Name() || !isAccount {
		t.Fatalf("the visitor's account has tier %q, is an account %v", tier, isAccount)
	}

	general := map[string]any{"room_id": defaultRoomID}
	visitor.expectError(t, "room_join", "join", general, CodeInvalidParams)
	if _, err := policy.bot.Call(ctx, "room_join", map[string]any{"room_id": defaultRoomID, "user_id": visitor.userID}); err != nil {
		t.Fatal(err)
	}
	if record := joinedRecord(t, visitor.read(t), visitor.userID); record["room_id"] != defaultRoomID {
		t.Fatalf("joined %#v", record)
	}
	visitor.drain(t)
	visitor.result(t, "history", "added", general)
	leaveRoom(t, visitor, defaultRoomID)
	visitor.expectError(t, "history", "left", general, CodeInvalidParams)
	visitor.expectError(t, "room_join", "rejoin", general, CodeInvalidParams)
	if listed := listRooms(t, visitor, map[string]any{}); !slices.Equal(roomIDs(t, listed["joined"]), []string{thread}) || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("the visitor lists %#v once it left general", listed)
	}
}

// schemesPolicy lists the schemes its test sets to sign up with, counts
// how often the server reads them, and refuses a guest it does not list in
// words of its own.
type schemesPolicy struct {
	*testPolicy
	listed atomic.Pointer[[]string]
	reads  atomic.Int32
}

func (p *schemesPolicy) SignUpSchemes() []string {
	p.reads.Add(1)
	return *p.listed.Load()
}

func (p *schemesPolicy) SignUp(n Newcomer) (Tier, error) {
	if n.Scheme == SchemeGuest && !slices.Contains(*p.listed.Load(), SchemeGuest) {
		return Tier{}, &Error{Code: CodeUnsupported, Message: "No guests today"}
	}
	return p.testPolicy.SignUp(n)
}

// The schemes a policy lists to sign up with are those the server frame
// offers, besides token, which an invitation signs up with wherever a
// policy decides (PROTOCOL.md Appendix B.3), read as the server starts and
// at each change the policy tells it of, not for each connection; signup
// is absent where it is the same as auth. A guest it does not list is
// refused in its words; an address it does not list makes no account, by
// itself or a guest's, though SignUp would let it in, unless the operator
// names it. A name of no scheme stops the server from starting, and is
// left out of a change. A guest comes in with the policy's guest tier or
// not at all, and its passkey makes an account only where the policy lists
// passkeys.
func TestSignUpSchemes(t *testing.T) {
	bad := &schemesPolicy{testPolicy: newTestPolicy(Tiers{})}
	bad.listed.Store(&[]string{SchemeEmail, "e-mail"})
	config := DefaultConfig()
	config.Access = bad
	if server, err := openTest(config); err == nil {
		_ = server.Shutdown(context.Background())
		t.Error("Open took a scheme to sign up with that there is not")
	}

	policy := &schemesPolicy{testPolicy: newTestPolicy(Tiers{})}
	policy.listed.Store(&[]string{SchemeEmail})
	_, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Access = policy
		config.Roles = map[string][]string{"staff": {"ann@example.com"}}
	})
	mailed := func(want string) {
		t.Helper()
		select {
		case message := <-mailbox:
			if message.To != want {
				t.Fatalf("mailed %s, want %q", message.To, want)
			}
		case <-time.After(100 * time.Millisecond):
			if want != "" {
				t.Fatalf("mailed nothing, want %s", want)
			}
		}
	}
	offers := func(auth []any, signup any) {
		t.Helper()
		_, frame := dialRaw(t, httpServer)
		params := frame["params"].(map[string]any)
		if !reflect.DeepEqual(params["auth"], auth) || !reflect.DeepEqual(params["signup"], signup) {
			t.Fatalf("auth %#v and signup %#v, want %#v and %#v", params["auth"], params["signup"], auth, signup)
		}
	}
	listed := func(schemes ...string) {
		policy.listed.Store(&schemes)
		policy.core.SignUpSchemesChanged()
	}

	startReads := policy.reads.Load()
	offers([]any{"email", "token"}, nil)
	guest, _ := dialRaw(t, httpServer)
	frame := guest.call(t, "auth", "guest", map[string]any{"scheme": "guest"})
	if failure, _ := frame["error"].(map[string]any); failure["code"] != float64(CodeUnsupported) || failure["message"] != "No guests today" {
		t.Errorf("a guest the policy does not list: %#v", frame)
	}

	listed()
	offers([]any{"email", "token"}, []any{"token"})
	ada, _ := dialRaw(t, httpServer)
	propose(t, ada, "ada@example.com")
	mailed("")
	ann, _ := dialRaw(t, httpServer)
	propose(t, ann, "ann@example.com")
	code := mailbox.receive(t).Code
	if _, result := approve(t, ann, code, nil); result["you"] == nil {
		t.Fatalf("the sign-up of an address the operator names: %#v", result)
	}

	listed(SchemeGuest)
	offers([]any{"email", "token", "guest"}, []any{"token", "guest"})
	// Each change sent the open connection a new server frame.
	guest.drain(t)
	guest.result(t, "auth", "guest-again", map[string]any{"scheme": "guest"})
	guest.drain(t)
	propose(t, guest, "gus@example.com")
	mailed("")
	if reads := policy.reads.Load() - startReads; reads != 2 {
		t.Errorf("the server read the schemes %d times for 2 changes", reads)
	}
	listed(SchemeGuest, SchemeEmail)
	offers([]any{"email", "token", "guest"}, nil)
	guest.drain(t)
	propose(t, guest, "gwen@example.com")
	mailed("gwen@example.com")

	listed(SchemeEmail, "e-mail")
	offers([]any{"email", "token"}, nil)

	// A guest comes in with the guest tier alone: another refuses it.
	answers := &answerPolicy{}
	answers.answer.Store(&answer{tier: MemberTier()})
	config = DefaultConfig()
	config.Access = answers
	_, answerServer := newTestServer(t, config)
	member, _ := dialRaw(t, answerServer)
	member.expectError(t, "auth", "guest", map[string]any{"scheme": "guest"}, CodeUnsupported)

	// A guest's passkey makes no account where the policy lists guests but
	// no passkeys.
	passkeys := &schemesPolicy{testPolicy: newTestPolicy(Tiers{})}
	passkeys.listed.Store(&[]string{SchemeGuest})
	config = DefaultConfig()
	config.Access = passkeys
	config.WebAuthn = testWebAuthn(t)
	_, passkeyServer := newTestServer(t, config)
	visitor, _ := dialOrigin(t, passkeyServer, testPasskeyOrigin)
	guestAuth(t, visitor)
	authenticator := newTestAuthenticator(t)
	options := passkeyResult(t, passkeyCall(t, visitor, "begin", "register", "begin", nil))
	frame = passkeyCall(t, visitor, "finish", "register", "finish", map[string]any{"credential": authenticator.registration(t, options, testPasskeyOrigin)})
	if failure, _ := frame["error"].(map[string]any); failure["code"] != float64(CodeDenied) {
		t.Errorf("a guest's passkey where the policy lists none: %#v", frame)
	}
}

// rolePolicy holds back new accounts in a tier of their own, quiet, and
// lets in a moderator as a member, as lobby mode does a waiting account;
// and refuses a guest's sign-up once shut.
type rolePolicy struct{ shut *atomic.Bool }

var quietTier = NewTier("quiet", EveryRoom(""), TierOptions{Capabilities: []Capability{CapWrite}, Roles: []string{"quiet"}})

func (rolePolicy) Bind(*AccessCore) Tiers {
	return Tiers{Guest: GuestTier(), Member: MemberTier(), Others: []Tier{quietTier}}
}

func (rolePolicy) SignUpSchemes() []string { return everyScheme }

func (p rolePolicy) SignUp(n Newcomer) (Tier, error) {
	switch {
	case n.From != nil && p.shut.Load():
		return Tier{}, errors.New("Guests stay guests")
	case n.Scheme == SchemeGuest:
		return GuestTier(), nil
	}
	return quietTier, nil
}

func (rolePolicy) SignIn(u User) (Tier, error) {
	if u.HasRole(RoleModerator) {
		return MemberTier(), nil
	}
	return u.Tier, nil
}

// An account whose roles change while it is signed in, as by an identity
// it adds, takes the tier the policy gives it with them at once, not at
// its next sign-in: its connection may do what the tier lets it as soon
// as the result arrives. A guest whose sign-up the policy has come to refuse
// since its code was mailed stays the guest it was.
func TestReadmitOnRoleChange(t *testing.T) {
	identity := &Identity{Subject: "idp:9", Roles: []string{RoleModerator}}
	config := extensionConfig(ssoExtension(identity))
	mailbox := make(testMailbox, 4)
	config.EmailSender = mailbox
	var shut atomic.Bool
	config.Access = rolePolicy{&shut}
	app, httpServer := newTestServer(t, config)
	c, _ := dialRaw(t, httpServer)
	propose(t, c, "wes@example.com")
	_, result := approve(t, c, mailbox.receive(t).Code, map[string]any{"user_id": "wes"})
	c.userID = result["you"].(map[string]any)["user_id"].(string)
	if roles := result["you"].(map[string]any)["roles"]; !slices.Equal(asList(roles), []any{"quiet"}) {
		t.Fatalf("signed up with roles %#v", roles)
	}
	c.drain(t)
	c.expectError(t, "room_set", "held", map[string]any{"title": "Mine"}, CodeDenied)

	client := oauthtest.New(t, httpServer.URL)
	_, result = c.request(t, "auth", "external", redemption(client, externalCode(t, client, httpServer.URL+"/oauth/authorize", httpServer.URL)))
	if roles := result["you"].(map[string]any)["roles"]; !slices.Equal(asList(roles), []any{RoleModerator}) {
		t.Fatalf("roles after the identity granted moderator: %#v", roles)
	}
	saveRoom(t, c, "mine", map[string]any{"title": "Mine"})
	app.mu.RLock()
	tier := app.users.Get(c.userID).tier
	app.mu.RUnlock()
	if tier != MemberTier() {
		t.Fatalf("tier %q", tier)
	}

	guest := dialTestClient(t, httpServer)
	propose(t, guest, "gus@example.com")
	code := mailbox.receive(t).Code
	shut.Store(true)
	guest.expectError(t, "auth", "sign-up", map[string]any{"scheme": "email", "token": code}, CodeDenied)
	app.mu.RLock()
	defer app.mu.RUnlock()
	if u := app.users.Get(guest.userID); u == nil || u.Account() {
		t.Fatalf("a guest whose sign-up was refused is %+v", u)
	}
}

// An account keeps the tier it was given when a later start of the server
// declares another as its members', an account made before there was a
// policy included, and a private room is nobody's default room. One whose
// tier the policy declares no more stays out until the policy places it.
func TestStoredTiersAndDefaultRooms(t *testing.T) {
	newbie := NewTier("newbie", OnlyRooms(""), TierOptions{})
	trusted := NewTier("trusted", EveryRoom(""), TierOptions{Capabilities: everyoneMay})
	kept := store.NewMemory()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	app, _, stop := startWith(t, kept, t.TempDir(), func(*Config) {})
	early, _, err := app.member(ctx, InvitationOptions{}, "eve@example.com")
	if err != nil {
		t.Fatal(err)
	}
	stop()
	app, httpServer, stop := startWith(t, kept, t.TempDir(), func(config *Config) {
		config.Access = newTestPolicy(Tiers{Member: newbie, Others: []Tier{trusted}})
	})
	id, _, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	private, _ := saveRoom(t, dialTestClient(t, httpServer), "private", map[string]any{"title": "Secret", "private": true})
	stop()
	app, httpServer, stop = startWith(t, kept, t.TempDir(), func(config *Config) {
		config.Access = newTestPolicy(Tiers{Guest: NewTier("guest", EveryRoom(private), TierOptions{}), Member: trusted, Others: []Tier{newbie}})
	})
	app.mu.RLock()
	for _, id := range []string{id, early} {
		if tier := app.tierOfLocked(app.users.Get(id)).Tier; tier != newbie {
			t.Errorf("the account %s came back as %q", id, tier)
		}
	}
	app.mu.RUnlock()
	if joined := roomIDs(t, listRooms(t, dialTestClient(t, httpServer), map[string]any{})["joined"]); !slices.Equal(joined, []string{defaultRoomID}) {
		t.Errorf("a guest whose default room is private joined %v", joined)
	}
	stop()
	// One that no longer declares it keeps the account out, with no tier
	// and nothing it may do, until its SignIn gives it one it declares, as
	// it does one of them here; and it says so.
	var logged bytes.Buffer
	policy := newTestPolicy(Tiers{})
	policy.signIn[early] = answer{tier: MemberTier()}
	app, _, _ = startWith(t, kept, t.TempDir(), func(config *Config) {
		config.Access = policy
		config.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	})
	app.mu.RLock()
	u := app.users.Get(id)
	if tier := app.tierOfLocked(u).Tier; tier != (Tier{}) || userViewOf(u).Tier != (Tier{}) || app.admittedLocked(u) || app.permitsLocked(u, CapWrite) ||
		!strings.Contains(logged.String(), "tier=newbie accounts=1") {
		t.Errorf("an account of a tier no longer declared is %q, admitted %t; logged %s", tier, app.admittedLocked(u), &logged)
	}
	if u := app.users.Get(early); u.Tier != "" || app.tierOfLocked(u).Tier != MemberTier() || !app.admittedLocked(u) {
		t.Errorf("an account the policy places is %q (%q)", app.tierOfLocked(u).Tier, u.Tier)
	}
	app.mu.RUnlock()
	// SetTier places it too, from the zero Tier.
	if err := policy.core.SetTier(ctx, id, MemberTier(), MemberTier()); !errors.Is(err, ErrTierChanged) {
		t.Errorf("SetTier from the members' tier: %v", err)
	}
	if err := policy.core.SetTier(ctx, id, Tier{}, MemberTier()); err != nil {
		t.Fatal(err)
	}
	app.mu.RLock()
	defer app.mu.RUnlock()
	if u := app.users.Get(id); app.tierOfLocked(u).Tier != MemberTier() || !app.admittedLocked(u) {
		t.Errorf("an account SetTier places is %q", app.tierOfLocked(u).Tier)
	}
}
