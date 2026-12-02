package aprond

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/store"
)

// DefaultAccess grants each tier the actions everyone has, and each role
// what it adds, as the server did before policies; a user with no tier
// stored is a guest or a member, and a tier the table does not list grants
// nothing but its roles'.
func TestDefaultAccessCapabilities(t *testing.T) {
	var d DefaultAccess
	guest, member := newUserState("guest_1", "Ada"), newUserState("ada", "Ada")
	member.Identities = map[string]string{"email": "ada@example.com"}
	admin, moderator, bot := newUserState("root", "Root"), newUserState("mod", "Mod"), newUserState("bot", "Bot")
	admin.roles, moderator.roles, bot.roles = []string{RoleAdmin}, []string{RoleModerator}, []string{RoleBot}
	for _, u := range []*userState{admin, moderator, bot} {
		u.Identities = map[string]string{"email": u.id + "@example.com"}
	}
	if d.Tier(AccessUser{guest}) != TierGuest || d.Tier(AccessUser{member}) != TierMember || d.Tier(AccessUser{}) != TierGuest {
		t.Fatal("the derived tiers are wrong")
	}
	everyone := []Capability{CapWrite, CapCreateRoom, CapCreateThread, CapEditRoom, CapAddMembers, CapAvatar, CapPush, CapEmoji}
	for _, u := range []*userState{guest, member, admin, moderator, bot} {
		for _, c := range everyone {
			if !d.May(AccessUser{u}, c, AccessRoom{}) {
				t.Errorf("%s may not %s", u.id, c)
			}
		}
	}
	for c, holders := range map[Capability][]*userState{
		CapRemoveMembers:  {admin, moderator},
		CapServerProfile:  {admin},
		CapManageEmoji:    {admin},
		CapManageWebhooks: {admin},
		CapWebhooks:       {bot},
	} {
		for _, u := range []*userState{guest, member, admin, moderator, bot} {
			if got, want := d.May(AccessUser{u}, c, AccessRoom{}), slices.Contains(holders, u); got != want {
				t.Errorf("%s may %s: %v, want %v", u.id, c, got, want)
			}
		}
	}
	// A tier of the policy's own, which the table does not list, grants
	// nothing but its roles'.
	admin.Tier, member.Tier = "waiting", "waiting"
	if d.May(AccessUser{member}, CapWrite, AccessRoom{}) || !d.May(AccessUser{admin}, CapRemoveMembers, AccessRoom{}) || d.May(AccessUser{admin}, CapWrite, AccessRoom{}) {
		t.Fatal("an unlisted tier grants more than its roles")
	}
	tiers := DefaultTiers()
	tiers["waiting"] = []Capability{CapWrite}
	d.Tiers = tiers
	if !d.May(AccessUser{member}, CapWrite, AccessRoom{}) || d.May(AccessUser{member}, CapAvatar, AccessRoom{}) {
		t.Fatal("an added tier's capabilities are not granted")
	}
	if !slices.Equal(DefaultTiers()[TierGuest], everyone) {
		t.Fatal("DefaultTiers shares the map it returned")
	}

	// A DefaultAccess, as a value or a pointer, is the server's default:
	// it asks nothing of rooms.
	for _, policy := range []AccessPolicy{nil, DefaultAccess{}, &DefaultAccess{Tiers: tiers}} {
		config := DefaultConfig()
		config.Access = policy
		app, _ := newTestServer(t, config)
		if !app.access.plain {
			t.Fatalf("%T is not taken as DefaultAccess", policy)
		}
	}
}

// testPolicy is an access policy for the tests: DefaultAccess, but rooms
// hidden from some users, and tiers of its own.
type testPolicy struct {
	DefaultAccess
	core *AccessCore
	mu   sync.Mutex
	// hidden are the rooms hidden from each user_id, and from everyone
	// under "".
	hidden map[string]map[string]bool
	// tier is the tier Admit gives an invited account.
	tier string
}

func newTestPolicy() *testPolicy {
	tiers := DefaultTiers()
	tiers["quiet"] = []Capability{CapWrite}
	return &testPolicy{DefaultAccess: DefaultAccess{Tiers: tiers}, hidden: make(map[string]map[string]bool)}
}

func (p *testPolicy) Bind(core *AccessCore) { p.core = core }

func (p *testPolicy) Visible(u AccessUser, r AccessRoom) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.hidden[""][r.ID()] && !p.hidden[u.ID()][r.ID()]
}

func (p *testPolicy) Admit(n Newcomer) (string, error) {
	if n.Invited {
		return p.tier, nil
	}
	return "", nil
}

// hide hides a room from a user, "" for everyone, or with hide false
// shows it again; the caller tells the server with Changed.
func (p *testPolicy) hide(userID, roomID string, hide bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hidden[userID] == nil {
		p.hidden[userID] = make(map[string]bool)
	}
	p.hidden[userID][roomID] = hide
}

