package aprond

import (
	"bytes"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/store"
)

const flagAvatar = "https://example.com/flag.png"

// signInAdmin signs c in as the account of ada@example.com, which the
// tests' configurations make an admin.
func signInAdmin(t *testing.T, c *testClient, mailbox testMailbox) {
	t.Helper()
	propose(t, c, "ada@example.com")
	signInByEmail(t, c, mailbox.receive(t).Code, nil)
	c.drain(t)
}

// runServer runs /server with text after it, and embeds when given,
// on c, and returns the frames before its result, then the result.
func runServer(t *testing.T, c *testClient, text string, embeds ...any) ([]map[string]any, map[string]any) {
	t.Helper()
	body := map[string]any{"text": strings.TrimSpace("/server " + text)}
	if len(embeds) > 0 {
		body["embeds"] = embeds
	}
	return c.request(t, "command", c.nextID("server"), map[string]any{"body": body})
}

// profileChange runs /server with text on admin, which must send admin a
// server frame and then a ~private notice before its result, and every
// other client the same server frame. It returns the frame's params and the
// notice's text.
func profileChange(t *testing.T, admin *testClient, others []*testClient, text string) (map[string]any, string) {
	t.Helper()
	before, result := runServer(t, admin, text)
	if len(result) != 0 || len(before) != 2 {
		t.Fatalf("/server %s: %#v before %#v", text, before, result)
	}
	params := notificationParams(t, before[0], "server")
	notice := privateNoticeText(t, before[1])
	for _, c := range others {
		if got := c.notification(t, "server"); fmt.Sprint(got) != fmt.Sprint(params) {
			t.Fatalf("/server %s sent %#v, and %#v to its sender", text, got, params)
		}
	}
	return params, notice
}

// privateNoticeText requires a frame to be a ~private notice and returns its
// text.
func privateNoticeText(t *testing.T, frame map[string]any) string {
	t.Helper()
	params := notificationParams(t, frame, "message")
	if params["from"].(map[string]any)["user_id"] != privateNoticeID {
		t.Fatalf("not a private notice: %#v", frame)
	}
	return params["body"].(map[string]any)["text"].(string)
}

// serverAvatarWriteURL runs /server avatar with one upload embed on c and
// returns its write URL.
func serverAvatarWriteURL(t *testing.T, c *testClient) string {
	t.Helper()
	before, result := runServer(t, c, "avatar", map[string]any{"kind": "upload"})
	if len(before) != 0 {
		t.Fatalf("frames before the /server avatar result: %#v", before)
	}
	return result["embeds"].([]any)[0].(map[string]any)["write_url"].(string)
}

func profileOf(params map[string]any) [3]any {
	return [3]any{params["title"], params["description"], params["avatar"]}
}

