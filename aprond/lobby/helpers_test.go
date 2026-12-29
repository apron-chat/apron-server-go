package lobby_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/ext"
	"github.com/apron-chat/apron-server-go/aprond/federation"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/store"
)

const (
	timeout = 10 * time.Second
	// public is no policy.
	public lobby.Mode = "public"
)

// server is a server under test, with its policy, nil in public mode.
type server struct {
	*aprondtest.Server
	access *lobby.Access
	mail   *aprondtest.Mailbox
}

// serve serves a server in mode with email sign-in, which grants
// ada@example.com admin and mo@example.com moderator, and whose
// configuration configure changes last.
func serve(t *testing.T, mode lobby.Mode, configure ...func(*aprond.Config)) *server {
	t.Helper()
	s := &server{mail: &aprondtest.Mailbox{}}
	config := aprond.DefaultConfig()
	config.EmailSender = s.mail
	config.Roles = map[string][]string{aprond.RoleAdmin: {"ada@example.com"}, aprond.RoleModerator: {"mo@example.com"}}
	// aprond's defaults, as stock aprond runs, but federation.
	config.Extensions = ext.DefaultsWithout(federation.Name)
	if mode != public {
		config.Access = policy(t, lobby.Config{Mode: mode})
	}
	for _, f := range configure {
		f(&config)
	}
	s.access, _ = config.Access.(*lobby.Access)
	s.Server = aprondtest.Serve(t, config)
	return s
}

func policy(t *testing.T, config lobby.Config) *lobby.Access {
	t.Helper()
	access, err := lobby.New(config)
	if err != nil {
		t.Fatal(err)
	}
	return access
}

// keptIn has a server keep its state in memory, for the server after it
// once it has stopped.
func keptIn(memory *store.Memory) func(*aprond.Config) {
	return func(config *aprond.Config) { config.Store = memory }
}

// with adds an extension to a server, whose Init is init.
func with(name string, init func(*aprond.Registrar) error) func(*aprond.Config) {
	return func(config *aprond.Config) {
		config.Extensions = append(config.Extensions, extensionFunc{name, init})
	}
}

type extensionFunc struct {
	name string
	init func(*aprond.Registrar) error
}

func (e extensionFunc) Name() string                   { return e.name }
func (e extensionFunc) Init(r *aprond.Registrar) error { return e.init(r) }

// stop shuts the server down, for another to start with its state.
func (s *server) stop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// prove proves address on c with the code mailed to it: it signs c in,
// asking for userID, or adds the address to who c is signed in as.
func (s *server) prove(t *testing.T, c *aprondtest.Client, address, userID string) apron.AuthResult {
	t.Helper()
	if err := c.AskForCode(address); err != nil {
		t.Fatal(err)
	}
	code := s.mail.Code(address, timeout)
	if code == "" {
		t.Fatalf("no code was mailed to %s", address)
	}
	result, err := c.Auth(apron.AuthParams{Scheme: "email", Token: code, UserID: userID})
	if err != nil {
		t.Fatalf("%s: %v", address, err)
	}
	return result
}

// account signs a new connection in as userID, with userID@example.com,
// which makes the account if there is none.
func (s *server) account(t *testing.T, userID string) *aprondtest.Client {
	t.Helper()
	c := s.Dial()
	s.prove(t, c, userID+"@example.com", userID)
	if c.UserID != userID {
		t.Fatalf("%s signed in as %s", userID, c.UserID)
	}
	return c
}

// invited signs a new connection up with an invitation's token alone, as
// name (PROTOCOL.md Appendix B.3), which makes the account.
func (s *server) invited(t *testing.T, token, name string) *aprondtest.Client {
	t.Helper()
	c := s.Dial()
	if _, err := c.Auth(apron.AuthParams{Scheme: "token", Token: token, Name: name}); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return c
}

// usedUp checks that an invitation's token is refused, as used up,
// expired, or revoked.
func (s *server) usedUp(t *testing.T, token string) {
	t.Helper()
	if _, err := s.Dial().Auth(apron.AuthParams{Scheme: "token", Token: token}); apron.CodeOf(err) != aprond.CodeDenied ||
		!strings.Contains(err.Error(), "This invite is used up, expired, or revoked; ask for a new one") {
		t.Fatalf("a used invitation: %v", err)
	}
}

