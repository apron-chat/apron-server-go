package aprond

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/internal/oauthtest"
	"github.com/apron-chat/apron-server-go/store"
)

// The default tiers grant guests and members the actions everyone has, and
// each role what it adds, as the server did before tiers; a user with no
// tier stored, or one no tier defines, is a guest or a member; and with
// them the server keeps no view, no home, and hides no room from links.
// Config.Tiers and Config.RoleCapabilities replace what they define, and
// may name no capability the server does not check; and every guest shows
// the role guest, which nothing grants, whatever its tier.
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
	if app.tierOfLocked(guest).name != TierGuest || app.tierOfLocked(member).name != TierMember || app.tierOfLocked(nil).name != TierGuest {
		t.Error("the default tiers are wrong")
	}
	if len(app.access.limited) > 0 || len(app.access.homes) > 0 || app.access.unshared != nil {
		t.Error("the default tiers limit a view")
	}
	everyone := []Capability{CapWrite, CapCreateRoom, CapCreateThread, CapEditRoom, CapAddMembers, CapAvatar, CapPush, CapEmoji}
	for _, u := range all {
		app.accessLocked(u)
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
	// A tier that no tier defines, such as one a policy stored, is read as
	// none: a member's, then, and the roles' on top.
	admin.Tier, member.Tier = "waiting", "waiting"
	app.refreshCapsLocked(admin)
	app.refreshCapsLocked(member)
	if app.tierOfLocked(member).name != TierMember || !app.permitsLocked(member, CapWrite) || !app.permitsLocked(admin, CapRemoveMembers) {
		t.Error("an undefined tier is not read as none")
	}
	app.unlock()
	if !slices.Equal(DefaultTiers()[TierGuest].Capabilities, everyone) {
		t.Fatal("DefaultTiers shares what it returned")
	}

	config := DefaultConfig()
	// A guest tier without Shows: its guests show guest all the same.
	config.Tiers = map[string]Tier{TierGuest: {Capabilities: []Capability{CapWrite}}}
	config.RoleCapabilities = map[string][]Capability{"Moderator": {CapRemoveMembers, CapServerProfile}}
	app, _ = newTestServer(t, config)
	app.mu.Lock()
	guest.Tier, member.Tier = "", ""
	for _, u := range all {
		app.refreshCapsLocked(u)
		app.refreshShownLocked(u)
	}
	if !app.permitsLocked(guest, CapWrite) || app.permitsLocked(guest, CapAvatar) || !app.permitsLocked(member, CapAvatar) {
		t.Error("Config.Tiers did not replace the guest tier alone")
	}
	if !app.permitsLocked(moderator, CapServerProfile) || app.permitsLocked(moderator, CapManageRooms) || !app.permitsLocked(admin, CapServerProfile) {
		t.Error("Config.RoleCapabilities did not replace the moderator's alone")
	}
	if !app.reservedLocked(RoleGuest) || !slices.Equal(guest.shownRoles(), []string{RoleGuest}) || len(member.shownRoles()) != 0 {
		t.Errorf("guest is grantable %v, or shown as %v of a guest and %v of a member", !app.reservedLocked(RoleGuest), guest.shownRoles(), member.shownRoles())
	}
	// An account in a tier that shows guest is not shown with it.
	app.access.tiers["odd"], _ = newTierState("odd", Tier{Shows: []string{RoleGuest, "odd"}})
	member.Tier = "odd"
	app.refreshShownLocked(member)
	if !slices.Equal(member.shownRoles(), []string{"odd"}) {
		t.Errorf("an account in a tier that shows guest shows %v", member.shownRoles())
	}
	app.unlock()

	for name, bad := range map[string]Config{
		"home":       {Tiers: map[string]Tier{"lost": {Home: "not a room_id"}}},
		"capability": {Tiers: map[string]Tier{"sings": {Capabilities: []Capability{"sing"}}}},
		"role":       {RoleCapabilities: map[string][]Capability{"choir": {"sing"}}},
		"guest":      {Roles: map[string][]string{RoleGuest: {"ada@example.com"}}},
	} {
		config := DefaultConfig()
		config.Tiers, config.RoleCapabilities, config.Roles = bad.Tiers, bad.RoleCapabilities, bad.Roles
		if server, err := Open(config); err == nil {
			_ = server.Shutdown(context.Background())
			t.Errorf("Open took a bad %s", name)
		}
	}
}