// /server shows the server's title, description, and avatar to admins, and
// sets and clears them, overriding the flags; every change sends every
// connection a new server frame.
func TestServerCommand(t *testing.T) {
	dir := t.TempDir()
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.UploadDir = dir
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
		config.Title = "Flag Title"
		config.Description = "From the *flag*"
		config.Avatar = flagAvatar
	})
	watcher, frame := dialRaw(t, httpServer)
	if got, want := profileOf(frame["params"].(map[string]any)), [3]any{"Flag Title", "From the *flag*", flagAvatar}; got != want {
		t.Fatalf("profile from the flags: %v, want %v", got, want)
	}
	guest := dialTestClient(t, httpServer)
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	guest.drain(t)
	others := []*testClient{watcher, guest}

	// Only admins may use it, or see it in /help.
	for i, text := range []string{"", "title Mine", "avatar"} {
		guest.expectError(t, "command", fmt.Sprint("guest-", i), map[string]any{"body": map[string]any{"text": "/server " + text}}, CodeDenied)
	}
	helpOf := func(c *testClient) string {
		before, _ := c.request(t, "command", c.nextID("help"), map[string]any{"body": map[string]any{"text": "/help"}})
		return privateNoticeText(t, before[0])
	}
	if strings.Contains(helpOf(guest), "/server") || !strings.Contains(helpOf(admin), "/server") {
		t.Fatal("/help lists /server for guests, or not for admins")
	}

	// /server alone shows where each value comes from.
	before, _ := runServer(t, admin, "")
	if len(before) != 1 {
		t.Fatalf("/server: %#v", before)
	}
	if notice := privateNoticeText(t, before[0]); !strings.Contains(notice, "**Title** (from `--title`): `Flag Title`") ||
		!strings.Contains(notice, "> From the *flag*") || !strings.Contains(notice, "**Avatar** (from `--avatar`): `"+flagAvatar+"`") {
		t.Fatalf("/server notice: %q", notice)
	}

	// The title is prepared as a display name.
	params, notice := profileChange(t, admin, others, "title   The  ﬁne  Server ")
	if params["title"] != "The fine Server" || !strings.Contains(notice, "**Title** (set with `/server title`): `The fine Server`") {
		t.Fatalf("title set: %#v, %q", params, notice)
	}
	params, _ = profileChange(t, admin, others, "description Talk about *anything*\nall day")
	if params["description"] != "Talk about *anything*\nall day" || params["title"] != "The fine Server" {
		t.Fatalf("description set: %#v", params)
	}

	// Invalid values are refused and change nothing.
	for i, tc := range []struct {
		text string
		code int
	}{
		{"title two\nlines", CodeInvalidParams},
		{"title \u200b\u200b", CodeInvalidParams},
		{"title " + strings.Repeat("x", maxNameRunes+1), CodeTooLarge},
		{"description tab\there", CodeInvalidParams},
		{"description " + strings.Repeat("x", maxServerDescriptionBytes+1), CodeTooLarge},
		{"avatar https://example.com/a.png", CodeInvalidParams},
		{"colour red", CodeInvalidParams},
	} {
		admin.expectError(t, "command", fmt.Sprint("invalid-", i), map[string]any{"body": map[string]any{"text": "/server " + tc.text}}, tc.code)
	}
	admin.expectError(t, "command", "attached", map[string]any{"body": map[string]any{"text": "/server title Pic", "embeds": []any{map[string]any{"kind": "upload"}}}}, CodeInvalidParams)
	admin.expectError(t, "command", "two", map[string]any{"body": map[string]any{"text": "/server avatar", "embeds": []any{map[string]any{"kind": "upload"}, map[string]any{"kind": "upload"}}}}, CodeInvalidParams)
	before, _ = runServer(t, admin, "title The fine Server")
	if len(before) != 1 || !strings.Contains(privateNoticeText(t, before[0]), "unchanged") {
		t.Fatalf("an unchanged title: %#v", before)
	}
	for _, c := range others {
		c.expectQuiet(t)
	}

	// The avatar is an upload, kept apart from message uploads.
	if status, _, _ := httpDo(t, http.MethodPut, serverAvatarWriteURL(t, admin), bytes.NewReader([]byte("plain text")), "text/plain"); status != http.StatusUnsupportedMediaType {
		t.Fatalf("a text avatar: %d", status)
	}
	if status, _, _ := httpDo(t, http.MethodPut, serverAvatarWriteURL(t, admin), bytes.NewReader(testPNG(t)), "image/png"); status != http.StatusCreated {
		t.Fatalf("avatar upload: %d", status)
	}
	params = admin.notification(t, "server")
	for _, c := range others {
		c.notification(t, "server")
	}
	avatar, _ := params["avatar"].(string)
	if !strings.HasPrefix(avatar, httpServer.URL+filePath) {
		t.Fatalf("avatar after the upload: %#v", params)
	}
	if status, _, _ := httpDo(t, http.MethodGet, avatar, nil, ""); status != http.StatusOK {
		t.Fatalf("server avatar: %d", status)
	}
	app.mu.RLock()
	uploadCount := app.embeds.UploadCount()
	app.mu.RUnlock()
	if uploadCount != 0 {
		t.Fatalf("the server avatar is among %d message uploads", uploadCount)
	}

	// A new avatar deletes the one it replaces.
	if status, _, _ := httpDo(t, http.MethodPut, serverAvatarWriteURL(t, admin), bytes.NewReader(testPNG(t)), "image/png"); status != http.StatusCreated {
		t.Fatalf("avatar replacement: %d", status)
	}
	params = admin.notification(t, "server")
	for _, c := range others {
		c.notification(t, "server")
	}
	if params["avatar"] == avatar {
		t.Fatalf("the replacement kept the avatar: %#v", params)
	}
	if status, _, _ := httpDo(t, http.MethodGet, avatar, nil, ""); status != http.StatusNotFound {
		t.Fatalf("the replaced avatar: %d", status)
	}
	avatar = params["avatar"].(string)

	// Clearing falls back to the flags, and deletes the avatar's upload.
	params, notice = profileChange(t, admin, others, "avatar")
	if params["avatar"] != flagAvatar || !strings.Contains(notice, "Cleared the avatar") {
		t.Fatalf("avatar cleared: %#v, %q", params, notice)
	}
	if status, _, _ := httpDo(t, http.MethodGet, avatar, nil, ""); status != http.StatusNotFound {
		t.Fatalf("the cleared avatar: %d", status)
	}
	if files := uploadFiles(t, dir); files != 0 {
		t.Fatalf("upload files after the avatar was cleared: %d", files)
	}
	profileChange(t, admin, others, "title")
	// The form's word matches exactly, as command names do.
	admin.expectError(t, "command", admin.nextID("server"), map[string]any{"body": map[string]any{"text": "/server DESCRIPTION"}}, CodeInvalidParams)
	params, notice = profileChange(t, admin, others, "description")
	if got, want := profileOf(params), [3]any{"Flag Title", "From the *flag*", flagAvatar}; got != want || !strings.Contains(notice, "(from `--description`)") {
		t.Fatalf("profile cleared: %v, want %v; %q", got, want, notice)
	}

	// Without flags, a cleared value is absent.
	_, mailbox, bare := emailTestServer(t, func(config *Config) {
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
	})
	admin, _ = dialRaw(t, bare)
	signInAdmin(t, admin, mailbox)
	if params, _ := profileChange(t, admin, nil, "title Bare"); params["title"] != "Bare" {
		t.Fatalf("title: %#v", params)
	}
	if params, notice := profileChange(t, admin, nil, "title"); profileOf(params) != [3]any{} || !strings.Contains(notice, "**Title**: none") {
		t.Fatalf("cleared without a flag: %#v, %q", params, notice)
	}
}

