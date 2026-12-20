package aprond

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// /list-online lists, for admins only, the users connected now, each with
// their connections' agent, User-Agent, origin, sign-in, and age, and how
// many connections have not signed in.
func TestListOnline(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Roles = map[string][]string{"admin": {"ada@example.com"}}
	})
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)

	// A guest whose client names itself, in its auth request and its
	// User-Agent header, with markdown and a line break in each.
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	ws, _, err := websocket.Dial(ctx, wsURL(httpServer), &websocket.DialOptions{
		HTTPClient: httpServer.Client(),
		HTTPHeader: http.Header{"User-Agent": {"Mozilla/5.0 *bold* [link](x)"}, "Origin": {"https://web.apron.chat"}},
	})
	cancel()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close(websocket.StatusNormalClosure, "test finished") })
	guest := &testClient{ws: ws}
	guest.read(t)
	_, result := guest.request(t, "auth", "auth", map[string]any{"scheme": "guest", "name": "Bob_the_guest", "agent": "bottomless-web/0.3\n- fake"})
	guest.userID = result["you"].(map[string]any)["user_id"].(string)
	guest.drain(t)
	// And a connection that has not signed in.
	dialRaw(t, httpServer)
	admin.drain(t)

	guest.expectError(t, "command", "denied", map[string]any{"body": map[string]any{"text": "/list-online"}}, CodeDenied)
	admin.expectError(t, "command", "args", map[string]any{"body": map[string]any{"text": "/list-online everyone"}}, CodeInvalidParams)

	before, _ := admin.request(t, "command", "list", map[string]any{"body": map[string]any{"text": "/list-online"}})
	if len(before) != 1 {
		t.Fatalf("/list-online sent %#v", before)
	}
	notice := privateNoticeText(t, before[0])
	lines := strings.Split(notice, "\n")
	if lines[0] != "**2 users online**, 2 connections:" {
		t.Fatalf("/list-online header: %q", notice)
	}
	guestLine := "- Bob\\_the\\_guest (`@" + guest.userID + "`), guest"
	connection := "  - agent: bottomless-web/0.3 - fake, user agent: Mozilla/5.0 \\*bold\\* \\[link\\](x), from https://web.apron.chat, via guest, connected "
	i := strings.Index(notice, guestLine+"\n"+connection)
	if i < 0 || !strings.Contains(notice, "(`@"+admin.userID+"`), admin\n  - no agent, user agent: Go-http-client/1.1, via email, connected ") {
		t.Fatalf("/list-online notice:\n%s", notice)
	}
	if !strings.HasSuffix(notice, "\n\n1 connection not signed in.") {
		t.Fatalf("/list-online without the connection not signed in:\n%s", notice)
	}

	// An idle connection says so.
	guest.status(t, map[string]any{"idle": 300})
	before, _ = admin.request(t, "command", "again", map[string]any{"body": map[string]any{"text": "/list-online"}})
	if notice := privateNoticeText(t, before[len(before)-1]); !strings.Contains(notice, " ago, idle") {
		t.Fatalf("/list-online with an idle connection:\n%s", notice)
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