// Host.Public answers as main did while the extensions start (Init): the
// tiers and the access policy decide it from the start.
func TestPublicInInit(t *testing.T) {
	var during bool
	var host *Host
	config := extensionConfig(testExtension{"p", func(r *Registrar) error {
		host = r.Host
		during = r.Host.Public(defaultRoomID)
		return nil
	}})
	newTestServer(t, config)
	if after := host.Public(defaultRoomID); !during || !after {
		t.Errorf("Host.Public(general) in Init %v, after %v", during, after)
	}
}

// testPolicy is an access policy for the tests, which admits everyone the
// server admits, with tiers it is told to give.
type testPolicy struct {
	core *AccessCore
	mu   sync.Mutex
	// guest is the tier of a new guest, invited of an invited account.
	guest, invited string
	// signIn is what an account that exists, by user_id, gets as it signs
	// in: a tier, or with refuse, a refusal.
	signIn map[string]string
	refuse map[string]error
}

func newTestPolicy() *testPolicy {
	return &testPolicy{signIn: make(map[string]string), refuse: make(map[string]error)}
}

func (p *testPolicy) Bind(core *AccessCore) { p.core = core }

func (p *testPolicy) Admit(e Entrant) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case e.Account != nil:
		return p.signIn[e.Account.ID], p.refuse[e.Account.ID]
	case e.Guest:
		return p.guest, nil
	case e.Invited:
		return p.invited, nil
	}
	return "", nil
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

// sinceNow is the latest latest_log_id of the rooms c lists, for a
// room_list that lists what changed since.
func sinceNow(t *testing.T, c *testClient) string {
	t.Helper()
	var since string
	for _, room := range listRooms(t, c, map[string]any{})["joined"].([]any) {
		since = max(since, room.(map[string]any)["latest_log_id"].(string))
	}
	return since
}

// A tier defined again (AccessCore.DefineTier) applies to its users as soon
// as it returns: a room it hides takes them out of it, which room_update
// left tells; the room is then unknown to their requests, and room_list
// lists in full for a latest_log_id from before. Showing it again lists it
// again, and lets them join it.
func TestDefineTierHidesARoom(t *testing.T) {
	policy := newTestPolicy()
	config := DefaultConfig()
	config.Access = policy
	app, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	other, _ := saveRoom(t, c, "other", map[string]any{"title": "Other"})
	saveRoom(t, c, "thread", map[string]any{"parent_room_id": defaultRoomID, "description": "Side talk"})
	inOther, _ := save(t, c, "in-other", map[string]any{"room_id": other, "body": map[string]any{"text": "in other"}})
	since := sinceNow(t, c)

	guests := DefaultTiers()[TierGuest]
	guests.Hidden = []string{other}
	if err := policy.core.DefineTier(ctx, TierGuest, guests); err != nil {
		t.Fatal(err)
	}
	expectLeft(t, c, other, c.userID)
	c.expectQuiet(t)
	c.expectError(t, "history", "history", map[string]any{"room_id": other}, CodeInvalidParams)
	c.expectError(t, "room_join", "join", map[string]any{"room_id": other}, CodeInvalidParams)
	c.expectError(t, "message", "reply", map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inOther}}, CodeInvalidParams)
	listed := listRooms(t, c, map[string]any{"latest_log_id": since})
	if _, ok := listed["left"]; ok || slices.Contains(roomIDs(t, listed["not_joined"]), other) || !slices.Contains(roomIDs(t, listed["joined"]), defaultRoomID) {
		t.Fatalf("listed since %s once the room was hidden: %#v", since, listed)
	}
	app.mu.RLock()
	seen := app.rooms.Get(other).VisibleTo(app.users.Get(c.userID))
	app.mu.RUnlock()
	if seen {
		t.Fatal("the room is visible")
	}

	if err := policy.core.DefineTier(ctx, TierGuest, DefaultTiers()[TierGuest]); err != nil {
		t.Fatal(err)
	}
	c.expectQuiet(t)
	if listed := listRooms(t, c, map[string]any{}); !slices.Contains(roomIDs(t, listed["not_joined"]), other) {
		t.Fatalf("listed once the room is shown: %#v", listed)
	}
	joinRoom(t, c, other)
}