// A /server avatar write is checked again when it finishes: its sender must
// still be an admin, or the write is refused and its upload deleted.
func TestServerAvatarWriteRechecksAdmin(t *testing.T) {
	dir := t.TempDir()
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.UploadDir = dir
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
	})
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	writeURL := serverAvatarWriteURL(t, admin)
	app.mu.Lock()
	app.users.Get(admin.userID).roles = nil
	app.refreshCapsLocked(app.users.Get(admin.userID))
	app.mu.Unlock()
	if status, _, _ := httpDo(t, http.MethodPut, writeURL, bytes.NewReader(testPNG(t)), "image/png"); status != http.StatusForbidden {
		t.Fatalf("a former admin's write: %d", status)
	}
	admin.expectQuiet(t)
	if files := uploadFiles(t, dir); files != 0 {
		t.Fatalf("upload files after the refused write: %d", files)
	}
}

// The values /server sets survive a restart and override the flags of the
// new run; cleared, they fall back to them.
func TestServerProfileSurvivesRestart(t *testing.T) {
	kept, uploads := store.NewMemory(), t.TempDir()
	mailbox := make(testMailbox, 16)
	configure := func(title string) func(*Config) {
		return func(config *Config) {
			config.EmailSender = mailbox
			config.Roles = map[string][]string{"admin": {"ada@example.com"}}
			config.Title = title
			config.Avatar = flagAvatar
		}
	}
	_, httpServer, stop := startWith(t, kept, uploads, configure("First flag"))
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	profileChange(t, admin, nil, "title Kept")
	profileChange(t, admin, nil, "description Kept *too*")
	if status, _, _ := httpDo(t, http.MethodPut, serverAvatarWriteURL(t, admin), bytes.NewReader(testPNG(t)), "image/png"); status != http.StatusCreated {
		t.Fatalf("avatar upload: %d", status)
	}
	avatar := admin.notification(t, "server")["avatar"].(string)
	stop()

	app, httpServer, stop := startWith(t, kept, uploads, configure("Second flag"))
	_, frame := dialRaw(t, httpServer)
	params := frame["params"].(map[string]any)
	restored, _ := params["avatar"].(string)
	// The restarted test server listens on another port.
	if params["title"] != "Kept" || params["description"] != "Kept *too*" || path.Base(restored) != path.Base(avatar) {
		t.Fatalf("profile after a restart: %#v, want the avatar %s", params, avatar)
	}
	if status, _, _ := httpDo(t, http.MethodGet, httpServer.URL+restored[strings.Index(restored, filePath):], nil, ""); status != http.StatusOK {
		t.Fatalf("restored avatar: %d", status)
	}
	app.mu.RLock()
	uploadCount := app.embeds.UploadCount()
	app.mu.RUnlock()
	if uploadCount != 0 {
		t.Fatalf("the restored server avatar is among %d message uploads", uploadCount)
	}
	admin, _ = dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	profileChange(t, admin, nil, "title")
	profileChange(t, admin, nil, "avatar")
	stop()

	_, httpServer, _ = startWith(t, kept, uploads, configure("Third flag"))
	_, frame = dialRaw(t, httpServer)
	if got, want := profileOf(frame["params"].(map[string]any)), [3]any{"Third flag", "Kept *too*", flagAvatar}; got != want {
		t.Fatalf("profile after clearing and a restart: %v, want %v", got, want)
	}
	if files := uploadFiles(t, uploads); files != 0 {
		t.Fatalf("upload files after the avatar was cleared: %d", files)
	}
}

