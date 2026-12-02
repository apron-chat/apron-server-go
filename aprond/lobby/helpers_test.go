package lobby_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/store"
)

// The tests drive the server as clients do, frame by frame, over the
// WebSocket endpoint, as package aprond's own tests do: what lobby mode
// changes is what frames people get, and in what order.

const ioTimeout = 10 * time.Second

// privateNoticeID is the sender of ~private notices (Appendix A.1).
const privateNoticeID = "~private"

// testPasskeyOrigin is the origin of the pages the passkey tests sign in
// from, which testWebAuthn trusts.
const testPasskeyOrigin = "http://localhost:5173"

// testWebAuthn is the relying party the passkey tests use, on localhost.
func testWebAuthn(t *testing.T) *webauthn.WebAuthn {
	t.Helper()
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "Apron", RPOrigins: []string{testPasskeyOrigin}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// policy is the lobby policy of mode, with the Lobby at room, or none for
// public mode.
func policy(t *testing.T, mode lobby.Mode, room string) *lobby.Access {
	t.Helper()
	if mode == "" || mode == "public" {
		return nil
	}
	access, err := lobby.New(lobby.Config{Mode: mode, Room: room})
	if err != nil {
		t.Fatal(err)
	}
	return access
}

// server is a server under test: the aprond.Server, its policy (nil in
// public mode), and the test HTTP server serving it.
type server struct {
	*aprond.Server
	access *lobby.Access
	http   *httptest.Server
	mail   *aprondtest.Mailbox
	stop   func()
}

// setup configures a server: its mode, and anything else.
type setup struct {
	mode  lobby.Mode
	room  string
	store store.Store
	mail  *aprondtest.Mailbox
	// configure changes the configuration last.
	configure func(*aprond.Config)
}

// start opens a server of s, with email sign-in, and serves it; the test's
// cleanup stops it, unless stop did first.
func start(t *testing.T, s setup) *server {
	t.Helper()
	config := aprond.DefaultConfig()
	config.Store = s.store
	config.UploadDir = t.TempDir()
	if s.mail == nil {
		s.mail = &aprondtest.Mailbox{}
	}
	config.EmailSender = s.mail
	config.EmailLinkURL = "https://chat.example/login#ignored"
	access := policy(t, s.mode, s.room)
	if access != nil {
		config.Access = access
	}
	if s.configure != nil {
		s.configure(&config)
	}
	app, err := aprond.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(app.Handler())
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := app.Shutdown(ctx); err != nil {
			t.Errorf("shutting down: %v", err)
		}
		httpServer.Close()
	}
	t.Cleanup(stop)
	return &server{Server: app, access: access, http: httpServer, mail: s.mail, stop: stop}
}

// lobbyRoles grants admin to ada@example.com and moderator to
// mo@example.com.
func lobbyRoles(config *aprond.Config) {
	config.Roles = map[string][]string{aprond.RoleAdmin: {"ada@example.com"}, aprond.RoleModerator: {"mo@example.com"}}
}

// lobbyServer starts a lobby mode server with email sign-in, ada@example.com
// an admin and mo@example.com a moderator.
func lobbyServer(t *testing.T) *server {
	t.Helper()
	return start(t, setup{mode: lobby.ModeLobby, configure: lobbyRoles})
}

// noCode checks that no sign-in code was mailed to address.
func (s *server) noCode(t *testing.T, address string) {
	t.Helper()
	if code := s.mail.Code(address, 100*time.Millisecond); code != "" {
		t.Fatalf("a code was sent to %s", address)
	}
}

// code waits for the sign-in code mailed to address.
func (s *server) code(t *testing.T, address string) string {
	t.Helper()
	code := s.mail.Code(address, ioTimeout)
	if code == "" {
		t.Fatalf("no code was sent to %s", address)
	}
	return code
}

// client is a raw connection to the server.
type client struct {
	ws               *websocket.Conn
	passkeyChallenge string
	requests         int
	// userID is the identity the client signed in as, and guestID the
	// guest's whose sign-up made it (§3.3.3).
	userID, guestID string
}

func (c *client) nextID(prefix string) string {
	c.requests++
	return fmt.Sprintf("%s-%d", prefix, c.requests)
}