// A reply or a move may not show a room to someone whose tier hides it: a
// reply in general, which everyone sees, may not quote a message of a room
// that one user's tier hides, nor may a message move there.
func TestTierRevealsNoRoom(t *testing.T) {
	policy := newTestPolicy()
	config := DefaultConfig()
	config.Access = policy
	_, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := dialTestClient(t, httpServer)
	b := dialTestClient(t, httpServer)
	expectMembership(t, a, defaultRoomID, b.userID, true)
	staff, _ := saveRoom(t, a, "staff", map[string]any{"title": "Staff"})
	inStaff, _ := save(t, a, "in-staff", map[string]any{"room_id": staff, "body": map[string]any{"text": "staff only"}})
	inGeneral, _ := save(t, a, "in-general", map[string]any{"body": map[string]any{"text": "hello"}})
	b.drain(t)

	// While b sees both, the reply quotes.
	save(t, a, "reply", map[string]any{"body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inStaff}})
	b.drain(t)
	outside := DefaultTiers()[TierGuest]
	outside.Hidden = []string{staff}
	if err := policy.core.DefineTier(ctx, "outside", outside); err != nil {
		t.Fatal(err)
	}
	if err := policy.core.SetTier(ctx, b.userID, TierGuest, "outside"); err != nil {
		t.Fatal(err)
	}
	a.expectError(t, "message", "reply-hidden", map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inStaff}}, CodeDenied)
	a.expectError(t, "message", "move", map[string]any{"message_id": inGeneral, "room_id": staff, "body": map[string]any{"text": "hello"}}, CodeDenied)
	// A reply the other way shows nothing b cannot see.
	save(t, a, "reply-in-staff", map[string]any{"room_id": staff, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inGeneral}})
}

// A JoinedOnly tier's users see the rooms they are in alone: they join
// nowhere as they arrive, and none themselves, an unjoined room answering
// as an unknown one; the server (Host.Join) or another user adds them; and
// a room they leave is gone from what they see.
func TestJoinedOnlyTier(t *testing.T) {
	policy := newTestPolicy()
	policy.guest = "closed"
	var host *Host
	config := extensionConfig(testExtension{"joiner", func(r *Registrar) error {
		host = r.Host
		return nil
	}})
	config.Access = policy
	config.Tiers = map[string]Tier{"closed": {Capabilities: []Capability{CapWrite}, JoinedOnly: true}}
	app, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, token, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ada := signedIn(t, httpServer, id, token)
	side, _ := saveRoom(t, ada, "side", map[string]any{"title": "Side"})

	c, _ := dialRaw(t, httpServer)
	before, result := c.request(t, "auth", "auth", map[string]any{"scheme": "guest"})
	c.userID = result["you"].(map[string]any)["user_id"].(string)
	if len(before) != 0 {
		t.Fatalf("frames before the auth result: %#v", before)
	}
	c.drain(t)
	if listed := listRooms(t, c, map[string]any{}); len(listed["joined"].([]any)) != 0 || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("a closed guest lists %#v", listed)
	}
	c.expectError(t, "room_join", "join", map[string]any{"room_id": side}, CodeInvalidParams)
	c.expectError(t, "history", "history", map[string]any{"room_id": defaultRoomID}, CodeInvalidParams)

	if err := host.Join(ctx, c.userID, side); err != nil {
		t.Fatal(err)
	}
	if record := joinedRecord(t, c.read(t), c.userID); record["room_id"] != side {
		t.Fatalf("joined %#v", record)
	}
	save(t, c, "hello", map[string]any{"room_id": side, "body": map[string]any{"text": "hello"}})
	ada.drain(t)
	ada.request(t, "room_join", "add", map[string]any{"room_id": defaultRoomID, "user_id": c.userID})
	if record := joinedRecord(t, c.read(t), c.userID); record["room_id"] != defaultRoomID {
		t.Fatalf("joined %#v", record)
	}
	c.drain(t)
	if listed := listRooms(t, c, map[string]any{}); !slices.Equal(slices.Sorted(slices.Values(roomIDs(t, listed["joined"]))), slices.Sorted(slices.Values([]string{side, defaultRoomID}))) || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("a closed guest in two rooms lists %#v", listed)
	}

	leaveRoom(t, c, side)
	c.expectError(t, "room_join", "rejoin", map[string]any{"room_id": side}, CodeInvalidParams)
	c.expectError(t, "history", "left", map[string]any{"room_id": side}, CodeInvalidParams)
	if listed := listRooms(t, c, map[string]any{}); !slices.Equal(roomIDs(t, listed["joined"]), []string{defaultRoomID}) || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("a closed guest that left lists %#v", listed)
	}
}