// A connection whose URLs clients would not load, http: on a host other
// than a loopback one, may not set the server avatar; the title and
// description need no URL.
func TestServerAvatarNeedsAUsableURL(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
	})
	admin, _ := dialHost(t, httpServer, "chat.example")
	signInAdmin(t, admin, mailbox)
	admin.expectError(t, "command", "avatar", map[string]any{"body": map[string]any{"text": "/server avatar", "embeds": []any{map[string]any{"kind": "upload"}}}}, CodeDenied)
	if params, _ := profileChange(t, admin, nil, "title Proxied"); params["title"] != "Proxied" {
		t.Fatalf("title over plain HTTP: %#v", params)
	}
}

// setGeneral sets the description of the default room with room_set on c
// and returns the frames before the result.
func setGeneral(t *testing.T, c *testClient, description string) []map[string]any {
	t.Helper()
	before, _ := c.request(t, "room_set", c.nextID("general"), map[string]any{"room_id": defaultRoomID, "title": "General", "description": description})
	return before
}

// Without a description set with /server or --description, the server
// frame's is the default room's, and a change to that one announces a new
// server frame; a stored or flag description overrides it.
func TestServerDescriptionFallsBackToDefaultRoom(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
		config.Description = "" // An empty flag is no description.
	})
	watcher, frame := dialRaw(t, httpServer)
	if _, has := frame["params"].(map[string]any)["description"]; has {
		t.Fatalf("a description without any: %#v", frame)
	}
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	expectAnnounced := func(before []map[string]any, want any) {
		t.Helper()
		if !slices.Equal(methods(before), []string{"room_update", "server"}) {
			t.Fatalf("frames before the room_set result: %v, want room_update and server", methods(before))
		}
		params := notificationParams(t, before[1], "server")
		if got := watcher.notification(t, "server"); params["description"] != want || got["description"] != want {
			t.Fatalf("server description %#v and %#v, want %#v", params["description"], got["description"], want)
		}
	}
	expectQuiet := func(before []map[string]any) {
		t.Helper()
		if !slices.Equal(methods(before), []string{"room_update"}) {
			t.Fatalf("frames before the room_set result: %v, want room_update", methods(before))
		}
		watcher.expectQuiet(t)
	}

	// An unchanged, empty description announces nothing.
	expectQuiet(setGeneral(t, admin, ""))
	expectAnnounced(setGeneral(t, admin, "All about *general*"), "All about *general*")
	before, _ := runServer(t, admin, "")
	if notice := privateNoticeText(t, before[0]); !strings.Contains(notice, "**Description** (the `general` room's):") {
		t.Fatalf("/server notice: %q", notice)
	}
	// Other rooms are not the default room.
	saveRoom(t, admin, "other", map[string]any{"title": "Other", "description": "Not the server's"})
	watcher.expectQuiet(t)

	// A stored description overrides the room's, whose changes then
	// announce nothing; cleared, the room's is the fallback again.
	if params, _ := profileChange(t, admin, []*testClient{watcher}, "description Stored"); params["description"] != "Stored" {
		t.Fatalf("stored description: %#v", params)
	}
	expectQuiet(setGeneral(t, admin, "Changed"))
	if params, _ := profileChange(t, admin, []*testClient{watcher}, "description"); params["description"] != "Changed" {
		t.Fatalf("description after clearing: %#v", params)
	}

	// A room description longer than a server description is left out.
	expectAnnounced(setGeneral(t, admin, strings.Repeat("x", maxServerDescriptionBytes+1)), nil)
	expectAnnounced(setGeneral(t, admin, "Short"), "Short")

	// A flag description overrides the room's too.
	_, flagged := newTestServer(t, func() Config {
		config := DefaultConfig()
		config.Description = "From the flag"
		return config
	}())
	watcher, _ = dialRaw(t, flagged)
	guest := dialTestClient(t, flagged)
	expectQuiet(setGeneral(t, guest, "The room's"))
	_, frame = dialRaw(t, flagged)
	if description := frame["params"].(map[string]any)["description"]; description != "From the flag" {
		t.Fatalf("description with the flag: %#v", description)
	}
}