// dial connects without signing in, as a page on origin if given, and
// returns the server frame.
func (s *server) dial(t *testing.T, origin string) (*client, map[string]any) {
	t.Helper()
	options := &websocket.DialOptions{HTTPClient: s.http.Client()}
	if origin != "" {
		options.HTTPHeader = http.Header{"Origin": {origin}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+s.http.URL[len("http"):]+"/ws", options)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ws.SetReadLimit(1 << 24)
	c := &client{ws: ws}
	t.Cleanup(func() { _ = ws.Close(websocket.StatusNormalClosure, "test finished") })
	frame := c.read(t)
	if frame["method"] != "server" {
		t.Fatalf("first frame = %#v, want server", frame)
	}
	return c, frame
}

func (c *client) write(t *testing.T, value any) {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, payload); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

// read reads the next frame, but the bare announcements of others'
// statuses (§4.5), which follow every connection, idle change, and join.
func (c *client) read(t *testing.T) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()
	_, payload, err := c.ws.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(payload, &frame); err != nil {
		t.Fatalf("decode frame %q: %v", payload, err)
	}
	if isStatusAnnouncement(frame) {
		return c.read(t)
	}
	return frame
}

// isStatusAnnouncement reports a bare announcement of another user's
// status: `user` with only `new`, holding user_id and status, and seen only
// when offline.
func isStatusAnnouncement(frame map[string]any) bool {
	params, _ := frame["params"].(map[string]any)
	object, _ := params["new"].(map[string]any)
	if frame["method"] != "user" || len(params) != 1 {
		return false
	}
	_, hasID := object["user_id"]
	_, hasStatus := object["status"]
	_, hasSeen := object["seen"]
	switch {
	case !hasID || !hasStatus:
		return false
	case hasSeen:
		return len(object) == 3 && object["status"] == "offline"
	}
	return len(object) == 2
}

// drain returns every frame queued before a fence request's reply.
func (c *client) drain(t *testing.T) []map[string]any {
	t.Helper()
	id := c.nextID("fence")
	c.write(t, map[string]any{"method": "fence", "id": id})
	frames := make([]map[string]any, 0)
	for {
		frame := c.read(t)
		if frame["id"] == id {
			return frames
		}
		frames = append(frames, frame)
	}
}

// call sends a request and returns its reply frame, which must come next.
func (c *client) call(t *testing.T, method string, params map[string]any) map[string]any {
	t.Helper()
	id := c.nextID(method)
	c.write(t, map[string]any{"method": method, "id": id, "params": params})
	frame := c.read(t)
	if frame["id"] != id {
		t.Fatalf("%s reply = %#v, want id %q", method, frame, id)
	}
	return frame
}

// request sends a request and returns the notifications before its reply,
// then its result.
func (c *client) request(t *testing.T, method string, params map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	id := c.nextID(method)
	c.write(t, map[string]any{"method": method, "id": id, "params": params})
	var before []map[string]any
	for {
		frame := c.read(t)
		if frame["id"] == nil {
			before = append(before, frame)
			continue
		}
		result, ok := frame["result"].(map[string]any)
		if frame["id"] != id || !ok {
			t.Fatalf("%s reply = %#v after %#v, want a result for %q", method, frame, before, id)
		}
		return before, result
	}
}

// exchange sends a request and returns the notifications before its
// reply, then the reply, a result or an error.
func (c *client) exchange(t *testing.T, method string, params map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	id := c.nextID(method)
	c.write(t, map[string]any{"method": method, "id": id, "params": params})
	var before []map[string]any
	for {
		frame := c.read(t)
		if frame["id"] == id {
			return before, frame
		}
		before = append(before, frame)
	}
}

func (c *client) result(t *testing.T, method string, params map[string]any) map[string]any {
	t.Helper()
	frame := c.call(t, method, params)
	result, ok := frame["result"].(map[string]any)
	if !ok {
		t.Fatalf("%s failed: %#v", method, frame)
	}
	return result
}

func (c *client) expectError(t *testing.T, method string, params map[string]any, code int) {
	t.Helper()
	frame := c.call(t, method, params)
	if errorCode(frame) != code {
		t.Fatalf("%s %v: %#v, want error %d", method, params, frame, code)
	}
}

// command runs a command line in a room and returns the frames before its
// reply, and the reply.
func (c *client) command(t *testing.T, roomID, line string) ([]map[string]any, map[string]any) {
	t.Helper()
	return c.exchange(t, "command", map[string]any{"room_id": roomID, "body": map[string]any{"text": line}})
}

