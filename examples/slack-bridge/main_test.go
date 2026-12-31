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
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/store"
)

const (
	botToken      = "xoxb-test"
	signingSecret = "s3cret"
	redirectURL   = "https://chat.example/slack-bridge/callback"
)

// slackCall is a call of Slack's Web API that the bridge made, which
// Slack took, with the token it made it with.
type slackCall struct {
	method, token string
	params        url.Values
	// ts is the ts Slack answered a chat.postMessage with.
	ts string
}

// fakeSlack is Slack's Web API, as the bridge calls it: the app's bot is
// UBOT of workspace T1, and its app A1; Carol is U2, and Ada on Slack U3,
// who signs in with the code "good", and connects her Slack account with
// "connect-good", or, for a token that rotates, "connect-rotating".
type fakeSlack struct {
	*httptest.Server
	calls chan slackCall

	mu      sync.Mutex
	posted  int
	revoked []string
	// tokens are the user tokens Slack takes, each of its user, and
	// expired those it says token_expired of; refresh are the refresh
	// tokens, each of its user, and issued counts the tokens issued.
	tokens  map[string]string
	expired map[string]bool
	refresh map[string]string
	issued  int
	// authors are the users who posted each ts, as only they may change
	// it; onPost is called as a user posts, before Slack answers.
	authors map[string]string
	onPost  func(ts string)
	oauth   []url.Values
}

