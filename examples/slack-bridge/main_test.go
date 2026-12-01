package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

const (
	botToken      = "xoxb-test"
	signingSecret = "s3cret"
	redirectURL   = "https://chat.example/slack-bridge/callback"
)

// slackCall is a call of Slack's Web API that the bridge made.
type slackCall struct {
	method string
	params url.Values
}

// fakeSlack is Slack's Web API, as the bridge calls it: the app's bot is
// UBOT of workspace T1, and its app A1; Carol is U2, and Ada on Slack U3,
// who signs in with the code "good".
type fakeSlack struct {
	*httptest.Server
	calls chan slackCall

	mu      sync.Mutex
	posted  int
	revoked []string
}

func newFakeSlack(t *testing.T) *fakeSlack {
	f := &fakeSlack{calls: make(chan slackCall, 64)}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/api/")
	if !ok || r.ParseForm() != nil {
		http.NotFound(w, r)
		return
	}
	answer := map[string]any{"ok": true}
	auth := r.Header.Get("Authorization")
	switch method {
	case "openid.connect.token":
		if r.PostForm.Get("code") != "good" || r.PostForm.Get("client_secret") != "client-secret" || r.PostForm.Get("redirect_uri") != redirectURL {
			answer = map[string]any{"ok": false, "error": "invalid_code"}
		} else {
			answer["access_token"] = "xoxp-ada"
		}
	case "openid.connect.userInfo":
		if auth != "Bearer xoxp-ada" {
			answer = map[string]any{"ok": false, "error": "invalid_auth"}
		} else {
			answer["https://slack.com/team_id"], answer["https://slack.com/user_id"] = "T1", "U3"
		}
	case "auth.revoke":
		f.mu.Lock()
		f.revoked = append(f.revoked, strings.TrimPrefix(auth, "Bearer "))
		f.mu.Unlock()
	default:
		if auth != "Bearer "+botToken {
			answer = map[string]any{"ok": false, "error": "invalid_auth"}
			break
		}
		switch method {
		case "auth.test":
			answer["team_id"], answer["user_id"], answer["bot_id"] = "T1", "UBOT", "BBOT"
		case "users.info":
			names := map[string]string{"U2": "Carol", "U3": "Ada on Slack"}
			answer["user"] = map[string]any{"id": r.PostForm.Get("user"), "name": strings.ToLower(r.PostForm.Get("user")),
				"profile": map[string]any{"display_name": names[r.PostForm.Get("user")], "image_192": "https://avatars.example/" + r.PostForm.Get("user") + ".png"}}
		case "chat.postMessage":
			f.mu.Lock()
			f.posted++
			answer["ts"] = fmt.Sprintf("1800000%03d.000100", f.posted)
			f.mu.Unlock()
			answer["channel"] = r.PostForm.Get("channel")
			fallthrough
		default:
			f.calls <- slackCall{method, r.PostForm}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, answer)
}

// expect waits for the bridge's next call of a method that sends to
// Slack, which must be method's.
func (f *fakeSlack) expect(t *testing.T, method string) url.Values {
	t.Helper()
	select {
	case call := <-f.calls:
		if call.method != method {
			t.Fatalf("called %s %v, want %s", call.method, call.params, method)
		}
		return call.params
	case <-time.After(10 * time.Second):
		t.Fatalf("no call of %s", method)
	}
	return nil
}

// quiet checks that the bridge sends Slack nothing more for a while.
func (f *fakeSlack) quiet(t *testing.T) {
	t.Helper()
	select {
	case call := <-f.calls:
		t.Fatalf("called %s %v", call.method, call.params)
	case <-time.After(100 * time.Millisecond):
	}
}

// sender sends the bridge events as Slack does, signed.
type sender struct {
	t   *testing.T
	url string
	n   int
}

func (s *sender) send(body []byte, retry int, secret string, at time.Time) int {
	s.t.Helper()
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(body)
	request, _ := http.NewRequest(http.MethodPost, s.url, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Slack-Request-Timestamp", timestamp)
	request.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	if retry > 0 {
		request.Header.Set("X-Slack-Retry-Num", strconv.Itoa(retry))
		request.Header.Set("X-Slack-Retry-Reason", "http_timeout")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

// event sends an event of workspace T1 to app A1, again retry times.
func (s *sender) event(event map[string]any, retry int) {
	s.t.Helper()
	s.n++
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": "A1", "event_id": fmt.Sprintf("Ev%d", s.n), "event": event})
	for i := range retry + 1 {
		if status := s.send(body, i, signingSecret, time.Now()); status != http.StatusOK {
			s.t.Fatalf("the bridge answered %d", status)
		}
	}
}

// message is a message event of the channel's from user.
func message(user, ts, text string) map[string]any {
	return map[string]any{"type": "message", "channel": "C1", "user": user, "team": "T1", "text": text, "ts": ts}
}

func TestBridge(t *testing.T) {
	slack := newFakeSlack(t)
	b := &Bridge{}
	s := &b.Settings
	s.Token, s.SigningSecret, s.Channel, s.Room = botToken, signingSecret, "C1", "general"
	s.ClientID, s.ClientSecret, s.RedirectURL = "client-id", "client-secret", redirectURL
	s.Slack, s.Every = slack.URL, time.Millisecond
	config := aprond.DefaultConfig()
	config.Delegation = []string{"slack-bridge"}
	server := aprondtest.Serve(t, config, b)
	ada := server.Member("ada")
	if err := ada.Call("me", map[string]any{"avatar": "https://chat.example/ada.png"}, nil); err != nil {
		t.Fatal(err)
	}
	events := &sender{t: t, url: server.URL + "/slack-bridge/events"}

	// Only what Slack signed, lately, is taken; the URL's verification is
	// answered.
	challenge, _ := json.Marshal(map[string]any{"type": "url_verification", "challenge": "c-123"})
	if status := events.send(challenge, 0, "wrong", time.Now()); status != http.StatusUnauthorized {
		t.Fatalf("a wrong signature: %d", status)
	}
	if status := events.send(challenge, 0, signingSecret, time.Now().Add(-time.Hour)); status != http.StatusUnauthorized {
		t.Fatalf("an old request: %d", status)
	}
	if status := events.send(challenge, 0, signingSecret, time.Now()); status != http.StatusOK {
		t.Fatalf("the verification: %d", status)
	}

	// Inbound: Carol's message posts as her remote user, with her name
	// and avatar, a copy of hers on Slack. Slack sends it again, as if
	// it was not answered in time: it is posted once.
	newFrom := func(userID string) func(apron.Message) bool {
		return func(m apron.Message) bool { return m.From.UserID == userID && m.PrevLogID == 0 }
	}
	events.event(message("U2", "1700000001.000100", "hello from <#C1|general> &amp; <https://example.com|a link>"), 2)
	hello := ada.Message(newFrom("t1:u2@slack.com"))
	if remote, _ := hello.Ext.Remote(); hello.Body.Text != "hello from #general & a link (https://example.com)" || hello.From.Name != "Carol" ||
		remote != (apron.Remote{Server: address, UserID: "T1:U2", RoomID: "C1", MessageID: "1700000001.000100", At: 1700000001000}) {
		t.Fatalf("relayed %+v, ext %s", hello, hello.Ext["remote"])
	}
	if remote, _ := hello.From.Ext.Remote(); remote.UserID != "T1:U2" {
		t.Fatalf("from %+v", hello.From)
	}
	events.event(message("U2", "1700000002.000100", "once"), 0)
	if m := ada.Message(newFrom("t1:u2@slack.com")); m.Body.Text != "once" {
		t.Fatalf("sent again, posted again: %+v", m)
	}

	// An edit that changes no text, such as a link's preview, is none;
	// one that does edits it.
	changed := func(ts, before, after string) map[string]any {
		return map[string]any{"type": "message", "subtype": "message_changed", "channel": "C1", "hidden": true, "ts": "1700000099.000100",
			"message":          map[string]any{"type": "message", "user": "U2", "team": "T1", "text": after, "ts": ts},
			"previous_message": map[string]any{"type": "message", "user": "U2", "text": before, "ts": ts}}
	}
	events.event(changed("1700000002.000100", "once", "once"), 0)
	events.event(changed("1700000002.000100", "once", "once, edited"), 0)
	if m := ada.Message(func(m apron.Message) bool { return m.PrevLogID != 0 }); m.Body.Text != "once, edited" {
		t.Fatalf("the edit: %+v", m)
	}

	// A reaction, and its end.
	reaction := func(kind, user, name string) map[string]any {
		return map[string]any{"type": kind, "user": user, "reaction": name, "item": map[string]any{"type": "message", "channel": "C1", "ts": "1700000001.000100"}}
	}
	events.event(reaction("reaction_added", "U2", "thumbsup::skin-tone-2"), 0)
	expectReactions(t, ada, hello.MessageID, "t1:u2@slack.com", "👍")
	events.event(reaction("reaction_removed", "U2", "thumbsup"), 0)
	expectReactions(t, ada, hello.MessageID, "t1:u2@slack.com")

	// A thread's reply replies to its first message.
	threaded := message("U2", "1700000003.000100", "in the thread")
	threaded["thread_ts"] = "1700000001.000100"
	events.event(threaded, 0)
	if m := ada.Message(newFrom("t1:u2@slack.com")); m.ReplyTo.MessageID != hello.MessageID {
		t.Fatalf("the reply: %+v", m)
	}

	// Outbound: Ada's message goes as her, by name and avatar, escaped,
	// and its ts is recorded; Slack's echo of it, as the app's, is
	// dropped, and so is the app's reaction.
	hi, err := ada.Post("general", "hi <carol> & co")
	if err != nil {
		t.Fatal(err)
	}
	posted := slack.expect(t, "chat.postMessage")
	if posted.Get("channel") != "C1" || posted.Get("text") != "hi &lt;carol&gt; &amp; co" || posted.Get("username") != "ada (apron)" ||
		posted.Get("icon_url") != "https://chat.example/ada.png" || posted.Get("thread_ts") != "" {
		t.Fatalf("posted %v", posted)
	}
	server.Settle()
	if linked, ok := b.link.Find("C1", "1800000001.000100"); !ok || linked.MessageID != hi {
		t.Fatalf("recorded %+v, %v", linked, ok)
	}
	echo := message("", "1800000001.000100", "hi &lt;carol&gt; &amp; co")
	echo["subtype"], echo["bot_id"], echo["app_id"], echo["username"] = "bot_message", "BBOT", "A1", "ada (apron)"
	events.event(echo, 0)
	echo = message("UBOT", "1800000001.000100", "hi")
	echo["app_id"] = "A1"
	events.event(echo, 0)
	events.event(map[string]any{"type": "reaction_added", "user": "UBOT", "reaction": "eyes", "item": map[string]any{"type": "message", "channel": "C1", "ts": "1800000001.000100"}}, 0)
	events.event(message("U2", "1700000004.000100", "after the echoes"), 0)
	if m := ada.Message(func(m apron.Message) bool { return m.From.UserID != "ada" && m.PrevLogID == 0 }); m.Body.Text != "after the echoes" {
		t.Fatalf("an echo was posted: %+v", m)
	}

	// Ada's edit, her reactions, her reply in Carol's thread, and her
	// deletion.
	if err := ada.Edit("general", hi, "hi carol"); err != nil {
		t.Fatal(err)
	}
	if updated := slack.expect(t, "chat.update"); updated.Get("ts") != "1800000001.000100" || updated.Get("text") != "hi carol" {
		t.Fatalf("updated %v", updated)
	}
	if err := ada.Call("reactions", map[string]any{"message_id": hello.MessageID, "emojis": []string{"👍", "🦄"}}, nil); err != nil {
		t.Fatal(err)
	}
	if added := slack.expect(t, "reactions.add"); added.Get("name") != "+1" || added.Get("timestamp") != "1700000001.000100" {
		t.Fatalf("reacted %v", added)
	}
	if err := ada.Call("reactions", map[string]any{"message_id": hello.MessageID, "emojis": []string{}}, nil); err != nil {
		t.Fatal(err)
	}
	if removed := slack.expect(t, "reactions.remove"); removed.Get("name") != "+1" {
		t.Fatalf("unreacted %v", removed)
	}
	if _, err := ada.Post("general", "a reply", aprond.ReplyTo(hello.MessageID)); err != nil {
		t.Fatal(err)
	}
	if reply := slack.expect(t, "chat.postMessage"); reply.Get("thread_ts") != "1700000001.000100" || reply.Get("text") != "a reply" {
		t.Fatalf("the reply %v", reply)
	}
	if err := ada.Delete("general", hi); err != nil {
		t.Fatal(err)
	}
	if deleted := slack.expect(t, "chat.delete"); deleted.Get("ts") != "1800000001.000100" {
		t.Fatalf("deleted %v", deleted)
	}

	// Carol deletes hers on Slack.
	events.event(map[string]any{"type": "message", "subtype": "message_deleted", "channel": "C1", "hidden": true, "ts": "1700000098.000100",
		"deleted_ts": "1700000001.000100", "previous_message": map[string]any{"type": "message", "user": "U2", "text": "hello", "ts": "1700000001.000100"}}, 0)
	ada.Message(func(m apron.Message) bool { return m.MessageID == hello.MessageID && m.Deleted })
	slack.quiet(t)

	// Ada signs in with Slack, as U3, which proves U3 hers: the server
	// asks her to let the bridge act as her, and once she does, what U3
	// says posts as her. The sign-in's token is revoked once used.
	notices, err := ada.Command("general", "/slack claim")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/slack claim: %v, %v", notices, err)
	}
	link := regexp.MustCompile(`\((http[^)]+)\)`).FindStringSubmatch(notices[0])
	if link == nil || !strings.HasPrefix(link[1], slack.URL+"/openid/connect/authorize?") {
		t.Fatalf("no sign-in link in %q", notices[0])
	}
	authorize, _ := url.Parse(link[1])
	query := authorize.Query()
	if query.Get("client_id") != "client-id" || query.Get("redirect_uri") != redirectURL || query.Get("team") != "T1" || query.Get("scope") != "openid profile" {
		t.Fatalf("the sign-in link %s", link[1])
	}
	callback := func(code, state string) int {
		response, err := http.Get(server.URL + "/slack-bridge/callback?" + url.Values{"code": {code}, "state": {state}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := callback("good", "forged"); status != http.StatusBadRequest {
		t.Fatalf("a forged state: %d", status)
	}
	if status := callback("bad", query.Get("state")); status != http.StatusBadGateway {
		t.Fatalf("a bad code: %d", status)
	}
	if status := callback("good", query.Get("state")); status != http.StatusOK {
		t.Fatalf("the sign-in's end: %d", status)
	}
	if ids := b.claims.IDs("ada"); !slices.Equal(ids, []string{"t1:u3"}) {
		t.Fatalf("claimed %q", ids)
	}
	slack.mu.Lock()
	revoked := slices.Clone(slack.revoked)
	slack.mu.Unlock()
	if !slices.Contains(revoked, "xoxp-ada") {
		t.Fatalf("revoked %q", revoked)
	}
	expectNotice(t, ada, "/delegate "+address)
	events.event(message("U3", "1700000005.000100", "before the grant"), 0)
	if m := ada.Message(newFrom("t1:u3@slack.com")); m.Body.Text != "before the grant" || m.From.Name != "Ada on Slack" {
		t.Fatalf("before the grant: %+v", m)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	events.event(message("U3", "1700000006.000100", "as ada"), 0)
	puppeted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "as ada" })
	if remote, _ := puppeted.Ext.Remote(); puppeted.From.UserID != "ada" || remote != (apron.Remote{Server: address, RoomID: "C1", MessageID: "1700000006.000100", At: 1700000006000}) {
		t.Fatalf("as ada: %+v, ext %s", puppeted, puppeted.Ext["remote"])
	}
	slack.quiet(t) // what came from Slack as Ada does not go back

	// Ada revokes the grant: the bridge hears of it (OnRevoke), and lets
	// go of her claim, so U3 posts as its remote user again.
	if _, err := ada.Command("general", "/undelegate "+address); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); len(b.claims.IDs("ada")) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the claim stays once the grant is revoked")
		}
	}
	events.event(message("U3", "1700000007.000100", "once revoked"), 0)
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "once revoked" }); m.From.UserID != "t1:u3@slack.com" {
		t.Fatalf("once revoked: %+v", m)
	}
	if _, err := ada.Command("general", "/slack unclaim"); err == nil {
		t.Fatal("unclaimed what is not claimed")
	}
}