// errorCode is a reply's error code, 0 for a result.
func errorCode(frame map[string]any) int {
	failure, _ := frame["error"].(map[string]any)
	code, _ := failure["code"].(float64)
	return int(code)
}

// errorMessage is a reply's error message, "" for a result.
func errorMessage(frame map[string]any) string {
	failure, _ := frame["error"].(map[string]any)
	message, _ := failure["message"].(string)
	return message
}

// notificationParams requires a frame to be the named notification and
// returns its params.
func notificationParams(t *testing.T, frame map[string]any, method string) map[string]any {
	t.Helper()
	params, ok := frame["params"].(map[string]any)
	if frame["method"] != method || !ok || frame["id"] != nil {
		t.Fatalf("frame = %#v, want %s notification", frame, method)
	}
	return params
}

// noticeText is the text of a ~private notice.
func noticeText(t *testing.T, frame map[string]any) string {
	t.Helper()
	params := notificationParams(t, frame, "message")
	if from := params["from"].(map[string]any); from["user_id"] != privateNoticeID {
		t.Fatalf("notice from %#v, want %s", from, privateNoticeID)
	}
	return params["body"].(map[string]any)["text"].(string)
}

// lastNotice is the text of the last of frames, a ~private notice.
func lastNotice(t *testing.T, frames []map[string]any) string {
	t.Helper()
	if len(frames) == 0 {
		t.Fatal("no notice")
	}
	return noticeText(t, frames[len(frames)-1])
}

// rolesOf is a user object's roles, nil when it has none.
func rolesOf(user map[string]any) []any {
	roles, _ := user["roles"].([]any)
	return roles
}

// permissionsOf is a user object's ext.permissions, which this server
// never sends.
func permissionsOf(user map[string]any) map[string]any {
	ext, _ := user["ext"].(map[string]any)
	permissions, _ := ext["permissions"].(map[string]any)
	return permissions
}

// youOf is the you of an auth or user frame's params or result.
func youOf(value map[string]any) map[string]any {
	you, _ := value["you"].(map[string]any)
	return you
}

// asList is a decoded JSON array, nil for any other value.
func asList(value any) []any {
	list, _ := value.([]any)
	return list
}

// methods names each frame's method, or "reply" for a reply.
func methods(frames []map[string]any) []string {
	names := make([]string, len(frames))
	for i, frame := range frames {
		names[i], _ = frame["method"].(string)
		if names[i] == "" {
			names[i] = "reply"
		}
	}
	return names
}

// memberIDs lists the user_ids of a room record's members.
func memberIDs(entry map[string]any) []string {
	ids := []string{}
	for _, member := range asList(entry["members"]) {
		ids = append(ids, member.(map[string]any)["user_id"].(string))
	}
	return ids
}

// membershipOf returns the one membership record of a room_update.
func membershipOf(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	update := notificationParams(t, frame, "room_update")
	records, ok := update["memberships"].([]any)
	if !ok || len(records) != 1 {
		t.Fatalf("room_update = %#v, want one membership record", update)
	}
	return records[0].(map[string]any)
}

// checkMembership checks a live membership record: one entry, for userID
// in roomID.
func checkMembership(t *testing.T, params map[string]any, roomID, userID string, joined bool) {
	t.Helper()
	members, ok := params["members"].([]any)
	if !ok || len(members) != 1 || params["room_id"] != roomID {
		t.Fatalf("membership = %#v, want one entry in %s", params, roomID)
	}
	entry := members[0].(map[string]any)
	user, _ := entry["user"].(map[string]any)
	if user["user_id"] != userID || entry["joined"] != joined {
		t.Fatalf("membership entry = %#v, want %s joined=%v", entry, userID, joined)
	}
}

// expectMembership reads a room_update carrying only a membership record,
// for userID in roomID, as the room's other members receive it.
func expectMembership(t *testing.T, c *client, roomID, userID string, joined bool) {
	t.Helper()
	frame := c.read(t)
	if update := notificationParams(t, frame, "room_update"); len(update) != 1 {
		t.Fatalf("room_update = %#v, want its membership alone", update)
	}
	checkMembership(t, membershipOf(t, frame), roomID, userID, joined)
}