func newFakeSlack(t *testing.T) *fakeSlack {
	f := &fakeSlack{calls: make(chan slackCall, 64), tokens: map[string]string{}, expired: map[string]bool{}, refresh: map[string]string{}, authors: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// issue issues a new user token of user's.
func (f *fakeSlack) issue(user, prefix string) string {
	f.issued++
	token := fmt.Sprintf("%s%d", prefix, f.issued)
	f.tokens[token] = user
	return token
}

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/api/")
	if !ok || r.ParseForm() != nil {
		http.NotFound(w, r)
		return
	}
	answer := map[string]any{"ok": true}
	fail := func(code string) { answer = map[string]any{"ok": false, "error": code} }
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var call *slackCall
	var hook func()
	f.mu.Lock()
	switch method {
	case "openid.connect.token":
		if r.PostForm.Get("code") != "good" || r.PostForm.Get("client_secret") != "client-secret" || r.PostForm.Get("redirect_uri") != redirectURL {
			fail("invalid_code")
		} else {
			answer["access_token"] = "xoxp-ada"
		}
	case "openid.connect.userInfo":
		if auth != "xoxp-ada" {
			fail("invalid_auth")
		} else {
			answer["https://slack.com/team_id"], answer["https://slack.com/user_id"] = "T1", "U3"
		}
	case "oauth.v2.access":
		f.oauth = append(f.oauth, r.PostForm)
		code, refresh := r.PostForm.Get("code"), r.PostForm.Get("refresh_token")
		switch {
		case r.PostForm.Get("client_id") != "client-id" || r.PostForm.Get("client_secret") != "client-secret":
			fail("invalid_client_id")
		case r.PostForm.Get("grant_type") == "refresh_token" && f.refresh[refresh] != "":
			answer["access_token"], answer["refresh_token"], answer["expires_in"], answer["token_type"] = f.issue(f.refresh[refresh], "xoxe.xoxp-"), refresh, 43200, "user"
		case r.PostForm.Get("redirect_uri") != redirectURL:
			fail("bad_redirect_uri")
		case code == "connect-good":
			answer["team"] = map[string]any{"id": "T1"}
			answer["authed_user"] = map[string]any{"id": "U3", "scope": "chat:write,reactions:write", "token_type": "user", "access_token": f.issue("U3", "xoxp-u3-")}
		case code == "connect-rotating":
			f.refresh["xoxe-1-r"] = "U3"
			answer["team"] = map[string]any{"id": "T1"}
			answer["authed_user"] = map[string]any{"id": "U3", "scope": "chat:write,reactions:write", "token_type": "user",
				"access_token": f.issue("U3", "xoxe.xoxp-"), "refresh_token": "xoxe-1-r", "expires_in": 43200}
		default:
			fail("invalid_code")
		}
	case "auth.revoke":
		f.revoked = append(f.revoked, auth)
		delete(f.tokens, auth)
	default:
		user := f.tokens[auth]
		if auth == botToken {
			user = "UBOT"
		}
		switch {
		case user == "":
			fail("invalid_auth")
		case f.expired[auth]:
			fail("token_expired")
		case method == "auth.test":
			answer["team_id"], answer["user_id"], answer["bot_id"] = "T1", "UBOT", "BBOT"
		case method == "users.info":
			names := map[string]string{"U2": "Carol", "U3": "Ada on Slack", "UB2": "Deploys"}
			answer["user"] = map[string]any{"id": r.PostForm.Get("user"), "name": strings.ToLower(r.PostForm.Get("user")), "is_bot": strings.HasPrefix(r.PostForm.Get("user"), "UB"),
				"profile": map[string]any{"display_name": names[r.PostForm.Get("user")], "image_192": "https://avatars.example/" + r.PostForm.Get("user") + ".png"}}
		case method == "chat.postMessage":
			f.posted++
			ts := fmt.Sprintf("1800000%03d.000100", f.posted)
			f.authors[ts] = user
			answer["ts"], answer["channel"] = ts, r.PostForm.Get("channel")
			if onPost := f.onPost; onPost != nil && user != "UBOT" {
				hook = func() { onPost(ts) }
			}
			call = &slackCall{method: method, token: auth, params: r.PostForm, ts: ts}
		case (method == "chat.update" || method == "chat.delete") && f.authors[r.PostForm.Get("ts")] != "" && f.authors[r.PostForm.Get("ts")] != user:
			fail(map[string]string{"chat.update": "cant_update_message", "chat.delete": "cant_delete_message"}[method])
		default:
			call = &slackCall{method: method, token: auth, params: r.PostForm}
		}
	}
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if call != nil {
		f.calls <- *call
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, answer)
}

// userTokens are the user tokens Slack takes of user.
func (f *fakeSlack) userTokens(user string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var tokens []string
	for token, of := range f.tokens {
		if of == user {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// wasRevoked reports whether the bridge revoked token.
func (f *fakeSlack) wasRevoked(token string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.revoked, token)
}

// expect waits for the bridge's next call of a method that sends to
// Slack, which must be method's, and returns its params.
func (f *fakeSlack) expect(t *testing.T, method string) url.Values {
	t.Helper()
	return f.expectCall(t, method).params
}

// expectCall waits for the bridge's next call of a method that sends to
// Slack, which must be method's.
func (f *fakeSlack) expectCall(t *testing.T, method string) slackCall {
	t.Helper()
	select {
	case call := <-f.calls:
		if call.method != method {
			t.Fatalf("called %s %v, want %s", call.method, call.params, method)
		}
		return call
	case <-time.After(10 * time.Second):
		t.Fatalf("no call of %s", method)
	}
	return slackCall{}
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

	mu sync.Mutex
	n  int
}

func (s *sender) send(body []byte, retry int, secret string, at time.Time) int {
	s.t.Helper()
	status, err := s.do(body, retry, secret, at)
	if err != nil {
		s.t.Fatal(err)
	}
	return status
}

// do sends a request as Slack does, and returns the bridge's status.
func (s *sender) do(body []byte, retry int, secret string, at time.Time) (int, error) {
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
		return 0, err
	}
	response.Body.Close()
	return response.StatusCode, nil
}

// body is the request of an event of workspace T1 to app A1.
func (s *sender) body(event map[string]any) []byte {
	s.mu.Lock()
	s.n++
	n := s.n
	s.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": "A1", "event_id": fmt.Sprintf("Ev%d", n), "event": event})
	return body
}

// event sends an event of workspace T1 to app A1, again retry times.
func (s *sender) event(event map[string]any, retry int) {
	s.t.Helper()
	body := s.body(event)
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

// start serves a bridge of room general to channel C1 of a fake Slack,
// with config, which lets it act as people, and returns it, the server,
// Ada, a member with an avatar, and what sends Slack's events.
func start(t *testing.T, config aprond.Config) (*Bridge, *fakeSlack, *aprondtest.Server, *aprondtest.Client, *sender) {
	t.Helper()
	slack := newFakeSlack(t)
	b := &Bridge{}
	s := &b.Settings
	s.Token, s.SigningSecret, s.Channel, s.Room = botToken, signingSecret, "C1", "general"
	s.ClientID, s.ClientSecret, s.RedirectURL = "client-id", "client-secret", redirectURL
	s.Slack, s.Every = slack.URL, time.Millisecond
	config.Delegation = []string{"slack-bridge"}
	server := aprondtest.Serve(t, config, b)
	ada := server.Member("ada")
	if err := ada.Call("me", map[string]any{"avatar": "https://chat.example/ada.png"}, nil); err != nil {
		t.Fatal(err)
	}
	return b, slack, server, ada, &sender{t: t, url: server.URL + "/slack-bridge/events"}
}

// get calls the bridge's callback with code and state, as Slack's
// redirect does, and returns its status.
func get(t *testing.T, server *aprondtest.Server, code, state string) int {
	t.Helper()
	response, err := http.Get(server.URL + "/slack-bridge/callback?" + url.Values{"code": {code}, "state": {state}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

func TestBridge(t *testing.T) {
	b, slack, server, ada, events := start(t, aprond.DefaultConfig())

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
	hello := ada.Message(newFrom("T1:U2@slack.com"))
	if origin, _ := remote.Of(hello.Ext); hello.Body.Text != "hello from #general & a link (https://example.com)" || hello.From.Name != "Carol" ||
		!origin.Equal(remote.Ext{Server: address, UserID: "T1:U2", RoomID: "C1", MessageID: "1700000001.000100", At: 1700000001000}) {
		t.Fatalf("relayed %+v, ext %s", hello, hello.Ext["remote"])
	}
	if origin, _ := remote.Of(hello.From.Ext); origin.UserID != "T1:U2" {
		t.Fatalf("from %+v", hello.From)
	}
	// Another app's bot user posts as a remote user that holds the role
	// bot.
	events.event(message("UB2", "1700000001.000200", "deployed"), 2)
	if m := ada.Message(newFrom("T1:UB2@slack.com")); m.Body.Text != "deployed" {
		t.Fatalf("a bot's message: %+v", m)
	}
	if u, _ := b.host.User("T1:UB2@slack.com"); !slices.Equal(u.Roles, []string{aprond.RoleBot}) {
		t.Fatalf("a Slack bot's remote user: %+v", u)
	}
	events.event(message("U2", "1700000002.000100", "once"), 0)
	if m := ada.Message(newFrom("T1:U2@slack.com")); m.Body.Text != "once" {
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
	expectReactions(t, ada, hello.MessageID, "T1:U2@slack.com", "👍")
	events.event(reaction("reaction_removed", "U2", "thumbsup"), 0)
	expectReactions(t, ada, hello.MessageID, "T1:U2@slack.com")

	// A thread's reply replies to its first message.
	threaded := message("U2", "1700000003.000100", "in the thread")
	threaded["thread_ts"] = "1700000001.000100"
	events.event(threaded, 0)
	if m := ada.Message(newFrom("T1:U2@slack.com")); m.ReplyTo.MessageID != hello.MessageID {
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
	callback := func(code, state string) int { return get(t, server, code, state) }
	if status := callback("good", "forged"); status != http.StatusBadRequest {
		t.Fatalf("a forged state: %d", status)
	}
	if status := callback("bad", query.Get("state")); status != http.StatusBadGateway {
		t.Fatalf("a bad code: %d", status)
	}
	if status := callback("good", query.Get("state")); status != http.StatusOK {
		t.Fatalf("the sign-in's end: %d", status)
	}
	if ids := b.claims.IDs("ada"); !slices.Equal(ids, []string{"T1:U3"}) {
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
	if m := ada.Message(newFrom("T1:U3@slack.com")); m.Body.Text != "before the grant" || m.From.Name != "Ada on Slack" {
		t.Fatalf("before the grant: %+v", m)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	events.event(message("U3", "1700000006.000100", "as ada"), 0)
	puppeted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "as ada" })
	if origin, _ := remote.Of(puppeted.Ext); puppeted.From.UserID != "ada" || !origin.Equal(remote.Ext{Server: address, RoomID: "C1", MessageID: "1700000006.000100", At: 1700000006000}) {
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
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "once revoked" }); m.From.UserID != "T1:U3@slack.com" {
		t.Fatalf("once revoked: %+v", m)
	}
	if _, err := ada.Command("general", "/slack unclaim"); err == nil {
		t.Fatal("unclaimed what is not claimed")
	}

	// Connecting a Slack account takes a key to seal its token with.
	if _, err := ada.Command("general", "/slack connect"); err == nil || !strings.Contains(err.Error(), "--secret-key") {
		t.Fatalf("/slack connect without a key: %v", err)
	}
}

// TestPuppet: someone here who connects their Slack account posts there
// as themself, with their own token.
func TestPuppet(t *testing.T) {
	memory := store.NewMemory()
	config := aprond.DefaultConfig()
	config.Store = memory
	config.SecretKeys = []string{"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}
	b, slack, server, ada, events := start(t, config)
	bob := server.Member("bob")
	fromSlack := func(m apron.Message) bool {
		_, ok := remote.Of(m.Ext)
		return ok && m.PrevLogID == 0
	}
	events.event(message("U2", "1700000001.000100", "hello"), 0)
	hello := ada.Message(fromSlack)

	// Without a Slack account connected, Ada and Bob post as the app, by
	// name and avatar.
	before, err := ada.Post("general", "before")
	if err != nil {
		t.Fatal(err)
	}
	if posted := slack.expectCall(t, "chat.postMessage"); posted.token != botToken || posted.params.Get("username") != "ada (apron)" || posted.params.Get("icon_url") == "" {
		t.Fatalf("posted %+v", posted)
	}
	if _, err := bob.Post("general", "from bob"); err != nil {
		t.Fatal(err)
	}
	if posted := slack.expectCall(t, "chat.postMessage"); posted.token != botToken || posted.params.Get("username") != "bob (apron)" {
		t.Fatalf("posted %+v", posted)
	}

	// Ada connects her Slack account: OAuth v2, for a user token, whose
	// state ties its end to her, which the command says plainly.
	connect := func() url.Values {
		t.Helper()
		notices, err := ada.Command("general", "/slack connect")
		if err != nil || len(notices) != 1 || !strings.Contains(notices[0], "appear in its Slack channel as you") {
			t.Fatalf("/slack connect: %q, %v", notices, err)
		}
		link := regexp.MustCompile(`\((http[^)]+)\)`).FindStringSubmatch(notices[0])
		if link == nil || !strings.HasPrefix(link[1], slack.URL+"/oauth/v2/authorize?") {
			t.Fatalf("no link in %q", notices[0])
		}
		authorize, _ := url.Parse(link[1])
		return authorize.Query()
	}
	query := connect()
	if query.Get("user_scope") != "chat:write,reactions:write" || query.Has("scope") || query.Get("client_id") != "client-id" ||
		query.Get("redirect_uri") != redirectURL || query.Get("team") != "T1" || !strings.HasPrefix(query.Get("state"), "connect.") {
		t.Fatalf("the link's query %v", query)
	}
	// A forged state keeps no token: the bridge revokes the one it got.
	if status := get(t, server, "connect-good", "connect.forged"); status != http.StatusBadRequest || len(slack.userTokens("U3")) != 0 {
		t.Fatalf("a forged state: %d, %q", status, slack.userTokens("U3"))
	}
	if status := get(t, server, "connect-good", query.Get("state")); status != http.StatusOK {
		t.Fatalf("connecting: %d", status)
	}
	token := slack.userTokens("U3")[0]
	if ids := b.claims.IDs("ada"); !slices.Equal(ids, []string{"T1:U3"}) {
		t.Fatalf("claimed %q", ids)
	}
	if keys := b.host.Secrets().Keys(tokenPrefix); !slices.Equal(keys, []string{"token ada T1"}) {
		t.Fatalf("secrets %q", keys)
	}
	// The store holds it sealed.
	if err := b.host.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = memory.Load(context.Background(), func(e store.Entry) error {
		if bytes.Contains(e.Value, []byte(token)) {
			t.Errorf("the token is in the store as it is: %s %s", e.Kind, e.ID)
		}
		return nil
	})
	// The sign-in proved U3 hers, so the server asks her to let the
	// bridge post what U3 says here as her, which she does.
	expectNotice(t, ada, "/delegate "+address)
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}

	// What Ada posts goes to Slack as her, with her token, by no name or
	// avatar of the app's, and with the bridge's metadata. Slack's event of
	// it comes before Slack answers, without the metadata: the bridge
	// waits for its record, and drops it; so it does one with the
	// metadata, and one without that comes later.
	slack.mu.Lock()
	slack.onPost = func(ts string) {
		if _, err := events.do(events.body(message("U3", ts, "hi as me")), 0, signingSecret, time.Now()); err != nil {
			t.Error(err)
		}
		// Slack answers once the bridge handled the event, or waits for
		// the answer, as it does.
		for deadline := time.Now().Add(300 * time.Millisecond); len(b.host.Store().Keys(inboxPrefix)) > 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
	}
	slack.mu.Unlock()
	hi, err := ada.Post("general", "hi as me")
	if err != nil {
		t.Fatal(err)
	}
	posted := slack.expectCall(t, "chat.postMessage")
	slack.mu.Lock()
	slack.onPost = nil
	slack.mu.Unlock()
	if posted.token != token || posted.params.Has("username") || posted.params.Has("icon_url") || posted.params.Get("text") != "hi as me" {
		t.Fatalf("posted %+v", posted)
	}
	var metadata struct {
		EventType    string `json:"event_type"`
		EventPayload struct {
			Server    string `json:"server"`
			MessageID string `json:"message_id"`
		} `json:"event_payload"`
	}
	if err := json.Unmarshal([]byte(posted.params.Get("metadata")), &metadata); err != nil || metadata.EventType != "apron_bridge" ||
		metadata.EventPayload.MessageID != hi.String() || metadata.EventPayload.Server != b.instance || b.instance == "" {
		t.Fatalf("metadata %s: %v", posted.params.Get("metadata"), err)
	}
	ts := posted.ts
	server.Settle()
	if linked, ok := b.link.Find("C1", ts); !ok || linked.MessageID != hi {
		t.Fatalf("recorded %+v, %v", linked, ok)
	}
	tagged := func(event map[string]any) map[string]any {
		event["metadata"] = map[string]any{"event_type": "apron_bridge", "event_payload": map[string]any{"server": b.instance, "message_id": hi.String()}}
		return event
	}
	events.event(tagged(message("U3", ts, "hi as me")), 0)
	events.event(message("U3", ts, "hi as me"), 0)
	// One with the metadata that the index does not have is the bridge's
	// too, such as one whose record a restart lost.
	events.event(tagged(message("U3", "1800000999.000100", "hi as me")), 0)
	events.event(message("U2", "1700000002.000100", "after the echoes"), 0)
	if m := ada.Message(fromSlack); m.Body.Text != "after the echoes" {
		t.Fatalf("an echo was posted: %+v", m)
	}

	// Her edit of it goes as her; of the one the app posted before she
	// connected, which Slack does not let her change, as the app. Slack's
	// events of her edit are dropped, with the metadata or without.
	if err := ada.Edit("general", hi, "hi, edited"); err != nil {
		t.Fatal(err)
	}
	if updated := slack.expectCall(t, "chat.update"); updated.token != token || updated.params.Get("ts") != ts || updated.params.Get("text") != "hi, edited" || updated.params.Get("metadata") == "" {
		t.Fatalf("updated %+v", updated)
	}
	ada.Message(func(m apron.Message) bool { return m.MessageID == hi && m.Body.Text == "hi, edited" })
	if err := ada.Edit("general", before, "before, edited"); err != nil {
		t.Fatal(err)
	}
	if updated := slack.expectCall(t, "chat.update"); updated.token != botToken || updated.params.Get("text") != "before, edited" {
		t.Fatalf("updated %+v", updated)
	}
	changed := func(text string) map[string]any {
		return map[string]any{"type": "message", "subtype": "message_changed", "channel": "C1", "hidden": true, "ts": "1800000099.000100",
			"message":          map[string]any{"type": "message", "user": "U3", "team": "T1", "text": text, "ts": ts},
			"previous_message": map[string]any{"type": "message", "user": "U3", "text": "hi as me", "ts": ts}}
	}
	events.event(tagged(changed("hi, edited")), 0)
	events.event(changed("hi, edited"), 0)
	events.event(message("U2", "1700000003.000100", "after the edit's echoes"), 0)
	if m := ada.Message(func(m apron.Message) bool { return m.MessageID == hi && m.PrevLogID != 0 || fromSlack(m) }); m.Body.Text != "after the edit's echoes" {
		t.Fatalf("an echo of the edit was taken: %+v", m)
	}

	// Her reactions are her own on Slack, Bob's the app's; Slack's event
	// of hers is dropped.
	react := func(c *aprondtest.Client, emojis ...string) {
		t.Helper()
		if err := c.Call("reactions", map[string]any{"message_id": hello.MessageID, "emojis": emojis}, nil); err != nil {
			t.Fatal(err)
		}
	}
	react(ada, "👍")
	reacted := func(method, token string) {
		t.Helper()
		if call := slack.expectCall(t, method); call.token != token || call.params.Get("name") != "+1" || call.params.Get("timestamp") != "1700000001.000100" {
			t.Fatalf("reacted %+v", call)
		}
	}
	reacted("reactions.add", token)
	expectReactions(t, ada, hello.MessageID, "ada", "👍")
	react(ada)
	reacted("reactions.remove", token)
	expectReactions(t, ada, hello.MessageID, "ada")
	// Slack's events of both come after both, and change nothing.
	reaction := func(kind string) map[string]any {
		return map[string]any{"type": kind, "user": "U3", "reaction": "+1", "item": map[string]any{"type": "message", "channel": "C1", "ts": "1700000001.000100"}}
	}
	events.event(reaction("reaction_added"), 0)
	events.event(reaction("reaction_removed"), 0)
	events.event(message("U2", "1700000004.000100", "after the reactions' echoes"), 0)
	ada.Message(func(m apron.Message) bool { return m.Body.Text == "after the reactions' echoes" })
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if f, err := ada.Conn.Expect(ctx, func(f aprontest.Frame) bool { return f.Method == "reactions" }); err == nil {
		t.Fatalf("an echo of a reaction was taken: %s", f.Params)
	}
	react(ada, "👍")
	reacted("reactions.add", token)
	react(bob, "👍")
	reacted("reactions.add", botToken)
	react(ada)
	reacted("reactions.remove", token)
	slack.quiet(t) // Bob's stays

	// Her deletion goes as her.
	if err := ada.Delete("general", hi); err != nil {
		t.Fatal(err)
	}
	if deleted := slack.expectCall(t, "chat.delete"); deleted.token != token || deleted.params.Get("ts") != ts {
		t.Fatalf("deleted %+v", deleted)
	}

	// Ada removes the app on Slack: Slack refuses her token, which the
	// bridge drops; it posts as the app instead, and tells her.
	slack.mu.Lock()
	delete(slack.tokens, token)
	slack.mu.Unlock()
	if _, err := ada.Post("general", "after the removal"); err != nil {
		t.Fatal(err)
	}
	if posted := slack.expectCall(t, "chat.postMessage"); posted.token != botToken || posted.params.Get("username") != "ada (apron)" || posted.params.Get("text") != "after the removal" {
		t.Fatalf("posted %+v", posted)
	}
	expectNotice(t, ada, "Slack no longer takes your token (`invalid_auth`)")
	if keys := b.host.Secrets().Keys(tokenPrefix); len(keys) != 0 {
		t.Fatalf("secrets %q", keys)
	}

	// A token that expires is refreshed (token rotation).
	query = connect()
	if status := get(t, server, "connect-rotating", query.Get("state")); status != http.StatusOK {
		t.Fatalf("connecting: %d", status)
	}
	rotating := slack.userTokens("U3")[0]
	slack.mu.Lock()
	slack.expired[rotating] = true
	slack.mu.Unlock()
	if _, err := ada.Post("general", "rotated"); err != nil {
		t.Fatal(err)
	}
	posted = slack.expectCall(t, "chat.postMessage")
	if posted.token == rotating || !strings.HasPrefix(posted.token, "xoxe.xoxp-") || posted.params.Has("username") {
		t.Fatalf("posted %+v", posted)
	}
	slack.mu.Lock()
	refreshed := slack.oauth[len(slack.oauth)-1]
	slack.mu.Unlock()
	if refreshed.Get("grant_type") != "refresh_token" || refreshed.Get("refresh_token") != "xoxe-1-r" {
		t.Fatalf("refreshed with %v", refreshed)
	}
	if tok, err := b.token(t.Context(), "ada"); err != nil || tok == nil || tok.Token != posted.token {
		t.Fatalf("kept %+v, %v", tok, err)
	}

	// /slack status says what is connected; /slack disconnect revokes the
	// token, on Slack too, and posts as the app again.
	notices, err := ada.Command("general", "/slack status")
	if err != nil || len(notices) != 1 || !strings.Contains(notices[0], "T1:U3 is connected") || !strings.Contains(notices[0], "You claimed the Slack user T1:U3") {
		t.Fatalf("/slack status: %q, %v", notices, err)
	}
	if notices, err := ada.Command("general", "/slack disconnect"); err != nil || len(notices) != 1 || !strings.Contains(notices[0], "You disconnected") {
		t.Fatalf("/slack disconnect: %q, %v", notices, err)
	}
	if !slack.wasRevoked(posted.token) || len(b.host.Secrets().Keys(tokenPrefix)) != 0 {
		t.Fatalf("not revoked: %q", b.host.Secrets().Keys(tokenPrefix))
	}
	if _, err := ada.Post("general", "disconnected"); err != nil {
		t.Fatal(err)
	}
	if posted := slack.expectCall(t, "chat.postMessage"); posted.token != botToken {
		t.Fatalf("posted %+v", posted)
	}
	if _, err := ada.Command("general", "/slack disconnect"); err == nil {
		t.Fatal("disconnected what is not connected")
	}

	// Revoking the grant here ends the claim, and the Slack token
	// connected under it.
	query, earlier := connect(), slack.userTokens("U3")
	if status := get(t, server, "connect-good", query.Get("state")); status != http.StatusOK {
		t.Fatalf("connecting: %d", status)
	}
	for _, issued := range slack.userTokens("U3") {
		if !slices.Contains(earlier, issued) {
			token = issued
		}
	}
	if _, err := ada.Command("general", "/undelegate "+address); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); len(b.host.Secrets().Keys(tokenPrefix)) > 0 || len(b.claims.IDs("ada")) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the token stays once the grant is revoked")
		}
	}
	if !slack.wasRevoked(token) {
		t.Fatal("the token was not revoked on Slack")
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

// Mentions are written as the reading of text by its author's origin
// has it, each in mentions: from Slack, a Slack user's as their ID there,
// and a person's who claimed one as their user_id and this server's host;
// from a claimed Slack user, as this server's IDs. Out, an @id that
// mentions someone on Slack is a Slack mention.
func TestMentions(t *testing.T) {
	b, slack, _, ada, events := start(t, aprond.DefaultConfig())
	from := func(text string) apron.Message {
		return ada.Message(func(m apron.Message) bool { return m.Body.Text == text || strings.HasPrefix(m.Body.Text, text) })
	}
	events.event(message("U3", "1700000001.000100", "here"), 0)
	from("here")
	events.event(message("U2", "1700000002.000100", "hi <@U3> and <@U2|carol> &amp; <!here>"), 0)
	if m := from("hi "); m.Body.Text != "hi @T1:U3 and @T1:U2 & @here" || !slices.Equal(m.Body.Mentions, []string{"T1:U3@slack.com", "T1:U2@slack.com"}) {
		t.Fatalf("from Slack: %q, %q", m.Body.Text, m.Body.Mentions)
	}

	// Ada claims U3, and lets the bridge act as her.
	if err := b.claims.Confirm(context.Background(), "T1:U3", "ada", "general"); err != nil {
		t.Fatal(err)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	events.event(message("U2", "1700000003.000100", "thanks <@U3>"), 0)
	if m := from("thanks "); m.Body.Text != "thanks @ada@chat.example" || !slices.Equal(m.Body.Mentions, []string{"ada"}) {
		t.Fatalf("a mention of a claimed user: %q, %q", m.Body.Text, m.Body.Mentions)
	}
	events.event(message("U3", "1700000004.000100", "sure <@U2>, ask <@U3>"), 0)
	if m := from("sure "); m.From.UserID != "ada" || m.Body.Text != "sure @T1:U2@slack.com, ask @ada" || !slices.Equal(m.Body.Mentions, []string{"T1:U2@slack.com", "ada"}) {
		t.Fatalf("from a claimed user: %+v", m)
	}
	slack.quiet(t)

	// Out: Carol's and Ada's own @ids are Slack mentions, escaped text
	// around them; others stay text, and so does code.
	if _, err := ada.Post("general", "@T1:U2@slack.com & @ada, not @nobody or `@ada`", aprond.Mention("T1:U2@slack.com", "ada", "nobody"), aprond.Markdown()); err != nil {
		t.Fatal(err)
	}
	if posted := slack.expect(t, "chat.postMessage"); posted.Get("text") != "<@U2> &amp; <@U3>, not @nobody or `@ada`" {
		t.Fatalf("posted %q", posted.Get("text"))
	}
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