// SetTier changes what a user may do as soon as it returns: a tier without
// a capability refuses it, with the tier's Refusal, and the tier is kept
// with the user; "" gives the default back. A tier that Admit gives an
// invited account, or SetTier an account, is stored with it, and outlives
// a restart.
func TestSetTier(t *testing.T) {
	policy := newTestPolicy()
	kept := store.NewMemory()
	tiers := map[string]Tier{"quiet": {Capabilities: []Capability{CapWrite}, Refusal: "Hush: you may not do that here"}}
	app, httpServer, stop := startWith(t, kept, t.TempDir(), func(config *Config) {
		config.Access = policy
		config.Tiers = tiers
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	saveRoom(t, c, "before", map[string]any{"title": "Before"})

	if err := policy.core.SetTier(ctx, c.userID, TierGuest, "quiet"); err != nil {
		t.Fatal(err)
	}
	// A guest shows guest whatever its tier: nothing changed to tell.
	c.expectQuiet(t)
	for name, request := range map[string]struct {
		method string
		params map[string]any
	}{
		"room":   {"room_set", map[string]any{"title": "Mine"}},
		"thread": {"room_set", map[string]any{"parent_room_id": defaultRoomID}},
		"edit":   {"room_set", map[string]any{"room_id": defaultRoomID, "title": "Mine"}},
		"avatar": {"me", map[string]any{"avatar": "https://example.com/a.png"}},
	} {
		frame := c.call(t, request.method, name, request.params)
		failure, _ := frame["error"].(map[string]any)
		if errorCode(frame) != CodeDenied || failure["message"] != "Hush: you may not do that here" {
			t.Errorf("%s: %#v, want the tier's refusal", name, frame)
		}
	}
	if _, reply := runCommand(t, c, "/emoji remove :x:"); reply["error"] == nil {
		t.Fatalf("/emoji remove: %#v", reply)
	}
	// It still may write.
	save(t, c, "post", map[string]any{"body": map[string]any{"text": "still here"}})
	app.mu.RLock()
	tier := app.users.Get(c.userID).Tier
	app.mu.RUnlock()
	if tier != "quiet" {
		t.Fatalf("tier %q", tier)
	}
	// A SetTier that expected another tier changes nothing.
	if err := policy.core.SetTier(ctx, c.userID, TierGuest, ""); !errors.Is(err, ErrTierChanged) {
		t.Fatalf("SetTier from a tier the user does not have: %v", err)
	}
	if err := policy.core.SetTier(ctx, c.userID, "quiet", ""); err != nil {
		t.Fatal(err)
	}
	c.expectQuiet(t)
	saveRoom(t, c, "after", map[string]any{"title": "Mine"})
	if err := policy.core.SetTier(ctx, "nobody", TierGuest, "quiet"); !errors.Is(err, ErrNoSuchUser) {
		t.Fatalf("SetTier of no user: %v", err)
	}

	policy.invited = "quiet"
	invited, _, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	policy.invited = ""
	set, _, err := app.member(ctx, InvitationOptions{}, "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.core.SetTier(ctx, set, TierMember, "quiet"); err != nil {
		t.Fatal(err)
	}
	stop()
	restored, _, _ := startWith(t, kept, t.TempDir(), func(config *Config) {
		config.Access = newTestPolicy()
		config.Tiers = tiers
	})
	restored.mu.RLock()
	defer restored.mu.RUnlock()
	for _, id := range []string{invited, set} {
		u := restored.users.Get(id)
		if u.Tier != "quiet" || restored.permitsLocked(u, CapAvatar) {
			t.Errorf("%s after a restart: tier %q", id, u.Tier)
		}
	}
}

// An account that exists is asked about as it signs in (Entrant.Account):
// the policy's refusal keeps it out, with its text, and a tier it gives is
// stored with it.
func TestAdmitOnSignIn(t *testing.T) {
	policy := newTestPolicy()
	config := DefaultConfig()
	config.Access = policy
	config.Tiers = map[string]Tier{"quiet": {Capabilities: []Capability{CapWrite}}}
	app, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, token, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}

	policy.mu.Lock()
	policy.refuse[id] = errors.New("Not today")
	policy.mu.Unlock()
	c, _ := dialRaw(t, httpServer)
	frame := c.call(t, "auth", "refused", map[string]any{"scheme": "token", "token": token})
	if failure, _ := frame["error"].(map[string]any); errorCode(frame) != CodeDenied || failure["message"] != "Not today" {
		t.Fatalf("a refused sign-in: %#v", frame)
	}

	policy.mu.Lock()
	delete(policy.refuse, id)
	policy.signIn[id] = "quiet"
	policy.mu.Unlock()
	signedIn(t, httpServer, id, token)
	app.mu.RLock()
	u := app.users.Get(id)
	tier, avatar := u.Tier, app.permitsLocked(u, CapAvatar)
	app.mu.RUnlock()
	if tier != "quiet" || avatar {
		t.Fatalf("signed in with tier %q", tier)
	}
	// "" keeps the tier it has.
	policy.mu.Lock()
	policy.signIn[id] = ""
	policy.mu.Unlock()
	signedIn(t, httpServer, id, token)
	app.mu.RLock()
	tier = app.users.Get(id).Tier
	app.mu.RUnlock()
	if tier != "quiet" {
		t.Fatalf("signed in again with tier %q", tier)
	}
}

// Host.Join joins any user to a room it sees, as its room_join would, and
// refuses a room it does not.
func TestHostJoin(t *testing.T) {
	var host *Host
	_, httpServer := newTestServer(t, extensionConfig(testExtension{"joiner", func(r *Registrar) error {
		host = r.Host
		return nil
	}}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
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
	core *AccessCore
	host *Host
	bot  *Bot
}

const tierVisitor = "visitor"

func (p *visitorPolicy) Bind(core *AccessCore) {
	p.core = core
	if err := core.DefineTier(context.Background(), tierVisitor, Tier{Capabilities: []Capability{CapWrite}, JoinedOnly: true}); err != nil {
		panic(err)
	}
}

func (p *visitorPolicy) Admit(e Entrant) (string, error) {
	switch {
	case e.Guest:
		return tierVisitor, nil
	case e.From != nil && e.From.Tier == tierVisitor:
		// A visitor's sign-up keeps it a visitor: the guest becomes the
		// account in place, in its thread.
		return tierVisitor, nil
	}
	return "", nil
}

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
// cannot see.
func TestVisitorThread(t *testing.T) {
	policy := &visitorPolicy{}
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Extensions = []Extension{testExtension{"support", func(r *Registrar) error {
			policy.host = r.Host
			var err error
			policy.bot, err = r.Bot("support", BotOptions{Name: "Support"})
			return err
		}}}
		config.Access = policy
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inGeneral, err := policy.bot.Post(ctx, defaultRoomID, "staff only")
	if err != nil {
		t.Fatal(err)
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
	if tier != tierVisitor || !isAccount {
		t.Fatalf("the visitor's account has tier %q, is an account %v", tier, isAccount)
	}
}

// officeHours is a policy that keeps members out of the office after
// hours, by defining their tier again.
type officeHours struct {
	core   *AccessCore
	office string
}

func (p *officeHours) Bind(core *AccessCore)         { p.core = core }
func (p *officeHours) Admit(Entrant) (string, error) { return "", nil }

// close hides the office from members, and open shows it again.
func (p *officeHours) close(ctx context.Context) error {
	members := DefaultTiers()[TierMember]
	members.Hidden = []string{p.office}
	return p.core.DefineTier(ctx, TierMember, members)
}

func (p *officeHours) open(ctx context.Context) error {
	return p.core.DefineTier(ctx, TierMember, DefaultTiers()[TierMember])
}

// A policy may keep members out of a room after hours, as a 9-to-5 office
// does: closing it takes every member out, which room_update left tells,
// and room_list lists in full for a latest_log_id from before; guests,
// whose tier is not changed, stay; and opening it again lists it again.
func TestOfficeHours(t *testing.T) {
	policy := &officeHours{}
	config := DefaultConfig()
	config.Access = policy
	app, httpServer := newTestServer(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var members []*testClient
	for _, address := range []string{"ada@example.com", "bob@example.com"} {
		id, token, err := app.member(ctx, InvitationOptions{}, address)
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, signedIn(t, httpServer, id, token))
	}
	ada, bob := members[0], members[1]
	ada.drain(t)
	policy.office, _ = saveRoom(t, ada, "office", map[string]any{"title": "Office"})
	joinRoom(t, bob, policy.office)
	guest := dialTestClient(t, httpServer)
	joinRoom(t, guest, policy.office)
	for _, c := range members {
		c.drain(t)
	}
	sinces := []string{sinceNow(t, ada), sinceNow(t, bob)}

	if err := policy.close(ctx); err != nil {
		t.Fatal(err)
	}
	for i, c := range members {
		var left bool
		for _, frame := range c.drain(t) {
			if frame["method"] == "room_update" {
				if params := notificationParams(t, frame, "room_update"); params["left"] != nil {
					checkLeft(t, frame, policy.office, c.userID)
					left = true
				}
			}
		}
		if !left {
			t.Fatalf("%s was not told it left the office", c.userID)
		}
		listed := listRooms(t, c, map[string]any{"latest_log_id": sinces[i]})
		if _, ok := listed["left"]; ok || slices.Contains(roomIDs(t, listed["not_joined"]), policy.office) || slices.Contains(roomIDs(t, listed["joined"]), policy.office) || !slices.Contains(roomIDs(t, listed["joined"]), defaultRoomID) {
			t.Fatalf("%s listed after hours: %#v", c.userID, listed)
		}
		c.expectError(t, "room_join", "after-hours", map[string]any{"room_id": policy.office}, CodeInvalidParams)
	}
	guest.drain(t)
	if listed := listRooms(t, guest, map[string]any{}); !slices.Contains(roomIDs(t, listed["joined"]), policy.office) {
		t.Fatalf("the guest left the office: %#v", listed)
	}

	if err := policy.open(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range members {
		c.drain(t)
		if listed := listRooms(t, c, map[string]any{}); !slices.Contains(roomIDs(t, listed["not_joined"]), policy.office) {
			t.Fatalf("%s listed in office hours: %#v", c.userID, listed)
		}
		joinRoom(t, c, policy.office)
	}
}

// rolePolicy holds back new accounts in a tier of their own, quiet, and
// lets in a moderator as a member, as lobby mode does a waiting account.
type rolePolicy struct{}

func (rolePolicy) Bind(*AccessCore) {}

func (rolePolicy) Admit(e Entrant) (string, error) {
	switch {
	case e.Account != nil && e.Account.HasRole(RoleModerator):
		return TierMember, nil
	case e.Account == nil && !e.Guest:
		return "quiet", nil
	}
	return "", nil
}

// An account whose roles change while it is signed in, as by an identity
// it adds, takes the tier the policy gives it with them at once, not at
// its next sign-in: its connection may do what the tier lets it as soon
// as the result arrives.
func TestReadmitOnRoleChange(t *testing.T) {
	identity := &Identity{Subject: "idp:9", Roles: []string{RoleModerator}}
	config := extensionConfig(ssoExtension(identity))
	mailbox := make(testMailbox, 4)
	config.EmailSender = mailbox
	config.Access = rolePolicy{}
	config.Tiers = map[string]Tier{"quiet": {Capabilities: []Capability{CapWrite}, Shows: []string{"quiet"}}}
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
	tier := app.users.Get(c.userID).tierName
	app.mu.RUnlock()
	if tier != TierMember {
		t.Fatalf("tier %q", tier)
	}
}