// expectSwitched reads the guest c was leaving roomID, then c's account
// joining it, with no `user` carrying `old` between them.
func expectSwitched(t *testing.T, watcher, c *client, roomID string) {
	t.Helper()
	expectMembership(t, watcher, roomID, c.guestID, false)
	expectMembership(t, watcher, roomID, c.userID, true)
}

// joinedRecord requires a room_update joined carrying one record, with
// member among its members, and returns the record.
func joinedRecord(t *testing.T, frame map[string]any, member string) map[string]any {
	t.Helper()
	update := notificationParams(t, frame, "room_update")
	records, ok := update["joined"].([]any)
	if !ok || len(records) != 1 {
		t.Fatalf("room_update = %#v, want one joined record", update)
	}
	record := records[0].(map[string]any)
	if !slices.Contains(memberIDs(record), member) {
		t.Fatalf("joined %#v, want %s among its members", record, member)
	}
	return record
}

// expectJoined reads the room_update that joins userID to roomID.
func expectJoined(t *testing.T, c *client, roomID, userID string) {
	t.Helper()
	frame := c.read(t)
	if record := joinedRecord(t, frame, userID); record["room_id"] != roomID {
		t.Fatalf("joined %#v, want %s", record, roomID)
	}
	checkMembership(t, membershipOf(t, frame), roomID, userID, true)
}

// expectAdmitted reads the room_update that joins a restricted user made a
// member to general, with its membership, and returns that membership's
// log_id. The other top-level rooms it sees now are not announced, as a
// new room is not: room_list lists them (expectListedSince); nor are the
// threads of general, which it was not in.
func expectAdmitted(t *testing.T, c *client) any {
	t.Helper()
	frame := c.read(t)
	update := notificationParams(t, frame, "room_update")
	joined, _ := update["joined"].([]any)
	if len(joined) != 1 || joined[0].(map[string]any)["room_id"] != "general" || !slices.Contains(memberIDs(joined[0].(map[string]any)), c.userID) || update["users"] == nil || update["updated"] != nil {
		t.Fatalf("room_update %#v, want general joined", update)
	}
	membership := membershipOf(t, frame)
	checkMembership(t, membership, "general", c.userID, true)
	return membership["log_id"]
}

// expectListedSince checks that room_list, with a latest_log_id up to a
// change to what c sees, such as its admission's join, lists in full,
// without left: general among the joined, and the top-level rooms c sees
// and has not joined.
func expectListedSince(t *testing.T, c *client, since any, notJoined []string) {
	t.Helper()
	list := listRooms(t, c, map[string]any{"latest_log_id": since})
	if got := roomIDs(t, list["not_joined"]); !reflect.DeepEqual(got, notJoined) || list["left"] != nil || !slices.Contains(roomIDs(t, list["joined"]), "general") {
		t.Fatalf("room_list since %v = %#v, want not_joined %v in full", since, list, notJoined)
	}
}

// listRooms sends room_list and returns its result.
func listRooms(t *testing.T, c *client, params map[string]any) map[string]any {
	t.Helper()
	return c.result(t, "room_list", params)
}

// joinedRooms lists the room_ids of the rooms c is in.
func joinedRooms(t *testing.T, c *client) []string {
	t.Helper()
	return roomIDs(t, listRooms(t, c, map[string]any{})["joined"])
}

// roomIDs lists the room_id of each room record in a room_list array.
func roomIDs(t *testing.T, value any) []string {
	t.Helper()
	ids := []string{}
	for _, entry := range asList(value) {
		ids = append(ids, entry.(map[string]any)["room_id"].(string))
	}
	return ids
}

func historyPage(t *testing.T, c *client, roomID string) map[string]any {
	t.Helper()
	return c.result(t, "history", map[string]any{"room_id": roomID})
}

// post posts text in roomID and returns its message_id, after the
// snapshot that precedes the result.
func post(t *testing.T, c *client, roomID, text string) string {
	t.Helper()
	_, result := c.request(t, "message", map[string]any{"room_id": roomID, "body": map[string]any{"text": text}})
	id, ok := result["message_id"].(string)
	if !ok {
		t.Fatalf("message result %#v", result)
	}
	return id
}

// makeRoom makes a room with params (room_set) and returns its room_id.
func makeRoom(t *testing.T, c *client, params map[string]any) string {
	t.Helper()
	_, result := c.request(t, "room_set", params)
	id, ok := result["room_id"].(string)
	if !ok {
		t.Fatalf("room_set result %#v", result)
	}
	return id
}