// A user object carries what its detail says (§3.3.1): a recorded one
// user_id and name; a current one the fields the user has, with its status
// and an account's roles always; a complete one every field the server
// publishes, those empty as their empty values, a guest's roles too. Others
// see the shown status and seen, the user itself its chosen status.
func TestUserObjectDetail(t *testing.T) {
	guest := newUserState("guest_1", "")
	guest.Presence.Status, guest.Presence.Chosen = statusOffline, statusDND
	guest.Presence.Seen = 1724803200042
	account := newUserState("ada", "Ada")
	account.Identities = map[string]string{"webauthn": "ada"}
	account.Avatar = flagAvatar
	for _, c := range []struct {
		u      *userState
		detail userDetail
		own    bool
		want   string
	}{
		{guest, recordedUser, false, `{"user_id":"guest_1"}`},
		{account, recordedUser, false, `{"user_id":"ada","name":"Ada"}`},
		{guest, currentUser, false, `{"user_id":"guest_1","status":"offline","seen":"1724803200042"}`},
		{guest, currentUser, true, `{"user_id":"guest_1","status":"dnd"}`},
		{account, currentUser, false, `{"user_id":"ada","name":"Ada","avatar":"` + flagAvatar + `","roles":[],"status":"offline"}`},
		{guest, completeUser, false, `{"user_id":"guest_1","name":"","avatar":"","roles":[],"status":"offline","seen":"1724803200042","ext":{}}`},
		{account, completeUser, true, `{"user_id":"ada","name":"Ada","avatar":"` + flagAvatar + `","roles":[],"status":"online","ext":{}}`},
	} {
		object := c.u.object(c.detail, c.own)
		if got := string(encodeJSON(&object)); got != c.want {
			t.Errorf("%s at detail %d (own %v): %s, want %s", c.u.id, c.detail, c.own, got, c.want)
		}
	}
	if from := account.from(); from.UserID != "ada" || from.Name != "Ada" {
		t.Errorf("from: %#v", from)
	}
}