// expectReactions waits for a reactions record of the message in which
// userID's set is emojis.
func expectReactions(t *testing.T, c *aprondtest.Client, id apron.LogID, userID string, emojis ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := c.Conn.Expect(ctx, func(f aprontest.Frame) bool {
		var record apron.Reactions
		if f.Method != "reactions" || json.Unmarshal(f.Params, &record) != nil || record.MessageID != id {
			return false
		}
		for _, reaction := range record.Reactions {
			if reaction.From.UserID == userID && slices.Equal(reaction.Emojis, emojis) {
				return true
			}
		}
		return false
	})
	if err != nil {
		t.Fatalf("no reactions %q of %s: %v", emojis, userID, err)
	}
}

// expectNotice waits for a ~private notice to c that has want in its
// text, and returns the text.
func expectNotice(t *testing.T, c *aprondtest.Client, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var text string
	_, err := c.Conn.Expect(ctx, func(f aprontest.Frame) bool {
		var notice struct {
			From apron.User `json:"from"`
			Body apron.Body `json:"body"`
		}
		if f.Method != "message" || json.Unmarshal(f.Params, &notice) != nil || notice.From.UserID != "~private" {
			return false
		}
		text = notice.Body.Text
		return strings.Contains(text, want)
	})
	if err != nil {
		t.Fatalf("no notice with %q: %v", want, err)
	}
	return text
}

func TestText(t *testing.T) {
	for ts, want := range map[string]int64{"1700000001.000100": 1700000001000, "1700000001.5": 1700000001500, "x": 0} {
		if got := tsMillis(ts); got != want {
			t.Errorf("tsMillis(%q) = %d, want %d", ts, got, want)
		}
	}
	if got := toSlack("<!channel> & <@U1>"); got != "&lt;!channel&gt; &amp; &lt;@U1&gt;" {
		t.Errorf("toSlack = %q", got)
	}
	if emojiOf("+1::skin-tone-3") != "👍" || slackName("❤️") != "heart" || slackName("🦄") != "" {
		t.Error("emoji")
	}
}