// joinRoom joins c to roomID.
func joinRoom(t *testing.T, c *client, roomID string) {
	t.Helper()
	before, _ := c.request(t, "room_join", map[string]any{"room_id": roomID})
	if !reflect.DeepEqual(methods(before), []string{"room_update"}) {
		t.Fatalf("room_join %s: %#v", roomID, before)
	}
}

// leaveRoom has c leave roomID.
func leaveRoom(t *testing.T, c *client, roomID string) {
	t.Helper()
	before, _ := c.request(t, "room_leave", map[string]any{"room_id": roomID})
	if !reflect.DeepEqual(methods(before), []string{"room_update"}) {
		t.Fatalf("room_leave %s: %#v", roomID, before)
	}
}

// propose proposes an email sign-in or addition on c (§4.11).
func propose(t *testing.T, c *client, address string) {
	t.Helper()
	if result := c.result(t, "auth", map[string]any{"scheme": "email", "email": address}); len(result) != 0 {
		t.Fatalf("proposal result: %#v", result)
	}
}

// approve approves a proposal on c with code and returns the
// notifications before the result, then the result.
func approve(t *testing.T, c *client, code string, extra map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	params := map[string]any{"scheme": "email", "token": code}
	maps.Copy(params, extra)
	return c.request(t, "auth", params)
}

// signInByEmail signs c in as address, asking for extra, such as a
// user_id, and returns the notifications before the result, then the
// result.
func (s *server) signInByEmail(t *testing.T, c *client, address string, extra map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	propose(t, c, address)
	before, result := approve(t, c, s.code(t, address), extra)
	if _, ok := result["token"].(string); !ok {
		t.Fatalf("sign-in result without a token: %#v", result)
	}
	c.userID = youOf(result)["user_id"].(string)
	return before, result
}

// emailSignUp signs a new connection in by email as address, asking for
// userID, and reads its join to roomID, which follows the result.
func (s *server) emailSignUp(t *testing.T, address, userID, roomID string) (*client, map[string]any) {
	t.Helper()
	c, _ := s.dial(t, "")
	_, result := s.signInByEmail(t, c, address, map[string]any{"user_id": userID})
	expectJoined(t, c, roomID, c.userID)
	return c, result
}

// guest signs in a guest on a new connection, from origin if given, which
// joins roomID.
func (s *server) guest(t *testing.T, origin, roomID string) (*client, map[string]any) {
	t.Helper()
	c, _ := s.dial(t, origin)
	result := c.result(t, "auth", map[string]any{"scheme": "guest"})
	c.userID = youOf(result)["user_id"].(string)
	expectJoined(t, c, roomID, c.userID)
	return c, result
}

// lobbyGuest signs in a guest, which joins the Lobby.
func (s *server) lobbyGuest(t *testing.T) (*client, map[string]any) {
	t.Helper()
	return s.guest(t, "", lobby.DefaultRoom)
}

// resume signs a new connection in with a session token, and returns the
// reply.
func (s *server) resume(t *testing.T, token any) (*client, map[string]any) {
	t.Helper()
	c, _ := s.dial(t, "")
	frame := c.call(t, "auth", map[string]any{"scheme": "token", "token": token})
	if result, ok := frame["result"].(map[string]any); ok {
		c.userID = youOf(result)["user_id"].(string)
	}
	return c, frame
}

// commandList sends ext:command_list and returns its commands.
func commandList(t *testing.T, c *client) []map[string]any {
	t.Helper()
	result := c.result(t, "ext:command_list", map[string]any{})
	var commands []map[string]any
	for _, value := range asList(result["commands"]) {
		commands = append(commands, value.(map[string]any))
	}
	return commands
}

func commandNames(commands []map[string]any) []string {
	names := make([]string, len(commands))
	for i, command := range commands {
		names[i] = command["name"].(string)
	}
	return names
}

// passkeyCall sends a passkey auth request (§4.10) of action and step.
func passkeyCall(t *testing.T, c *client, action, step string, extra map[string]any) map[string]any {
	t.Helper()
	params := map[string]any{"scheme": "webauthn", "action": action, "step": step}
	if step == "finish" && c.passkeyChallenge != "" {
		params["challenge_id"] = c.passkeyChallenge
	}
	maps.Copy(params, extra)
	frame := c.call(t, "auth", params)
	if step == "begin" {
		if result, ok := frame["result"].(map[string]any); ok {
			if challengeID, ok := result["challenge_id"].(string); ok {
				c.passkeyChallenge = challengeID
			}
		}
	}
	return frame
}