// A policy that hides a room from a user, and says so with Changed, takes
// the user out of it, which room_update left tells; the room is then
// unknown to the user's requests, and room_list lists in full for a
// latest_log_id from before. Showing it again shows the threads of the
// user's rooms, and room_list lists it again.
func TestAccessPolicyHidesARoom(t *testing.T) {
	policy := newTestPolicy()
	config := DefaultConfig()
	config.Access = policy
	app, httpServer := newTestServer(t, config)
	c := dialTestClient(t, httpServer)
	other, _ := saveRoom(t, c, "other", map[string]any{"title": "Other"})
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": defaultRoomID, "description": "Side talk"})
	inOther, _ := save(t, c, "in-other", map[string]any{"room_id": other, "body": map[string]any{"text": "in other"}})
	listed := listRooms(t, c, map[string]any{})
	var since string
	for _, room := range listed["joined"].([]any) {
		since = max(since, room.(map[string]any)["latest_log_id"].(string))
	}

	policy.hide(c.userID, other, true)
	policy.core.Changed(c.userID)
	expectLeft(t, c, other, c.userID)
	// Changed cannot tell which threads u saw before, so it shows again
	// those it sees now, which a client takes as it takes any new thread.
	if record := roomUpdated(t, c, "updated"); record["room_id"] != thread {
		t.Fatalf("updated %#v, want the thread %s", record, thread)
	}
	c.expectQuiet(t)
	c.expectError(t, "history", "history", map[string]any{"room_id": other}, CodeInvalidParams)
	c.expectError(t, "room_join", "join", map[string]any{"room_id": other}, CodeInvalidParams)
	c.expectError(t, "message", "reply", map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inOther}}, CodeInvalidParams)
	listed = listRooms(t, c, map[string]any{"latest_log_id": since})
	if _, ok := listed["left"]; ok || slices.Contains(roomIDs(t, listed["not_joined"]), other) || !slices.Contains(roomIDs(t, listed["joined"]), defaultRoomID) {
		t.Fatalf("listed since %s once the room was hidden: %#v", since, listed)
	}
	app.mu.RLock()
	seen := app.visibleLocked(app.users.Get(c.userID), app.rooms.Get(other))
	app.mu.RUnlock()
	if seen {
		t.Fatal("the room is visible")
	}

	policy.hide(c.userID, other, false)
	policy.core.Changed(c.userID)
	if record := roomUpdated(t, c, "updated"); record["room_id"] != thread {
		t.Fatalf("updated %#v, want the thread %s", record, thread)
	}
	c.expectQuiet(t)
	if listed := listRooms(t, c, map[string]any{}); !slices.Contains(roomIDs(t, listed["not_joined"]), other) {
		t.Fatalf("listed once the room is shown: %#v", listed)
	}
	joinRoom(t, c, other)
}

// A reply or a move may not show a room to someone the policy hides it
// from: a reply in general, which everyone sees, may not quote a message of
// a room that the policy hides from one user, nor may a message move there.
func TestAccessPolicyRevealsNoRoom(t *testing.T) {
	policy := newTestPolicy()
	config := DefaultConfig()
	config.Access = policy
	_, httpServer := newTestServer(t, config)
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
	policy.hide(b.userID, staff, true)
	policy.core.Changed(b.userID)
	a.expectError(t, "message", "reply-hidden", map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inStaff}}, CodeDenied)
	a.expectError(t, "message", "move", map[string]any{"message_id": inGeneral, "room_id": staff, "body": map[string]any{"text": "hello"}}, CodeDenied)
	// A reply the other way shows nothing b cannot see.
	save(t, a, "reply-in-staff", map[string]any{"room_id": staff, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": inGeneral}})
}

// SetTier changes what a user may do as soon as it returns: a tier without
// a capability refuses it, and the tier is kept with the user; "" gives the
// policy's default back. A tier that Admit gives an invited account is
// stored with it, and outlives a restart.
func TestSetTier(t *testing.T) {
	policy := newTestPolicy()
	kept := store.NewMemory()
	app, httpServer, stop := startWith(t, kept, t.TempDir(), func(config *Config) { config.Access = policy })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	saveRoom(t, c, "before", map[string]any{"title": "Before"})

	if err := policy.core.SetTier(ctx, c.userID, "quiet"); err != nil {
		t.Fatal(err)
	}
	c.expectQuiet(t)
	c.expectError(t, "room_set", "room", map[string]any{"title": "Mine"}, CodeDenied)
	c.expectError(t, "room_set", "thread", map[string]any{"parent_room_id": defaultRoomID}, CodeDenied)
	c.expectError(t, "room_set", "edit", map[string]any{"room_id": defaultRoomID, "title": "Mine"}, CodeDenied)
	c.expectError(t, "me", "avatar", map[string]any{"avatar": "https://example.com/a.png"}, CodeDenied)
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
	if err := policy.core.SetTier(ctx, c.userID, ""); err != nil {
		t.Fatal(err)
	}
	saveRoom(t, c, "after", map[string]any{"title": "Mine"})
	if err := policy.core.SetTier(ctx, "nobody", "quiet"); err == nil {
		t.Fatal("SetTier of no user succeeded")
	}

	policy.tier = "quiet"
	id, _, err := app.member(ctx, InvitationOptions{}, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	stop()
	restored, _, _ := startWith(t, kept, t.TempDir(), func(config *Config) { config.Access = newTestPolicy() })
	restored.mu.RLock()
	tier = restored.users.Get(id).Tier
	restored.mu.RUnlock()
	if tier != "quiet" {
		t.Fatalf("the invited account's tier after a restart: %q", tier)
	}
}
