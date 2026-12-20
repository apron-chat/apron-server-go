package aprond

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// /users online lists, for admins only, the members of the room connected
// now, each with their connections' agent, origin, sign-in, and
// age.
func TestUsersOnline(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
	})
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)

	// A guest whose client names itself in its auth request, with markdown
	// and a line break; its User-Agent header is not shown.
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	ws, _, err := websocket.Dial(ctx, wsURL(httpServer), &websocket.DialOptions{
		HTTPClient: httpServer.Client(),
		HTTPHeader: http.Header{"User-Agent": {"Mozilla/5.0 hidden"}, "Origin": {"https://web.apron.chat"}},
	})
	cancel()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close(websocket.StatusNormalClosure, "test finished") })
	guest := &testClient{ws: ws}
	guest.read(t)
	_, result := guest.request(t, "auth", "auth", map[string]any{"scheme": "guest", "name": "Bob_the_guest", "agent": "bottomless-web/0.3 *b* [x](y)\n- fake"})
	guest.userID = result["you"].(map[string]any)["user_id"].(string)
	guest.drain(t)
	// A connection that has not signed in is in no room.
	dialRaw(t, httpServer)
	admin.drain(t)

	run := func(c *testClient, text, roomID string) map[string]any {
		return map[string]any{"room_id": roomID, "body": map[string]any{"text": text}}
	}
	guest.expectError(t, "command", "denied", run(guest, "/users online", "general"), CodeDenied)
	admin.expectError(t, "command", "args", run(admin, "/users everyone", "general"), CodeInvalidParams)
	admin.expectError(t, "command", "more", run(admin, "/users online now", "general"), CodeInvalidParams)
	admin.expectError(t, "command", "no-room", map[string]any{"body": map[string]any{"text": "/users online"}}, CodeInvalidParams)

	before, _ := admin.request(t, "command", "list", run(admin, "/users online", "general"))
	if len(before) != 1 {
		t.Fatalf("/users online sent %#v", before)
	}
	notice := privateNoticeText(t, before[0])
	if lines := strings.Split(notice, "\n"); lines[0] != "**2 members of this room online**, 2 connections:" {
		t.Fatalf("/users online header: %q", notice)
	}
	guestLine := "- Bob\\_the\\_guest (`@" + guest.userID + "`), guest"
	connection := "  - agent: bottomless-web/0.3 \\*b\\* \\[x\\](y) - fake, from https://web.apron.chat, via guest, connected "
	if !strings.Contains(notice, guestLine+"\n"+connection) || !strings.Contains(notice, "(`@"+admin.userID+"`), admin\n  - no agent, via email, connected ") {
		t.Fatalf("/users online notice:\n%s", notice)
	}
	if strings.Contains(notice, "not signed in") || strings.Contains(notice, "Mozilla") || strings.Contains(notice, "Go-http-client") {
		t.Fatalf("/users online lists a connection not signed in:\n%s", notice)
	}

	// The admin's device tokens and push registrations, and the device a
	// connection signed in with.
	laptopToken := inviteDevice(t, admin, admin.userID, "laptop", false, wsURL(httpServer))
	inviteDevice(t, admin, admin.userID, "phone", false, wsURL(httpServer))
	laptop, _ := dialRaw(t, httpServer)
	laptop.result(t, "auth", "laptop", map[string]any{"scheme": "token", "token": laptopToken, "agent": "apron-ios/1.2"})
	laptop.drain(t)
	admin.result(t, "push_register", "push", webpushParams(t, "https://push.example.net/ada"))
	admin.drain(t)
	guest.drain(t)
	before, _ = admin.request(t, "command", "devices", run(admin, "/users online", "general"))
	notice = privateNoticeText(t, before[len(before)-1])
	if !strings.Contains(notice, "(`@"+admin.userID+"`), admin, devices: laptop, phone, push: 1\n  - no agent, via email, connected ") ||
		!strings.Contains(notice, "\n  - agent: apron-ios/1.2, via device token (laptop), connected ") || !strings.Contains(notice, " ago, last request ") {
		t.Fatalf("/users online with devices and push:\n%s", notice)
	}

	// Another room lists only its own members.
	roomID, _ := saveRoom(t, admin, "own", map[string]any{"title": "Own"})
	admin.drain(t)
	before, _ = admin.request(t, "command", "own-list", run(admin, "/users online", roomID))
	if notice := privateNoticeText(t, before[len(before)-1]); !strings.HasPrefix(notice, "**1 member of this room online**, 2 connections:\n- ") || strings.Contains(notice, guest.userID) {
		t.Fatalf("/users online in a room of one:\n%s", notice)
	}

	// An idle connection says so.
	guest.status(t, map[string]any{"idle": 300})
	before, _ = admin.request(t, "command", "again", run(admin, "/users online", "general"))
	if notice := privateNoticeText(t, before[len(before)-1]); !strings.Contains(notice, " ago, idle") {
		t.Fatalf("/users online with an idle connection:\n%s", notice)
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second:                  "0s",
		1500 * time.Millisecond:       "1s",
		90 * time.Second:              "1m",
		2*time.Hour + 5*time.Minute:   "2h 5m",
		50*time.Hour + 59*time.Minute: "2d 2h",
		24 * time.Hour:                "1d 0h",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%v) = %q, want %q", d, got, want)
		}
	}
}