func passkeyResult(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	result, ok := frame["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected success: %#v", frame)
	}
	return result
}

// registerPasskey registers a passkey on c, a new connection or a
// guest's, with begin's extra params, and returns the reply of finish.
func registerPasskey(t *testing.T, c *client, a *testAuthenticator, begin map[string]any) map[string]any {
	t.Helper()
	options := passkeyResult(t, passkeyCall(t, c, "register", "begin", begin))
	finish := map[string]any{"credential": a.registration(t, options, testPasskeyOrigin)}
	if token, ok := begin["invitation"]; ok {
		finish["invitation"] = token
	}
	return passkeyCall(t, c, "register", "finish", finish)
}

// A testAuthenticator is a software authenticator, which produces real
// ES256 credentials and signatures, as package aprond's tests have.
type testAuthenticator struct {
	key     *ecdsa.PrivateKey
	id      []byte
	handle  string
	counter uint32
}

func newTestAuthenticator(t *testing.T) *testAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &testAuthenticator{key: key, id: []byte(rand.Text())}
}

func b64(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }

func clientData(kind, challenge, origin string) []byte {
	data, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return data
}

func publicKeyOf(t *testing.T, options map[string]any) map[string]any {
	t.Helper()
	publicKey, ok := options["public_key"].(map[string]any)
	if !ok {
		t.Fatalf("passkey result has no public_key: %#v", options)
	}
	return publicKey
}

func (a *testAuthenticator) registration(t *testing.T, options map[string]any, origin string) map[string]any {
	t.Helper()
	publicKey := publicKeyOf(t, options)
	user, ok := publicKey["user"].(map[string]any)
	if !ok {
		t.Fatalf("registration public key: %#v", publicKey)
	}
	a.handle = user["id"].(string)
	point, err := a.key.PublicKey.Bytes() // 0x04, x, y
	if err != nil {
		t.Fatal(err)
	}
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: point[1:33], -3: point[33:]})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("localhost"))
	data := append(hash[:], 0x45, 0, 0, 0, 0) // UP, UV, attested credential data.
	data = append(data, make([]byte, 16)...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(a.id)))
	data = append(data, a.id...)
	data = append(data, cose...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": "none", "authData": data, "attStmt": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64(clientData("webauthn.create", publicKey["challenge"].(string), origin)), "attestationObject": b64(attestation)},
	}
}

func (a *testAuthenticator) assertion(t *testing.T, options map[string]any, origin string) map[string]any {
	t.Helper()
	a.counter++
	publicKey := publicKeyOf(t, options)
	client := clientData("webauthn.get", publicKey["challenge"].(string), origin)
	hash := sha256.Sum256([]byte("localhost"))
	data := append(hash[:], 0x05) // UP, UV.
	data = binary.BigEndian.AppendUint32(data, a.counter)
	clientHash := sha256.Sum256(client)
	signed := sha256.Sum256(append(append([]byte{}, data...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, a.key, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64(client), "authenticatorData": b64(data), "signature": b64(signature), "userHandle": a.handle},
	}
}

// sso is an extension that signs people in with an external identity
// (§4.12): its identity provider asks nothing, and proves identity, or
// cancels when its Subject is empty.
type sso struct{ identity *aprond.Identity }

func (*sso) Name() string { return "sso" }

func (x *sso) Init(r *aprond.Registrar) error {
	signIn := r.ExternalSignIn(func(w http.ResponseWriter, req *http.Request, p aprond.ExternalRequest) {
		http.Redirect(w, req, "/sso/callback?state="+url.QueryEscape(p.ID), http.StatusFound)
	})
	r.Handle("/sso/callback", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if x.identity.Subject == "" {
			_ = signIn.Cancel(w, req, req.URL.Query().Get("state"))
			return
		}
		_ = signIn.Complete(w, req, req.URL.Query().Get("state"), *x.identity)
	}))
	return nil
}

// extensionFunc is an extension whose Init is a function.
type extensionFunc struct {
	name string
	init func(r *aprond.Registrar) error
}

func (e extensionFunc) Name() string                   { return e.name }
func (e extensionFunc) Init(r *aprond.Registrar) error { return e.init(r) }