// noCodes checks that none of the addresses is mailed a code.
func (s *server) noCodes(t *testing.T, addresses ...string) {
	t.Helper()
	c := s.Dial()
	for _, address := range addresses {
		if err := c.AskForCode(address); err != nil {
			t.Fatal(err)
		}
	}
	wait := 100 * time.Millisecond
	for _, address := range addresses {
		if s.mail.Code(address, wait) != "" {
			t.Errorf("a code was mailed to %s", address)
		}
		wait = 0
	}
}

// told takes the frames c got and has not taken, and describes each
// (describe).
func told(t *testing.T, c *aprondtest.Client) []string {
	t.Helper()
	var frames []string
	for _, f := range taken(t, c) {
		if text := describe(t, f); text != "" {
			frames = append(frames, text)
		}
	}
	return frames
}

// raw takes the frames c got and has not taken, as they came.
func raw(t *testing.T, c *aprondtest.Client) []string {
	t.Helper()
	var frames []string
	for _, f := range taken(t, c) {
		frames = append(frames, string(f.Raw))
	}
	return frames
}

// taken takes the frames c got and has not taken.
func taken(t *testing.T, c *aprondtest.Client) []aprontest.Frame {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if err := c.Conn.Sync(ctx); err != nil {
		t.Fatalf("%s: %v", c.UserID, err)
	}
	var frames []aprontest.Frame
	for range c.Conn.Pending() {
		f, err := c.Conn.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, f)
	}
	return frames
}

// arrived checks what c is told as userID joins a room c is in: the
// membership, a recorded object without roles, then the user notification
// user, as JSON, if it is not "".
func arrived(t *testing.T, c *aprondtest.Client, userID, user string) {
	t.Helper()
	frames := taken(t, c)
	if len(frames) == 0 || frames[0].Method != "room_update" {
		t.Fatalf("%s was told %d frames, not first a room_update", c.UserID, len(frames))
	}
	var update apron.RoomUpdate
	if err := frames[0].Decode(&update); err != nil || len(update.Memberships) != 1 || len(update.Memberships[0].Members) != 1 {
		t.Fatalf("%s: %s", c.UserID, frames[0].Raw)
	}
	if member := update.Memberships[0].Members[0]; !member.Joined || member.User.UserID != userID || member.User.Roles != nil {
		t.Fatalf("%s was told the membership %s", c.UserID, frames[0].Raw)
	}
	var got []string
	for _, f := range frames[1:] {
		if f.Method != "user" {
			t.Fatalf("%s was told %s", c.UserID, f.Raw)
		}
		got = append(got, string(f.Params))
	}
	if want := []string{user}; user == "" && len(got) > 0 || user != "" && !slices.Equal(got, want) {
		t.Fatalf("%s was told\n\t%s\nwant\n\t%s", c.UserID, strings.Join(got, "\n\t"), user)
	}
}

// describe is a frame in a few words, such as "notice Welcome", "you
// [guest]", "user guest_1 [guest welcomed]" for a change of roles, and
// "joined general"; "" for others' status and memberships.
func describe(t *testing.T, f aprontest.Frame) string {
	t.Helper()
	decode := func(v any) {
		if err := f.Decode(v); err != nil {
			t.Fatalf("%s: %v", f.Raw, err)
		}
	}
	switch f.Method {
	case "":
		return fmt.Sprintf("error %d %s", f.Error.Code, f.Error.Message)
	case "user":
		var update apron.UserUpdate
		decode(&update)
		switch u := update.New; {
		case update.You.UserID != "":
			return fmt.Sprint("you ", update.You.Roles)
		case len(u.Roles) > 0 || slices.Contains(u.Cleared, "roles"):
			return fmt.Sprint("user ", u.UserID, " ", u.Roles)
		}
		return ""
	case "message":
		var m apron.Message
		decode(&m)
		if m.From.UserID == apron.PrivateIdentity.UserID {
			return "notice " + m.Body.Text
		}
		return "message " + m.RoomID + " " + m.Body.Text
	case "room_update":
		var update apron.RoomUpdate
		decode(&update)
		var parts []string
		for _, r := range update.Joined {
			parts = append(parts, "joined "+r.RoomID)
		}
		for _, r := range update.Left {
			parts = append(parts, "left "+r.RoomID)
		}
		return strings.Join(parts, ", ")
	}
	return f.Method
}