// /avatar override @user sets another user's avatar, for admins only: the
// upload becomes the mentioned user's avatar, as their own /avatar would.
func TestAvatarOverride(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.UploadDir = t.TempDir()
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
	})
	guest := dialTestClient(t, httpServer)
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	guest.drain(t)
	override := func(mentions []any, embeds []any) map[string]any {
		body := map[string]any{"text": "/avatar override @someone"}
		if mentions != nil {
			body["mentions"] = mentions
		}
		if embeds != nil {
			body["embeds"] = embeds
		}
		return map[string]any{"body": body}
	}
	upload := []any{map[string]any{"kind": "upload"}}

	// Only admins may use it, or see it in /help.
	guest.expectError(t, "command", "guest", override([]any{guest.userID}, upload), CodeDenied)
	helpOf := func(c *testClient) string {
		before, _ := c.request(t, "command", c.nextID("help"), map[string]any{"body": map[string]any{"text": "/help"}})
		return privateNoticeText(t, before[0])
	}
	if strings.Contains(helpOf(guest), "/avatar override") || !strings.Contains(helpOf(admin), "`/avatar override @user`") {
		t.Fatal("/help lists /avatar override for guests, or not for admins")
	}

	// It mentions exactly one known user, and takes one upload embed.
	for i, params := range []map[string]any{
		override(nil, upload),
		override([]any{guest.userID, "ada"}, upload),
		override([]any{"nobody"}, upload),
		override([]any{guest.userID}, nil),
		override([]any{guest.userID}, []any{map[string]any{"kind": "upload"}, map[string]any{"kind": "upload"}}),
	} {
		admin.expectError(t, "command", fmt.Sprint("invalid-", i), params, CodeInvalidParams)
	}
	// A mistyped word is refused, rather than set the sender's own avatar.
	admin.expectError(t, "command", "mistyped", map[string]any{"body": map[string]any{"text": "/avatar overide @someone", "mentions": []any{guest.userID}, "embeds": upload}}, CodeInvalidParams)
	guest.expectQuiet(t)

	result := admin.result(t, "command", "override", override([]any{guest.userID}, upload))
	writeURL := result["embeds"].([]any)[0].(map[string]any)["write_url"].(string)
	if status, _, _ := httpDo(t, http.MethodPut, writeURL, bytes.NewReader(testPNG(t)), "image/png"); status != http.StatusCreated {
		t.Fatalf("avatar upload: %d", status)
	}
	you := guest.notification(t, "user")["you"].(map[string]any)
	avatar, _ := you["avatar"].(string)
	if you["user_id"] != guest.userID || !strings.HasPrefix(avatar, httpServer.URL+filePath) {
		t.Fatalf("the overridden avatar: %#v", you)
	}
	if changed := admin.notification(t, "user")["new"].(map[string]any); changed["user_id"] != guest.userID || changed["avatar"] != avatar {
		t.Fatalf("the admin's notification: %#v", changed)
	}
	if status, _, _ := httpDo(t, http.MethodGet, avatar, nil, ""); status != http.StatusOK {
		t.Fatalf("avatar file: %d", status)
	}
}

// Only admins may override others' avatars, never bots, even ones that
// Config.Roles makes admins; a finished write is refused once its sender
// may no longer, while a user's own /avatar needs no role.
func TestMayOverrideAvatar(t *testing.T) {
	admin := &userState{id: "ada", roles: []string{RoleAdmin}}
	bot := &userState{id: "bot", roles: []string{RoleAdmin}}
	bot.Bot = true
	person := &userState{id: "bob"}
	if !mayOverrideAvatar(admin) || mayOverrideAvatar(bot) || mayOverrideAvatar(person) {
		t.Fatal("only an admin who is no bot may override avatars")
	}
	for _, tc := range []struct {
		author, target *userState
		refused        bool
	}{
		{admin, person, false},
		{person, person, false},
		{person, admin, true},
		{bot, person, true},
	} {
		if status, _ := refuseAvatarLocked(&embedState{author: tc.author, avatarFor: tc.target}); (status != 0) != tc.refused {
			t.Errorf("%s setting %s's avatar: status %d", tc.author.id, tc.target.id, status)
		}
	}
	// Demoted while the write was open.
	admin.roles = nil
	if status, _ := refuseAvatarLocked(&embedState{author: admin, avatarFor: person}); status != http.StatusForbidden {
		t.Fatalf("a demoted admin's write: %d", status)
	}
}