// expect checks what c was told since it was last asked, frame by frame.
func expect(t *testing.T, c *aprondtest.Client, want ...string) {
	t.Helper()
	if got := told(t, c); !slices.Equal(got, want) {
		t.Fatalf("%s was told\n\t%s\nwant\n\t%s", c.UserID, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// says runs a command line, and checks the notice it gives, the last of
// them if there are several.
func says(t *testing.T, c *aprondtest.Client, roomID, line, want string) {
	t.Helper()
	notices, err := c.Command(roomID, line)
	if err != nil || len(notices) == 0 || notices[len(notices)-1] != want {
		t.Fatalf("%s = %q, %v, want %q", line, notices, err, want)
	}
}

// A request is one that is refused, with code, and with text if set.
type request struct {
	method string
	params any
	code   int
	text   string
}

type object = map[string]any

// command is a refused command line's request.
func command(roomID, line string, code int, text string) request {
	return request{"command", object{"room_id": roomID, "body": object{"text": line}}, code, text}
}

// refused sends each request from c, and checks that it is refused.
func refused(t *testing.T, c *aprondtest.Client, requests map[string]request) {
	t.Helper()
	for name, r := range requests {
		err := c.Call(r.method, r.params, nil)
		if apron.CodeOf(err) != r.code || r.text != "" && !strings.Contains(err.Error(), r.text) {
			t.Errorf("%s: %s: %v, want %d %s", c.UserID, name, err, r.code, r.text)
		}
	}
}

// do sends a request that is not refused.
func do(t *testing.T, c *aprondtest.Client, method string, params object) {
	t.Helper()
	if err := c.Call(method, params, nil); err != nil {
		t.Fatalf("%s: %s %v: %v", c.UserID, method, params, err)
	}
}

// makeRoom makes a room, and returns its room_id.
func makeRoom(t *testing.T, c *aprondtest.Client, params object) string {
	t.Helper()
	var made apron.RoomSetResult
	if err := c.Call("room_set", params, &made); err != nil {
		t.Fatal(err)
	}
	return made.RoomID
}

// post posts text in a room, and returns its message_id.
func post(t *testing.T, c *aprondtest.Client, roomID, text string) apron.LogID {
	t.Helper()
	id, err := c.Post(roomID, text)
	if err != nil {
		t.Fatalf("%s posts in %s: %v", c.UserID, roomID, err)
	}
	return id
}

// rooms lists the room_ids that c's room_list gives, sorted: those it is
// in, and those it is not.
func rooms(t *testing.T, c *aprondtest.Client, params object) (joined, others []string) {
	t.Helper()
	var list apron.RoomListResult
	if err := c.Call("room_list", params, &list); err != nil {
		t.Fatal(err)
	}
	ids := func(views []apron.RoomView) []string {
		var ids []string
		for _, r := range views {
			ids = append(ids, r.RoomID)
		}
		slices.Sort(ids)
		return ids
	}
	return ids(list.Joined), ids(list.NotJoined)
}

// inRooms checks which rooms c is in.
func inRooms(t *testing.T, c *aprondtest.Client, want ...string) {
	t.Helper()
	if joined, _ := rooms(t, c, object{}); !slices.Equal(joined, want) {
		t.Fatalf("%s is in %v, want %v", c.UserID, joined, want)
	}
}

// roles are the roles c is shown with.
func roles(t *testing.T, c *aprondtest.Client) []string {
	t.Helper()
	var me struct{ You apron.CurrentUser }
	if err := c.Call("me", object{}, &me); err != nil {
		t.Fatal(err)
	}
	return me.You.Roles
}

// shows checks the roles c is shown with, and whether it waits.
func shows(t *testing.T, s *server, c *aprondtest.Client, want ...string) {
	t.Helper()
	if got := roles(t, c); !slices.Equal(got, want) {
		t.Fatalf("%s shows %v, want %v", c.UserID, got, want)
	}
	if waits := slices.Contains(want, "waiting") || slices.Equal(want, []string{"guest"}); s.access != nil && s.access.Waiting(c.UserID) != waits {
		t.Fatalf("Waiting(%s) is not %v", c.UserID, waits)
	}
}
