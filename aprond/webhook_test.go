package aprond

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron/conformance"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/webhook"
	"github.com/apron-chat/apron-server-go/store"
)

// botCall is a request a webhook got: a call, or a verification.
type botCall struct {
	path   string
	header http.Header
	body   []byte
	frame  map[string]any
	params map[string]any
}

// botAnswer is how a test bot answers a call.
type botAnswer struct {
	status int
	header map[string]string
	body   string
}

// testBot is a webhook as a bot serves it (recipes/bot.md): it answers
// each verification for the endpoint ID it was told of its path, checks
// every request against Standard Webhooks with the signature_keys the
// server advertises, and records what it gets.
type testBot struct {
	*httptest.Server
	t    *testing.T
	keys []ed25519.PublicKey

	mu        sync.Mutex
	endpoints map[string]string
	// refuse are the paths that answer no challenge; answers say how a
	// path answers calls, 202 with no body otherwise.
	refuse  map[string]bool
	answers map[string][]botAnswer

	calls, verifications chan botCall
}

func newTestBot(t *testing.T, signatureKeys []any) *testBot {
	t.Helper()
	bot := &testBot{
		t: t, endpoints: make(map[string]string), refuse: make(map[string]bool), answers: make(map[string][]botAnswer),
		calls: make(chan botCall, 64), verifications: make(chan botCall, 64),
	}
	for _, key := range signatureKeys {
		public, err := webhook.ParsePublic(key.(string))
		if err != nil {
			t.Fatal(err)
		}
		bot.keys = append(bot.keys, public)
	}
	bot.Server = httptest.NewServer(http.HandlerFunc(bot.serve))
	t.Cleanup(bot.Close)
	return bot
}

func (bot *testBot) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	// The answer to a challenge needs the endpoint_id, which the
	// push_register result carries: the bot waits for it (recipes/bot.md).
	var endpoint string
	for deadline := time.Now().Add(5 * time.Second); endpoint == "" && time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		bot.mu.Lock()
		endpoint = bot.endpoints[r.URL.Path]
		bot.mu.Unlock()
	}
	id, stamp := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp")
	timestamp, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || time.Since(time.Unix(timestamp, 0)).Abs() > 5*time.Minute {
		bot.t.Errorf("%s: webhook-timestamp %q", r.URL.Path, stamp)
	}
	if err := webhook.Verify(r.Header.Get("webhook-signature"), bot.keys, endpoint, id, timestamp, body); err != nil {
		bot.t.Errorf("%s: %v (endpoint %q, id %q)", r.URL.Path, err, endpoint, id)
	}
	if strings.Contains(id, ".") || r.Header.Get("Content-Type") != "application/json" || r.Method != http.MethodPost {
		bot.t.Errorf("%s: %s with webhook-id %q, Content-Type %q", r.URL.Path, r.Method, id, r.Header.Get("Content-Type"))
	}
	call := botCall{path: r.URL.Path, header: r.Header.Clone(), body: body}
	if err := json.Unmarshal(body, &call.frame); err != nil {
		bot.t.Errorf("%s: body %s: %v", r.URL.Path, body, err)
	}
	call.params, _ = call.frame["params"].(map[string]any)
	for _, violation := range conformance.ValidateSchema(call.frame, "ServerNotification") {
		bot.t.Errorf("%s: %s", r.URL.Path, violation)
	}
	if challenge := r.Header.Get("webhook-challenge"); challenge != "" {
		bot.verifications <- call
		bot.mu.Lock()
		refuse := bot.refuse[r.URL.Path]
		bot.mu.Unlock()
		if !refuse && len(bot.keys) > 0 {
			w.Header().Set("webhook-challenge-response", webhook.ChallengeResponse(bot.keys[0], endpoint, challenge))
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	bot.calls <- call
	answer := botAnswer{status: http.StatusAccepted}
	bot.mu.Lock()
	if queued := bot.answers[r.URL.Path]; len(queued) > 0 {
		answer, bot.answers[r.URL.Path] = queued[0], queued[1:]
	}
	bot.mu.Unlock()
	for name, value := range answer.header {
		w.Header().Set(name, value)
	}
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

// serveAs tells the bot the endpoint_id of a path, as a bot saves it when
// the push_register result comes.
func (bot *testBot) serveAs(path, endpointID string) {
	bot.mu.Lock()
	defer bot.mu.Unlock()
	bot.endpoints[path] = endpointID
}

// answer queues answers to a path's next calls.
func (bot *testBot) answer(path string, answers ...botAnswer) {
	bot.mu.Lock()
	defer bot.mu.Unlock()
	bot.answers[path] = append(bot.answers[path], answers...)
}

func (bot *testBot) refuseChallenges(path string, refuse bool) {
	bot.mu.Lock()
	defer bot.mu.Unlock()
	bot.refuse[path] = refuse
}

// next takes the next request from a channel of the bot's.
func next(t *testing.T, requests chan botCall, what string) botCall {
	t.Helper()
	select {
	case call := <-requests:
		return call
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s came", what)
		return botCall{}
	}
}

// none checks that no request comes for a moment.
func none(t *testing.T, requests chan botCall, what string) {
	t.Helper()
	select {
	case call := <-requests:
		t.Fatalf("an unexpected %s: %s", what, call.body)
	case <-time.After(150 * time.Millisecond):
	}
}

// webhookTestServer is a server that accepts internal webhook urls and
// retries at once, with the extension bot robo, whose own in-process
// connection stays open, as the server calls a webhook whatever
// connections its account has open (§4.9.4), and a service token that
// signs in as it.
func webhookTestServer(t *testing.T, configure ...func(*Config)) (*Server, *httptest.Server, *Bot, *Host, string) {
	t.Helper()
	var bot *Bot
	var host *Host
	config := extensionConfig(testExtension{"bots", func(r *Registrar) error {
		host = r.Host
		var err error
		bot, err = r.Bot("robo", BotOptions{Name: "Robo"})
		return err
	}})
	config.AllowInsecurePush = true
	for _, f := range configure {
		f(&config)
	}
	app, httpServer := newTestServer(t, config)
	app.hookRetry = []time.Duration{0, 10 * time.Millisecond, 10 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	issued, err := bot.IssueToken(ctx, ServiceTokenOptions{Name: "webhook bot", Lifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return app, httpServer, bot, host, issued.Token
}

// signInBot connects as the bot with its service token, and returns the
// connection and its server frame's push.webhook.
func signInBot(t *testing.T, httpServer *httptest.Server, token string) (*testClient, map[string]any) {
	t.Helper()
	c, frame := dialRaw(t, httpServer)
	for _, violation := range conformance.ValidateSchema(frame, "ServerFrame") {
		t.Errorf("server frame: %s", violation)
	}
	c.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": token})
	c.userID = "robo"
	c.drain(t)
	config, _ := frame["params"].(map[string]any)["push"].(map[string]any)["webhook"].(map[string]any)
	return c, config
}

// registerHook registers a webhook at the bot's path, and tells the bot its
// endpoint_id.
func registerHook(t *testing.T, c *testClient, bot *testBot, path string, more map[string]any) map[string]any {
	t.Helper()
	params := map[string]any{"kind": "webhook", "url": bot.URL + path}
	maps.Copy(params, more)
	// Request ids deduplicate across the bot's connections (§1.2): each
	// registration has its own.
	result := c.result(t, "push_register", "hook-"+strconv.FormatInt(time.Now().UnixNano(), 36), params)
	for _, violation := range conformance.ValidateSchema(result, "PushRegisterResult") {
		t.Errorf("push_register result: %s", violation)
	}
	bot.serveAs(path, result["endpoint_id"].(string))
	return result
}

// hookState is the state of the webhook with the endpoint ID, "" when it is
// gone.
func hookState(app *Server, endpointID string) (state, problem string) {
	app.mu.RLock()
	defer app.mu.RUnlock()
	if p := app.pushes.Endpoint(endpointID); p != nil {
		return p.StateReason()
	}
	return "", ""
}

// waitHook waits for a webhook's state.
func waitHook(t *testing.T, app *Server, endpointID, want string) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		state, problem := hookState(app, endpointID)
		if state == want {
			return problem
		}
		if time.Now().After(deadline) {
			t.Fatalf("webhook %s is %q (%s), not %q", endpointID, state, problem, want)
		}
	}
}

// keysOf lists an object's keys, sorted.
func keysOf(value any) []string {
	object, _ := value.(map[string]any)
	return slices.Sorted(maps.Keys(object))
}

// A bot registers its webhook, which the server verifies before it calls
// (§4.9.4), then calls it, signed, with what wakes it, and runs the frames
// of its answer as the bot.
func TestWebhookCallsABot(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	if !reflect.DeepEqual(config["triggers"], []any{"mentions", "replies", "private", "joined", "reactions", "records"}) || !reflect.DeepEqual(config["modes"], []any{"full", "thin"}) {
		t.Fatalf("server.push.webhook: %#v", config)
	}
	bot := newTestBot(t, config["signature_keys"].([]any))

	// The result carries the endpoint_id, which has no dot, and the state;
	// the verification comes after it, signed, with only server and you.
	result := registerHook(t, robo, bot, "/apron", nil)
	endpointID := result["endpoint_id"].(string)
	if strings.Contains(endpointID, ".") || !strings.HasPrefix(endpointID, "wh_") || result["state"] != "verifying" || len(result) != 2 {
		t.Fatalf("push_register result: %#v", result)
	}
	verification := next(t, bot.verifications, "verification")
	if keysOf(verification.params) == nil || !reflect.DeepEqual(keysOf(verification.params), []string{"server", "you"}) || verification.frame["method"] != "webhook" {
		t.Fatalf("verification: %s", verification.body)
	}
	if you := verification.params["you"].(map[string]any); verification.params["server"] != wsURL(httpServer) || you["user_id"] != "robo" || !reflect.DeepEqual(you["roles"], []any{"bot"}) {
		t.Fatalf("verification: %s", verification.body)
	}
	waitHook(t, app, endpointID, "on")
	// Registering again keeps the endpoint_id, says the state, and verifies
	// no more once the url passed.
	again := registerHook(t, robo, bot, "/apron", nil)
	if again["endpoint_id"] != endpointID || again["state"] != "on" {
		t.Fatalf("registered again: %#v", again)
	}
	none(t, bot.verifications, "verification")

	// The bot stays connected, over its service token and in process,
	// which gets the records too: the server calls all the same (§4.9.4).
	// Text alone mentions nobody; body.mentions does.
	alice := dialTestClient(t, httpServer)
	save(t, alice, "text", map[string]any{"body": map[string]any{"text": "@robo are you there?"}})
	none(t, bot.calls, "call")
	bot.answer("/apron", botAnswer{status: http.StatusOK, header: map[string]string{"Content-Type": "application/jsonl"}})
	mentionID, _ := save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo weather?", "mentions": []any{"robo"}}})
	call := next(t, bot.calls, "call")
	p := call.params
	if !strings.HasPrefix(call.header.Get("webhook-id"), "msg_") || p["attempt"] != float64(1) || p["server"] != wsURL(httpServer) {
		t.Fatalf("call: %v %s", call.header, call.body)
	}
	// Stats counts the call once it is answered, as a webhook delivery
	// sent.
	for deadline := time.Now().Add(5 * time.Second); app.Stats().Pushes["webhook"].Sent != 1; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("pushes %+v", app.Stats().Pushes)
		}
	}
	// It carries the message as a history result does, its from as
	// recorded; every trigger it matches, also those the registration did
	// not choose (§4.9.4); the room; the complete current object of the
	// user it refers to, every field the server publishes, those empty as
	// their empty values, roles included; and a token that signs in. No
	// earlier call carried a log_id: since is absent.
	messages := p["messages"].([]any)
	message := messages[0].(map[string]any)
	if len(messages) != 1 || message["message_id"] != mentionID || message["log_id"] != mentionID || p["first_log_id"] != mentionID || p["last_log_id"] != mentionID {
		t.Fatalf("messages: %s", call.body)
	}
	if from := message["from"]; !reflect.DeepEqual(from, map[string]any{"user_id": alice.userID}) {
		t.Fatalf("from: %#v", from)
	}
	if !reflect.DeepEqual(p["matches"], []any{map[string]any{"message_id": mentionID, "triggers": []any{"mentions", "joined", "records"}}}) {
		t.Fatalf("matches: %#v", p["matches"])
	}
	if rooms := p["rooms"].([]any); len(rooms) != 1 || rooms[0].(map[string]any)["room_id"] != "general" {
		t.Fatalf("rooms: %#v", p["rooms"])
	}
	if users := p["users"]; !reflect.DeepEqual(users, []any{map[string]any{"user_id": alice.userID, "name": "", "avatar": "", "roles": []any{}, "status": "online", "ext": map[string]any{}}}) {
		t.Fatalf("users: %#v", users)
	}
	if you := p["you"]; !reflect.DeepEqual(you, map[string]any{"user_id": "robo", "name": "Robo", "avatar": "", "roles": []any{"bot"}, "status": "online", "ext": map[string]any{}}) {
		t.Fatalf("you: %#v", you)
	}
	if _, has := p["since"]; has {
		t.Fatalf("since without an earlier call: %#v", p["since"])
	}
	expires, _ := strconv.ParseInt(p["token_expires"].(string), 10, 64)
	if until := time.Until(time.UnixMilli(expires)); !strings.HasPrefix(p["token"].(string), webhook.TokenPrefix) || until < 14*time.Minute || until > 15*time.Minute {
		t.Fatalf("token %v, expires in %v", p["token"], until)
	}
	robo.drain(t)
	_ = robo.ws.CloseNow()

	// The call's token signs in as the bot, with no token of its own, and
	// allows only what §4.9.4 lists: posting, reacting, typing, reading
	// history, and leaving, listing the bot's rooms, and me. Its refusals
	// say "<method>: " and why, for a program.
	back, _ := dialRaw(t, httpServer)
	auth := back.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": p["token"]})
	if _, has := auth["token"]; has || auth["you"].(map[string]any)["user_id"] != "robo" {
		t.Fatalf("auth with the call's token: %#v", auth)
	}
	back.userID = "robo"
	back.drain(t)
	back.result(t, "history", "read", map[string]any{"room_id": "general", "limit": 5})
	back.result(t, "room_list", "list", map[string]any{"filter": "joined"})
	if me := back.result(t, "me", "me", map[string]any{}); me["you"].(map[string]any)["user_id"] != "robo" {
		t.Fatalf("me: %#v", me)
	}
	for method, params := range map[string]map[string]any{
		"room_join":     {"room_id": "general"},
		"room_set":      {"room_id": "general", "title": "Mine"},
		"push_register": {"kind": "webhook", "url": bot.URL + "/other"},
		"auth":          {"scheme": "guest"},
	} {
		refused := back.call(t, method, "refused-"+method, params)["error"].(map[string]any)
		if refused["code"] != float64(CodeDenied) || refused["message"] != method+": not allowed with a webhook token" {
			t.Fatalf("%s with the call's token: %#v", method, refused)
		}
	}
	reply, _ := save(t, back, "reply", map[string]any{"body": map[string]any{"text": "Sunny"}, "reply_to": map[string]any{"message_id": mentionID}})
	alice.notification(t, "message")

	// A reply to the bot's message calls while the connection signed in
	// with the call's token is open, with the reply's reply_to as a full
	// snapshot, and since, where the last call ended; the answer's frames
	// run as the bot, in order.
	frames := `{"method":"reactions","id":"r-x","params":{"message_id":"MID","emojis":["👀"]}}` + "\n" +
		`{"method":"activity","params":{"room_id":"general","typing":3}}` + "\n\n" +
		`{"method":"message","id":"a-x","params":{"room_id":"general","body":{"text":"Rain tomorrow"},"reply_to":{"message_id":"MID"}}}` + "\n"
	replyToBot, _ := save(t, alice, "reply-to-bot", map[string]any{"body": map[string]any{"text": "and tomorrow?"}, "reply_to": map[string]any{"message_id": reply}})
	call = next(t, bot.calls, "call")
	_ = back.ws.CloseNow()
	p = call.params
	if p["since"] != mentionID || !reflect.DeepEqual(p["matches"], []any{map[string]any{"message_id": replyToBot, "triggers": []any{"replies", "joined", "records"}}}) {
		t.Fatalf("since %v, matches %v", p["since"], p["matches"])
	}
	snapshot := p["messages"].([]any)[0].(map[string]any)["reply_to"].(map[string]any)
	if snapshot["message_id"] != reply || snapshot["log_id"] != reply || snapshot["body"].(map[string]any)["text"] != "Sunny" || !reflect.DeepEqual(snapshot["from"], map[string]any{"user_id": "robo", "name": "Robo"}) {
		t.Fatalf("reply_to: %#v", snapshot)
	}
	// This call was answered 202: nothing ran. The next one runs frames.
	bot.answer("/apron", botAnswer{status: http.StatusOK, body: strings.ReplaceAll(frames, "MID", replyToBot)})
	again2, _ := save(t, alice, "mention-again", map[string]any{"body": map[string]any{"text": "@robo?", "mentions": []any{"robo"}}})
	next(t, bot.calls, "call")
	_ = again2
	alice.notification(t, "reactions")
	alice.notification(t, "activity")
	posted := alice.notification(t, "message")
	if posted["from"].(map[string]any)["user_id"] != "robo" || posted["body"].(map[string]any)["text"] != "Rain tomorrow" {
		t.Fatalf("the answer's message: %#v", posted)
	}
	// The same frames again are duplicates (§1.2): nothing posts twice. A
	// frame the token does not allow fails, which an error call reports
	// right after (§4.9.4), signed, with a webhook-id of its own, and only
	// server, you, and errors; the registration's reason does not record it:
	// it says only why deliveries fail (§4.9.1).
	bot.answer("/apron", botAnswer{status: http.StatusOK, body: strings.ReplaceAll(frames, "MID", replyToBot) + `{"method":"room_set","id":"x-1","params":{"room_id":"general","title":"Mine"}}` + "\n"})
	save(t, alice, "mention-third", map[string]any{"body": map[string]any{"text": "@robo!", "mentions": []any{"robo"}}})
	third := next(t, bot.calls, "call")
	errorCall := next(t, bot.calls, "error call")
	if !reflect.DeepEqual(keysOf(errorCall.params), []string{"errors", "server", "you"}) || errorCall.params["server"] != wsURL(httpServer) ||
		errorCall.header.Get("webhook-id") == third.header.Get("webhook-id") || !strings.HasPrefix(errorCall.header.Get("webhook-id"), "msg_") {
		t.Fatalf("error call: %v %s", errorCall.header, errorCall.body)
	}
	if errs := errorCall.params["errors"]; !reflect.DeepEqual(errs, []any{map[string]any{"id": "x-1", "error": map[string]any{"code": float64(CodeDenied), "message": "room_set: not allowed with a webhook token"}}}) {
		t.Fatalf("errors: %#v", errs)
	}
	alice.notification(t, "activity")
	alice.expectQuiet(t)
	robo, _ = signInBot(t, httpServer, token)
	if result := registerHook(t, robo, bot, "/apron", nil); !reflect.DeepEqual(result, map[string]any{"endpoint_id": endpointID, "state": "on"}) {
		t.Fatalf("result after a refused frame: %#v", result)
	}
}

// A response's frames may leave a room, as the call's token allows
// (§4.9.4): the leave, a change to the bot's own membership, calls the
// webhook in turn. A pause closes a connection the call's token signed
// in, saying why for a program.
func TestWebhookResponseLeavesARoom(t *testing.T) {
	app, httpServer, _, host, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	robo.drain(t)
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	side, _ := saveRoom(t, alice, "side", map[string]any{"title": "Side"})
	// The answers are queued before the calls, as the bot reads its next
	// answer only after the test sees a call.
	bot.answer("/apron", botAnswer{status: http.StatusAccepted},
		botAnswer{status: http.StatusOK, body: `{"method":"room_leave","id":"leave","params":{"room_id":"` + side + `"}}`})
	alice.request(t, "room_join", "add-robo", map[string]any{"room_id": side, "user_id": "robo"})
	if call := next(t, bot.calls, "joined call"); len(call.params["joined"].([]any)) != 1 {
		t.Fatalf("joined call: %s", call.body)
	}
	save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo leave", "mentions": []any{"robo"}}})
	next(t, bot.calls, "call")
	left := next(t, bot.calls, "left call")
	if !reflect.DeepEqual(left.params["left"], []any{map[string]any{"room_id": side}}) || left.params["errors"] != nil {
		t.Fatalf("left call: %s", left.body)
	}
	none(t, bot.calls, "error call")

	back, _ := dialRaw(t, httpServer)
	back.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": left.params["token"]})
	back.userID = "robo"
	back.drain(t)
	host.PauseWebhook("robo", endpointID, true)
	for {
		frame := back.read(t)
		if failure, ok := frame["error"].(map[string]any); ok {
			if failure["message"] != "token: the webhook was paused" || frame["id"] != nil {
				t.Fatalf("closed with %#v", frame)
			}
			break
		}
	}
	other, _ := dialRaw(t, httpServer)
	if failure := other.call(t, "auth", "stale", map[string]any{"scheme": "token", "token": left.params["token"]})["error"].(map[string]any); failure["message"] != "auth: the webhook token is not valid, or expired" {
		t.Fatalf("auth with a paused webhook's token: %#v", failure)
	}
}

// A pause closes the connection a call's answer runs its frames on, which
// is none of the bot's connections, as it closes those its call tokens
// signed in: the answer's frames that still wait do not run.
func TestWebhookPauseStopsAnAnswer(t *testing.T) {
	// A filter holds the answer's first frame until the test lets it go.
	entered, release := make(chan struct{}, 1), make(chan struct{})
	hold := testExtension{"hold", func(r *Registrar) error {
		r.FilterMessage(func(ctx context.Context, d *Draft) error {
			if d.Body.Text == "held" {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return nil
		})
		return nil
	}}
	app, httpServer, _, host, token := webhookTestServer(t, func(c *Config) { c.Extensions = c.Extensions.Add(hold) })
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	robo.drain(t)
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	bot.answer("/apron", botAnswer{status: http.StatusOK, body: `{"method":"message","id":"held","params":{"room_id":"general","body":{"text":"held"}}}` + "\n" +
		`{"method":"message","id":"after","params":{"room_id":"general","body":{"text":"after the pause"}}}` + "\n"})
	save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	next(t, bot.calls, "call")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the answer's first frame did not run")
	}
	app.mu.RLock()
	h := app.hooks[endpointID]
	app.mu.RUnlock()
	host.PauseWebhook("robo", endpointID, true)
	close(release)
	// Once the answer is over, nothing calls the webhook.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		app.mu.RLock()
		running := h.running
		app.mu.RUnlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the answer did not end")
		}
	}
	for _, frame := range alice.drain(t) {
		if params, _ := frame["params"].(map[string]any); frame["method"] == "message" && params["body"].(map[string]any)["text"] == "after the pause" {
			t.Fatalf("an answer's frame ran after a pause: %#v", frame)
		}
	}
	none(t, bot.calls, "error call")
}

// After a response whose requests fail, or that holds a line that is not
// a frame, the server sends an error call (§4.9.4): each failed request's
// error reply with its id, with the message any connection gets; one
// without an id for each line that is not a frame; and a refusal for each
// request past the frames the response may run, at least two and two for
// each message the call carries. Notifications get none. Whitespace lines
// are skipped. The error call is not retried, its response is ignored,
// and it neither carries since nor moves it.
func TestWebhookErrorCalls(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	// The error a connection gets for a save of a message that never was.
	nowhere := map[string]any{"room_id": "general", "message_id": "1", "body": map[string]any{"text": "lost"}}
	direct := robo.call(t, "message", "direct", nowhere)["error"]
	robo.drain(t)
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	mention := func(id string) string {
		t.Helper()
		messageID, _ := save(t, alice, id, map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
		return messageID
	}

	// A call that carries one message runs 10 + 2 frames.
	limit := maxAnswerFrames + answerFramesPerRecord
	lines := []string{
		`not json`,
		`{"x":1}`,
		`{"method":"message","id":5,"params":{}}`,
		"   \r",
		`{"method":"message","id":"bad-room","params":` + string(encodeJSON(nowhere)) + `}`,
		`{"method":"activity","params":{"room_id":"nowhere","typing":3}}`,
	}
	for i := range limit - 2 {
		lines = append(lines, `{"method":"history","id":"h-`+strconv.Itoa(i)+`","params":{"room_id":"general","limit":1}}`)
	}
	lines = append(lines,
		`{"method":"message","id":"late","params":{"room_id":"general","body":{"text":"too late"}}}`,
		`{"method":"activity","params":{"room_id":"general","typing":3}}`,
	)
	// The answers are queued before the calls, as the bot reads its next
	// answer only after the test sees a call. The error call is answered
	// 500, with frames: it is not retried, and its frames do not run.
	bot.answer("/apron", botAnswer{status: http.StatusOK, body: strings.Join(lines, "\n")},
		botAnswer{status: http.StatusInternalServerError, body: `{"method":"message","id":"ignored","params":{"room_id":"general","body":{"text":"ignored"}}}`},
		botAnswer{status: http.StatusAccepted},
		botAnswer{status: http.StatusOK, body: strings.Repeat(" ", webhook.MaxAnswerBytes+1)},
		botAnswer{status: http.StatusNoContent},
		botAnswer{status: http.StatusOK, body: `{"method":"history","id":"fine","params":{"room_id":"general","limit":1}}` + "\r\n\r\n"})
	first := mention("first")
	call := next(t, bot.calls, "call")
	if call.params["last_log_id"] != first {
		t.Fatalf("call: %s", call.body)
	}
	errorCall := next(t, bot.calls, "error call")
	want := []any{
		map[string]any{"error": map[string]any{"code": float64(CodeParseError), "message": "response: line 1 is not a frame"}},
		map[string]any{"error": map[string]any{"code": float64(CodeInvalidRequest), "message": "response: line 2 is not a frame"}},
		map[string]any{"error": map[string]any{"code": float64(CodeInvalidRequest), "message": "response: line 3 is not a frame"}},
		map[string]any{"id": "bad-room", "error": direct},
		map[string]any{"id": "late", "error": map[string]any{"code": float64(CodeDenied), "message": "message: past the " + strconv.Itoa(limit) + " frames this response may run"}},
	}
	if !reflect.DeepEqual(errorCall.params["errors"], want) || !reflect.DeepEqual(keysOf(errorCall.params), []string{"errors", "server", "you"}) {
		t.Fatalf("error call: %s, want errors %v", errorCall.body, want)
	}
	none(t, bot.calls, "retry of an error call")
	alice.expectQuiet(t)
	if state, reason := hookState(app, endpointID); state != "on" || reason != "" {
		t.Fatalf("after an error call: %s, %q", state, reason)
	}
	// The next call's since is where the call before the error call ended.
	mention("next")
	if call := next(t, bot.calls, "call"); call.params["since"] != first {
		t.Fatalf("since after an error call: %v, want %s", call.params["since"], first)
	}

	// A response over the bytes that are read runs nothing: the error call
	// says so, without an id.
	mention("large")
	next(t, bot.calls, "call")
	errorCall = next(t, bot.calls, "error call")
	if errs := errorCall.params["errors"].([]any); len(errs) != 1 || errs[0].(map[string]any)["id"] != nil || errs[0].(map[string]any)["error"].(map[string]any)["code"] != float64(CodeTooLarge) {
		t.Fatalf("error call of a large response: %s", errorCall.body)
	}
	// A response whose frames all work has no error call.
	mention("fine")
	next(t, bot.calls, "call")
	none(t, bot.calls, "error call")
}

// Who may register a webhook, and with what (§4.9.1, §4.9.2): only an
// account with the role bot, here, not a guest nor another account;
// triggers with none the server supports
// is invalid_params, as is a mode other than full and thin, knock, the
// stored name of thin, included; one registration for each url, of any
// kind.
func TestWebhookRegistration(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t, func(c *Config) { c.WebAuthn = testWebAuthn(t) })
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	guest := dialTestClient(t, httpServer)
	person, _ := passkeyAccount(t, httpServer)
	robo.drain(t)
	guest.drain(t)
	guest.expectError(t, "push_register", "guest", map[string]any{"kind": "webhook", "url": bot.URL + "/g"}, CodeDenied)
	// So is an account without the role bot, with text for its person.
	refused := person.call(t, "push_register", "person", map[string]any{"kind": "webhook", "url": bot.URL + "/p"})
	if failure, _ := refused["error"].(map[string]any); failure["code"] != float64(CodeDenied) || failure["message"] != webhookDenied {
		t.Fatalf("an account without the role bot: %#v", refused)
	}
	for i, params := range []map[string]any{
		{"kind": "webhook", "url": bot.URL + "/a", "triggers": []any{}},
		{"kind": "webhook", "url": bot.URL + "/a", "triggers": []any{"unknown", "ext:later"}},
		{"kind": "webhook", "url": bot.URL + "/a", "triggers": "mentions"},
		{"kind": "webhook", "url": bot.URL + "/a", "mode": "jsonl"},
		{"kind": "webhook", "url": bot.URL + "/a", "mode": "knock"},
		{"kind": "webhook", "url": bot.URL + "/a", "mode": 5},
		{"kind": "webhook", "url": "ftp://bot.example/a"},
	} {
		robo.expectError(t, "push_register", "bad-"+strconv.Itoa(i), params, CodeInvalidParams)
	}
	none(t, bot.verifications, "verification")
	// A service token's connection registers only a webhook.
	robo.expectError(t, "push_register", "webpush", webpushParams(t, bot.URL+"/a"), CodeDenied)

	// Unknown triggers are ignored; without triggers, the defaults are
	// mentions, replies, and private (§4.9.2).
	defaults := registerHook(t, robo, bot, "/defaults", nil)
	next(t, bot.verifications, "verification")
	thin := registerHook(t, robo, bot, "/thin", map[string]any{"triggers": []any{"records", "ext:later"}, "mode": "thin"})
	next(t, bot.verifications, "verification")
	app.mu.RLock()
	d, k := app.pushes.Endpoint(defaults["endpoint_id"].(string)), app.pushes.Endpoint(thin["endpoint_id"].(string))
	app.mu.RUnlock()
	if d.Triggers != triggerMentions|triggerReplies|triggerPrivate || d.Mode != "full" || k.Triggers != triggerRecords || k.Mode != "thin" || d.EndpointID == k.EndpointID {
		t.Fatalf("registrations: %#v %#v", d, k)
	}
	// Registering again while verifying verifies again, keeping the
	// endpoint_id.
	bot.refuseChallenges("/slow", true)
	slow := registerHook(t, robo, bot, "/slow", nil)
	next(t, bot.verifications, "verification")
	again := registerHook(t, robo, bot, "/slow", map[string]any{"triggers": []any{"joined"}})
	if again["endpoint_id"] != slow["endpoint_id"] || again["state"] != "verifying" {
		t.Fatalf("registered again: %#v", again)
	}
	next(t, bot.verifications, "verification")

	// One registration for each url, of any kind: a webhook replaces the
	// caller's webpush registration of its url, and push_unregister
	// removes it.
	owner := addAccount(t, app, "owner", guest, robo)
	addPush(app, owner, pushRegistration{URL: bot.URL + "/shared", Triggers: defaultTriggers})
	robo.result(t, "push_unregister", "gone", map[string]any{"url": bot.URL + "/defaults"})
	if state, _ := hookState(app, d.EndpointID); state != "" {
		t.Fatalf("an unregistered webhook is %s", state)
	}
	app.mu.Lock()
	robot := app.users.Get("robo")
	addPushLocked := func(p pushRegistration) {
		p.User = robot.id
		app.pushes.Add(&p)
	}
	addPushLocked(pushRegistration{Kind: "webpush", URL: bot.URL + "/mixed", Keys: newTestKeys(), Triggers: defaultTriggers, Renewed: time.Now()})
	app.unlock()
	mixed := registerHook(t, robo, bot, "/mixed", nil)
	app.mu.RLock()
	kind, count := app.pushes.Get("robo", bot.URL+"/mixed").Kind, app.pushes.Count("owner")
	app.mu.RUnlock()
	if kind != "webhook" || mixed["state"] != "verifying" || count != 1 {
		t.Fatalf("kind %s, state %v, owner's %d", kind, mixed["state"], count)
	}
}

// A verification that keeps failing makes the webhook failing, with a
// reason; registering again verifies again, and the webhook stays failing
// until the url passes (§4.9.1, §4.9.4). A url that answers 410 loses its
// registration (§4.9.1).
func TestWebhookVerificationFails(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	bot.refuseChallenges("/apron", true)
	result := registerHook(t, robo, bot, "/apron", nil)
	endpointID := result["endpoint_id"].(string)
	for range len(app.hookRetry) + 1 {
		next(t, bot.verifications, "verification")
	}
	if problem := waitHook(t, app, endpointID, "failing"); problem != "verification: no webhook-challenge-response in the answer" {
		t.Fatalf("reason: %q", problem)
	}
	none(t, bot.verifications, "verification")
	// While it never passed, nothing calls it.
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	none(t, bot.calls, "call")
	robo, _ = signInBot(t, httpServer, token)
	bot.refuseChallenges("/apron", false)
	again := registerHook(t, robo, bot, "/apron", nil)
	if again["endpoint_id"] != endpointID || again["state"] != "failing" || again["reason"] != "verification: no webhook-challenge-response in the answer" {
		t.Fatalf("registered again: %#v", again)
	}
	next(t, bot.verifications, "verification")
	// Once it passes, it is on, with no reason.
	if problem := waitHook(t, app, endpointID, "on"); problem != "" {
		t.Fatalf("reason once on: %q", problem)
	}
	if again := registerHook(t, robo, bot, "/apron", nil); !reflect.DeepEqual(again, map[string]any{"endpoint_id": endpointID, "state": "on"}) {
		t.Fatalf("registered once on: %#v", again)
	}
	// A url that answers a verification 410 is removed.
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) }))
	defer gone.Close()
	removed := robo.result(t, "push_register", "gone", map[string]any{"kind": "webhook", "url": gone.URL + "/x"})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if state, _ := hookState(app, removed["endpoint_id"].(string)); state == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a url that answered 410 kept its registration")
		}
	}
}

// Registering again while the url is verifying starts a new verification,
// which replaces the one the server is still retrying (§4.9.4): the older
// gives up, and only the newer retries. Each verification knows its own
// number from when it started, under the server's lock, not from when its
// goroutine runs, which the race detector checks.
func TestWebhookVerificationReplaced(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	bot.refuseChallenges("/apron", true)
	// verifications counts the verifications that come until none has for
	// a while.
	verifications := func() int {
		t.Helper()
		n := 0
		for {
			select {
			case <-bot.verifications:
				n++
			case <-time.After(300 * time.Millisecond):
				return n
			}
		}
	}
	// Two registrations in quick succession, both sent before either
	// result. The bot answers no verification before it knows the
	// endpoint_id, so the first is still out when the second comes.
	params := map[string]any{"kind": "webhook", "url": bot.URL + "/apron"}
	robo.write(t, map[string]any{"method": "push_register", "id": "first", "params": params})
	robo.write(t, map[string]any{"method": "push_register", "id": "second", "params": params})
	var endpointID string
	for replies := 0; replies < 2; {
		frame := robo.read(t)
		if frame["id"] != "first" && frame["id"] != "second" {
			continue
		}
		replies++
		result, _ := frame["result"].(map[string]any)
		if result["state"] != "verifying" || (endpointID != "" && result["endpoint_id"] != endpointID) {
			t.Fatalf("push_register: %#v", frame)
		}
		endpointID = result["endpoint_id"].(string)
	}
	bot.serveAs("/apron", endpointID)
	// The newer makes every attempt; the older at most the one it had out.
	attempts := len(app.hookRetry) + 1
	if n := verifications(); n < attempts || n > attempts+1 {
		t.Fatalf("%d verifications, want %d of the newer and at most 1 of the older", n, attempts)
	}
	waitHook(t, app, endpointID, "failing")

	// Two verifications started under one hold of the lock, as two
	// registrations that come together start them: the older has not run
	// yet when the newer is numbered, so it sends nothing.
	app.mu.Lock()
	p := app.pushes.Endpoint(endpointID)
	app.verifyWebhookLocked(p)
	app.verifyWebhookLocked(p)
	app.unlock()
	if n := verifications(); n != attempts {
		t.Fatalf("%d verifications, want %d of the newer alone", n, attempts)
	}
}

// A call that fails is retried with the same webhook-id while the url
// times out or answers 429 or 5xx; one answered 4xx is not. Once the server
// gives up the webhook is failing, with the reason, which alone does not
// stop calls; after failing for long enough they stop, and the webhook is
// paused, with the reason, until the bot registers again (§4.9.1). A 410
// removes the registration.
func TestWebhookCallFailures(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	mention := func(id string) string {
		t.Helper()
		messageID, _ := save(t, alice, id, map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
		return messageID
	}

	bot.answer("/apron", botAnswer{status: 500}, botAnswer{status: 429, header: map[string]string{"Retry-After": "0"}}, botAnswer{status: 503}, botAnswer{status: 200})
	mention("retried")
	var ids []string
	for i := range 4 {
		call := next(t, bot.calls, "attempt")
		if call.params["attempt"] != float64(i+1) {
			t.Fatalf("attempt %v, want %d", call.params["attempt"], i+1)
		}
		ids = append(ids, call.header.Get("webhook-id"))
	}
	if ids[0] != ids[1] || ids[1] != ids[2] || ids[2] != ids[3] {
		t.Fatalf("webhook-ids of the retries: %v", ids)
	}
	waitHook(t, app, endpointID, "on")

	bot.answer("/apron", botAnswer{status: 400})
	first := mention("refused")
	next(t, bot.calls, "call")
	if problem := waitHook(t, app, endpointID, "failing"); problem != "delivery: HTTP 400 from the URL" {
		t.Fatalf("reason: %q", problem)
	}
	none(t, bot.calls, "retry")
	// failing alone does not stop calls; a success turns it on, with no
	// reason.
	mention("after")
	call := next(t, bot.calls, "call")
	if call.params["since"] != first {
		t.Fatalf("since after a failed call: %v, want %s", call.params["since"], first)
	}
	if problem := waitHook(t, app, endpointID, "on"); problem != "" {
		t.Fatalf("reason after a success: %q", problem)
	}
	signedIn, _ := dialRaw(t, httpServer)
	signedIn.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": call.params["token"]})

	// Calls that fail for webhookStopAfter stop, and their tokens no longer
	// sign in, as with a pause.
	app.mu.Lock()
	app.hookStopAfter = 0
	app.unlock()
	bot.answer("/apron", botAnswer{status: 404})
	mention("stop")
	next(t, bot.calls, "call")
	if problem := waitHook(t, app, endpointID, "paused"); !strings.HasPrefix(problem, "delivery: HTTP 404 from the URL; ") || !strings.Contains(problem, "stopped") {
		t.Fatalf("reason once stopped: %q", problem)
	}
	mention("stopped")
	none(t, bot.calls, "call")
	expectClosed(t, signedIn)
	again, _ := dialRaw(t, httpServer)
	again.expectError(t, "auth", "auth", map[string]any{"scheme": "token", "token": call.params["token"]}, CodeDenied)
	// Registering again ends the stop: the webhook is failing until its url
	// passes the verification that starts.
	robo, _ = signInBot(t, httpServer, token)
	if result := registerHook(t, robo, bot, "/apron", nil); result["state"] != "failing" || !strings.HasPrefix(result["reason"].(string), "delivery: HTTP 404 from the URL") {
		t.Fatalf("registered again once stopped: %#v", result)
	}
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	bot.answer("/apron", botAnswer{status: http.StatusGone})
	mention("gone")
	next(t, bot.calls, "call")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if state, _ := hookState(app, endpointID); state == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a url that answered 410 kept its registration")
		}
	}
}

// A Retry-After longer than the server's own wait delays the retry
// (§4.9.4's 429 and 5xx), which repeats the call's records under the same
// webhook-id, with a webhook-timestamp and a token of its own.
func TestWebhookRetryAfter(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	// The server's own wait before the first retry is none (hookRetry).
	bot.answer("/apron", botAnswer{status: http.StatusServiceUnavailable, header: map[string]string{"Retry-After": "1"}})
	save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	first := next(t, bot.calls, "attempt")
	sent := time.Now()
	retry := next(t, bot.calls, "retry")
	if waited := time.Since(sent); waited < 900*time.Millisecond {
		t.Fatalf("the retry came after %v, not after Retry-After's second", waited)
	}
	stamp := func(call botCall) int64 {
		stamp, _ := strconv.ParseInt(call.header.Get("webhook-timestamp"), 10, 64)
		return stamp
	}
	if first.params["attempt"] != float64(1) || retry.params["attempt"] != float64(2) || first.header.Get("webhook-id") != retry.header.Get("webhook-id") {
		t.Fatalf("attempts %v and %v, webhook-ids %s and %s", first.params["attempt"], retry.params["attempt"], first.header.Get("webhook-id"), retry.header.Get("webhook-id"))
	}
	if stamp(retry) <= stamp(first) || retry.params["token"] == first.params["token"] {
		t.Fatalf("the retry's webhook-timestamp %d after %d, token the same: %v", stamp(retry), stamp(first), retry.params["token"] == first.params["token"])
	}
	for _, field := range []string{"first_log_id", "last_log_id", "messages", "matches", "rooms", "users", "since"} {
		if !reflect.DeepEqual(first.params[field], retry.params[field]) {
			t.Fatalf("%s: %v, then %v", field, first.params[field], retry.params[field])
		}
	}
	waitHook(t, app, endpointID, "on")
}

// Past maxWebhookQueue records waiting for a call, they are dropped, and
// the next call carries no since (§4.9.4), so that the bot reads history.
func TestWebhookQueueOverflow(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	// The first call is held, so that what comes after waits for it.
	arrived, hold := make(chan struct{}, 1), make(chan struct{})
	held := true
	release := func() {
		if held {
			held = false
			close(hold)
		}
	}
	defer release()
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-hold
		bot.serve(w, r)
	}))
	defer gate.Close()
	app.mu.Lock()
	p := app.pushes.Endpoint(endpointID)
	app.pushes.Remove(p)
	p.URL = gate.URL + "/apron"
	app.pushes.Add(p)
	app.unlock()
	mention := func(id string) string {
		t.Helper()
		messageID, _ := save(t, alice, id, map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
		return messageID
	}
	mention("held")
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("no call came")
	}
	// The queue is full: the rooms the bot left, which no record of its
	// own left, wait in it.
	app.mu.Lock()
	h := app.hooks[endpointID]
	for len(h.queue) < maxWebhookQueue {
		h.queue = append(h.queue, webhookItem{logID: app.log.Last(), left: "gone-" + strconv.Itoa(len(h.queue))})
	}
	app.unlock()
	overflow := mention("overflow")
	release()
	next(t, bot.calls, "held call")
	call := next(t, bot.calls, "call")
	messages, _ := call.params["messages"].([]any)
	if len(messages) != 1 || messages[0].(map[string]any)["message_id"] != overflow || call.params["left"] != nil || call.params["since"] != nil {
		t.Fatalf("the call after the queue was full: %s", call.body)
	}
	none(t, bot.calls, "call")
}

// A call's retries stop once its webhook is unregistered or paused: no
// attempt goes out after it, with a fresh token, and a retry that waits
// gives up then, not after its wait. A resumed webhook is called again at
// once, without since, as what came while it was paused was not sent.
func TestWebhookRetriesStopWhenGone(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	// A retry waits an hour, unless something ends the wait.
	app.hookRetry = []time.Duration{time.Hour, time.Hour, time.Hour}
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	alice := dialTestClient(t, httpServer)
	mention := func(id string) {
		t.Helper()
		save(t, alice, id, map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	}
	// failOnce answers the next call's first attempt 503, so that the call
	// waits to be retried, and returns the webhook's state.
	failOnce := func(path, endpointID, id string) *webhookState {
		t.Helper()
		bot.answer(path, botAnswer{status: http.StatusServiceUnavailable})
		mention(id)
		if call := next(t, bot.calls, "call"); call.params["attempt"] != float64(1) {
			t.Fatalf("attempt %v, want 1", call.params["attempt"])
		}
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.hooks[endpointID]
	}
	// idle waits until no goroutine calls the webhook: none waits to retry.
	idle := func(h *webhookState) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
			app.mu.RLock()
			running := h.running
			app.mu.RUnlock()
			if !running {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("a call still waits to be retried")
			}
		}
	}
	// register registers a webhook at a path of its own, as the bot answers
	// a verification for the endpoint_id it knows of the path.
	register := func(path string) string {
		t.Helper()
		robo.drain(t)
		endpointID := registerHook(t, robo, bot, path, nil)["endpoint_id"].(string)
		next(t, bot.verifications, "verification")
		waitHook(t, app, endpointID, "on")
		return endpointID
	}

	// push_unregister after the first attempt failed.
	h := failOnce("/unregistered", register("/unregistered"), "unregistered")
	robo.drain(t)
	robo.result(t, "push_unregister", "unregister", map[string]any{"url": bot.URL + "/unregistered"})
	idle(h)
	none(t, bot.calls, "retry after push_unregister")

	// /webhook pause after the first attempt failed.
	endpointID := register("/paused")
	h = failOnce("/paused", endpointID, "paused")
	if _, reply := runCommand(t, robo, "/webhook pause"); reply["error"] != nil {
		t.Fatalf("/webhook pause: %#v", reply)
	}
	idle(h)
	none(t, bot.calls, "retry after /webhook pause")
	if _, reply := runCommand(t, robo, "/webhook resume"); reply["error"] != nil {
		t.Fatalf("/webhook resume: %#v", reply)
	}
	waitHook(t, app, endpointID, "on")
	mention("resumed")
	if call := next(t, bot.calls, "call"); call.params["attempt"] != float64(1) || call.params["since"] != nil {
		t.Fatalf("call after a resume: attempt %v, since %v", call.params["attempt"], call.params["since"])
	}
}

// records selects every record of the bot's rooms, its own included
// (§4.9.2); a thin call carries none of them, only latest_log_id (§4.9.4);
// joins and leaves always call. matches lists every trigger each message
// matches, the bot's own messages only records.
func TestWebhookRecordsAndThinCalls(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	full := registerHook(t, robo, bot, "/full", map[string]any{"triggers": []any{"records"}})["endpoint_id"].(string)
	thin := registerHook(t, robo, bot, "/thin", map[string]any{"triggers": []any{"mentions"}, "mode": "thin"})["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	next(t, bot.verifications, "verification")
	waitHook(t, app, full, "on")
	waitHook(t, app, thin, "on")
	robo.drain(t)
	alice := dialTestClient(t, httpServer)
	// Alice's join is a record of the bot's room.
	if call := next(t, bot.calls, "call"); call.path != "/full" || len(call.params["memberships"].([]any)) != 1 {
		t.Fatalf("join call: %s", call.body)
	}
	callsTo := func(n int) map[string]botCall {
		t.Helper()
		got := make(map[string]botCall)
		for range n {
			call := next(t, bot.calls, "call")
			got[call.path] = call
		}
		none(t, bot.calls, "call")
		return got
	}

	// A message that does not mention the bot reaches only records; its
	// matches are joined and records, as it is in a room the bot joined.
	id, _ := save(t, alice, "chatter", map[string]any{"body": map[string]any{"text": "chatter"}})
	got := callsTo(1)
	if call := got["/full"]; !reflect.DeepEqual(call.params["matches"], []any{map[string]any{"message_id": id, "triggers": []any{"joined", "records"}}}) ||
		len(call.params["messages"].([]any)) != 1 || call.params["messages"].([]any)[0].(map[string]any)["message_id"] != id {
		t.Fatalf("records call: %s", call.body)
	}
	// The bot's own message matches only records.
	robo.drain(t)
	own, _ := save(t, robo, "own", map[string]any{"body": map[string]any{"text": "@robo talks to itself", "mentions": []any{"robo"}}})
	alice.notification(t, "message")
	if call := callsTo(1)["/full"]; !reflect.DeepEqual(call.params["matches"], []any{map[string]any{"message_id": own, "triggers": []any{"records"}}}) {
		t.Fatalf("the bot's own message: %s", call.body)
	}
	_ = robo.ws.CloseNow()
	// A reaction and an edit are records too. Its from is as recorded, and
	// users holds the complete object of the user who reacted.
	alice.request(t, "reactions", "react", map[string]any{"message_id": id, "emojis": []any{"👍"}})
	if call := callsTo(1)["/full"]; len(call.params["reactions"].([]any)) != 1 ||
		!reflect.DeepEqual(call.params["reactions"].([]any)[0].(map[string]any)["reactions"].([]any)[0].(map[string]any)["from"], map[string]any{"user_id": alice.userID}) ||
		len(call.params["users"].([]any)) != 1 || !reflect.DeepEqual(keysOf(call.params["users"].([]any)[0]), []string{"avatar", "ext", "name", "roles", "status", "user_id"}) {
		t.Fatalf("reaction call: %s", call.body)
	}
	// A mention calls thin: no records, matches, or users; latest_log_id is
	// the newest record that matched, and rooms each room with such a
	// record, with only its room_id and latest_log_id. The full call lists
	// every trigger the message matches, mentions too, which that
	// registration did not choose.
	mention, _ := save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	got = callsTo(2)
	if call := got["/thin"]; call.params["latest_log_id"] != mention || !reflect.DeepEqual(keysOf(call.params), []string{"attempt", "latest_log_id", "rooms", "server", "token", "token_expires", "you"}) ||
		!reflect.DeepEqual(call.params["rooms"], []any{map[string]any{"room_id": "general", "latest_log_id": mention}}) {
		t.Fatalf("thin call: %s", call.body)
	}
	if call := got["/full"]; !reflect.DeepEqual(call.params["matches"], []any{map[string]any{"message_id": mention, "triggers": []any{"mentions", "joined", "records"}}}) {
		t.Fatalf("records call of a mention: %s", call.body)
	}
	// Being added to a room calls both: full with joined and the membership
	// record, thin with latest_log_id the membership record's, the newest
	// record that called it.
	ops, _ := saveRoom(t, alice, "ops", map[string]any{"title": "Ops", "private": true})
	callsTo(0)
	alice.request(t, "room_join", "add-robo", map[string]any{"room_id": ops, "user_id": "robo"})
	got = callsTo(2)
	joinedCall := got["/full"]
	if len(joinedCall.params["joined"].([]any)) != 1 || len(joinedCall.params["memberships"].([]any)) != 1 || joinedCall.params["joined"].([]any)[0].(map[string]any)["room_id"] != ops {
		t.Fatalf("joined call: %s", joinedCall.body)
	}
	// The membership record matched records and called as the bot's own
	// join: the call carries it once.
	join := joinedCall.params["memberships"].([]any)[0].(map[string]any)["log_id"]
	if joinedCall.params["first_log_id"] != join || joinedCall.params["last_log_id"] != join {
		t.Fatalf("joined call's bounds, whose membership is %v: %s", join, joinedCall.body)
	}
	if call := got["/thin"]; call.params["since"] != mention || call.params["latest_log_id"] != join ||
		!reflect.DeepEqual(call.params["rooms"], []any{map[string]any{"room_id": ops, "latest_log_id": join}}) {
		t.Fatalf("thin call of a join, whose membership is %v: %s", join, call.body)
	}
	// Its own records come too, under records.
	before := alice.drain(t)
	_ = before
	alice.request(t, "room_leave", "remove-robo", map[string]any{"room_id": ops, "user_id": "robo"})
	got = callsTo(2)
	if call := got["/full"]; !reflect.DeepEqual(call.params["left"], []any{map[string]any{"room_id": ops}}) || len(call.params["memberships"].([]any)) != 1 ||
		call.params["since"] != join || call.params["last_log_id"] != call.params["memberships"].([]any)[0].(map[string]any)["log_id"] {
		t.Fatalf("left call: %s", call.body)
	}
	// A thin call lists no room the bot no longer sees, such as the private
	// room it left.
	if call, leave := got["/thin"], got["/full"].params["last_log_id"]; call.params["latest_log_id"] != leave || call.params["rooms"] != nil {
		t.Fatalf("thin call of a leave, whose membership is %v: %s", leave, call.body)
	}
}

// A membership record that changes the bot's own membership always calls
// (§4.9.4): a full call carries it in memberships, as a history result
// does, without the trigger records, and its bounds cover it, so the next
// call's since is its log_id.
func TestWebhookOwnMembershipCalls(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", map[string]any{"triggers": []any{"mentions"}})["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	ops, _ := saveRoom(t, alice, "ops", map[string]any{"title": "Ops", "private": true})
	none(t, bot.calls, "call")
	// ownMembership checks that a call carries one membership record, of
	// the bot in the room, and is bounded by it, and returns its log_id.
	ownMembership := func(call botCall, what string) string {
		t.Helper()
		memberships, _ := call.params["memberships"].([]any)
		if len(memberships) != 1 {
			t.Fatalf("%s call's memberships: %s", what, call.body)
		}
		record := memberships[0].(map[string]any)
		logID, _ := record["log_id"].(string)
		members, _ := record["members"].([]any)
		if logID == "" || record["room_id"] != ops || len(members) != 1 || members[0].(map[string]any)["user"].(map[string]any)["user_id"] != "robo" {
			t.Fatalf("%s call's membership record: %s", what, call.body)
		}
		if call.params["first_log_id"] != logID || call.params["last_log_id"] != logID || call.params["messages"] != nil {
			t.Fatalf("%s call's bounds, whose membership is %s: %s", what, logID, call.body)
		}
		return logID
	}

	alice.request(t, "room_join", "add-robo", map[string]any{"room_id": ops, "user_id": "robo"})
	call := next(t, bot.calls, "call")
	if joined, _ := call.params["joined"].([]any); len(joined) != 1 || joined[0].(map[string]any)["room_id"] != ops || call.params["since"] != nil {
		t.Fatalf("joined call: %s", call.body)
	}
	join := ownMembership(call, "joined")
	none(t, bot.calls, "call")
	mention, _ := save(t, alice, "mention", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call"); call.params["since"] != join || call.params["last_log_id"] != mention {
		t.Fatalf("the call after the join, whose membership is %s: %s", join, call.body)
	}

	alice.request(t, "room_leave", "remove-robo", map[string]any{"room_id": ops, "user_id": "robo"})
	call = next(t, bot.calls, "call")
	if !reflect.DeepEqual(call.params["left"], []any{map[string]any{"room_id": ops}}) || call.params["since"] != mention {
		t.Fatalf("left call: %s", call.body)
	}
	leave := ownMembership(call, "left")
	none(t, bot.calls, "call")
	afterLeave, _ := save(t, alice, "after-leave", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call"); call.params["since"] != leave {
		t.Fatalf("the call after the leave, whose membership is %s: %s", leave, call.body)
	}

	// A join while the bot is connected over the network calls too, and
	// since chains as before (§4.9.4).
	robo, _ = signInBot(t, httpServer, token)
	alice.request(t, "room_join", "add-robo-again", map[string]any{"room_id": ops, "user_id": "robo"})
	call = next(t, bot.calls, "call")
	if joined, _ := call.params["joined"].([]any); len(joined) != 1 || call.params["since"] != afterLeave {
		t.Fatalf("joined call while connected, after %s: %s", afterLeave, call.body)
	}
	rejoin := ownMembership(call, "joined again")
	mention, _ = save(t, alice, "while-connected", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call"); call.params["since"] != rejoin || call.params["last_log_id"] != mention {
		t.Fatalf("the call while connected, after the join %s: %s", rejoin, call.body)
	}
	robo.drain(t)
	_ = robo.ws.CloseNow()
	none(t, bot.calls, "call")
}

// A webhook registered over a service token goes with the token, and
// moves to its replacement (recipes/bot.md); the owner pauses, resumes,
// and removes it (/webhook).
func TestWebhookOwnerControls(t *testing.T) {
	app, httpServer, robot, host, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")

	_, reply := runCommand(t, robo, "/webhook pause")
	if reply["error"] != nil {
		t.Fatalf("/webhook pause: %#v", reply)
	}
	if hooks := host.Webhooks("robo"); len(hooks) != 1 || hooks[0].State != "paused" || hooks[0].EndpointID != endpointID {
		t.Fatalf("webhooks: %#v", hooks)
	}
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	save(t, alice, "paused", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	none(t, bot.calls, "call")
	if !host.PauseWebhook("robo", endpointID, false) {
		t.Fatal("no webhook to resume")
	}
	// The mention while paused was not sent: the next call has no since
	// (§4.9.4). The one after has.
	resumed, _ := save(t, alice, "resumed", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call"); call.params["since"] != nil {
		t.Fatalf("since after a pause: %v", call.params["since"])
	}
	save(t, alice, "after-resume", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call"); call.params["since"] != resumed {
		t.Fatalf("since %v, want %s", call.params["since"], resumed)
	}
	// A call skipped for a limit leaves since out of the next, which counts
	// it in skipped.
	app.mu.Lock()
	h := app.hooks[endpointID]
	for range maxWebhookCallsPerDay - h.calls.Count(time.Now()) {
		h.calls.Accepted(time.Now())
	}
	app.unlock()
	save(t, alice, "over-the-limit", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	none(t, bot.calls, "call")
	app.mu.Lock()
	h.calls = push.Day{}
	app.unlock()
	save(t, alice, "next-day", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call"); call.params["since"] != nil || call.params["skipped"] != float64(1) {
		t.Fatalf("since %v, skipped %v after a skipped call", call.params["since"], call.params["skipped"])
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tokens := robot.ServiceTokens()
	rotated, err := robot.RotateToken(ctx, tokens[0].ID, 0, ServiceTokenOptions{Lifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := hookState(app, endpointID); state != "on" {
		t.Fatalf("after a rotation: %q", state)
	}
	if ok, err := robot.RevokeToken(ctx, rotated.ID); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if state, _ := hookState(app, endpointID); state != "" {
		t.Fatalf("after the token's revocation: %q", state)
	}
}

// The signing key the server made, and webhooks with their state, survive a
// restart; a configured key replaces the stored one, all configured keys
// sign, and a malformed one stops the server from starting. Without
// webhooks, server.push has none, and push_register refuses the kind.
func TestWebhookKeysAndRestart(t *testing.T) {
	memory := store.NewMemory()
	app, httpServer, stop := startWithStore(t, memory, t.TempDir())
	_, frame := dialRaw(t, httpServer)
	keys := frame["params"].(map[string]any)["push"].(map[string]any)["webhook"].(map[string]any)["signature_keys"]
	app.mu.Lock()
	u := newUserState("robo", "Robo")
	u.Owner, u.Bot = "~ext:bots", true
	app.users.Add(u)
	app.pushes.Add(&pushRegistration{User: "robo", Kind: "webhook", URL: "https://bot.example/apron", EndpointID: "wh_KEPT", Mode: "thin", Triggers: triggerRecords, Verified: true, Failing: true, Stopped: true, Reason: "delivery: HTTP 503 from the URL"})
	app.unlock()
	stop()
	app, httpServer, _ = startWithStore(t, memory, t.TempDir())
	_, frame = dialRaw(t, httpServer)
	if again := frame["params"].(map[string]any)["push"].(map[string]any)["webhook"].(map[string]any)["signature_keys"]; !reflect.DeepEqual(again, keys) {
		t.Fatalf("signature_keys changed across a restart: %v then %v", keys, again)
	}
	app.mu.RLock()
	kept := app.pushes.Endpoint("wh_KEPT")
	app.mu.RUnlock()
	if kept == nil {
		t.Fatal("no webhook after a restart")
	}
	if state, reason := kept.StateReason(); state != "paused" || reason != "delivery: HTTP 503 from the URL" || kept.Mode != "thin" || kept.Triggers != triggerRecords {
		t.Fatalf("webhook after a restart: %#v", kept)
	}

	current, _ := webhook.NewKey()
	old, _ := webhook.NewKey()
	config := DefaultConfig()
	config.WebhookSigningKeys = []string{current.String(), old.String()}
	_, configured := newTestServer(t, config)
	_, frame = dialRaw(t, configured)
	if got := frame["params"].(map[string]any)["push"].(map[string]any)["webhook"].(map[string]any)["signature_keys"]; !reflect.DeepEqual(got, []any{current.Public(), old.Public()}) {
		t.Fatalf("configured signature_keys: %v", got)
	}
	config.WebhookSigningKeys = []string{"whsk_nope"}
	if _, err := openTest(config); err == nil {
		t.Fatal("a malformed webhook key was accepted")
	}

	disabled := DefaultConfig()
	disabled.DisableWebhooks = true
	_, off := newTestServer(t, disabled)
	c, frame := dialRaw(t, off)
	if _, has := frame["params"].(map[string]any)["push"].(map[string]any)["webhook"]; has {
		t.Fatal("server.push offers webhook while disabled")
	}
	guestAuth(t, c)
	c.expectError(t, "push_register", "hook", map[string]any{"kind": "webhook", "url": "https://bot.example/apron"}, CodeInvalidParams)
}

// With webhooks disabled (Config.DisableWebhooks), the webhooks in the
// store stay, but the server neither calls nor verifies them, and their
// call tokens do not sign in. Enabled again, they are called again.
func TestWebhooksDisabledKeepTheirRegistrations(t *testing.T) {
	memory := store.NewMemory()
	app, httpServer, _, _, token := webhookTestServer(t, func(c *Config) { c.Store = memory })
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	on := registerHook(t, robo, bot, "/on", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, on, "on")
	// One that never passed a verification.
	bot.refuseChallenges("/never", true)
	never := registerHook(t, robo, bot, "/never", nil)["endpoint_id"].(string)
	for range len(app.hookRetry) + 1 {
		next(t, bot.verifications, "verification")
	}
	waitHook(t, app, never, "failing")
	bot.refuseChallenges("/never", false)
	shutdown(t, app)

	app, httpServer, _, host, _ := webhookTestServer(t, func(c *Config) { c.Store = memory; c.DisableWebhooks = true })
	for endpointID, want := range map[string]string{on: "on", never: "failing"} {
		if state, _ := hookState(app, endpointID); state != want {
			t.Fatalf("webhook %s is %q while disabled, want %q", endpointID, state, want)
		}
	}
	alice := dialTestClient(t, httpServer)
	save(t, alice, "disabled", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	none(t, bot.calls, "call while disabled")
	// A resume would verify the one that never passed.
	host.PauseWebhook("robo", never, true)
	host.PauseWebhook("robo", never, false)
	none(t, bot.verifications, "verification while disabled")
	minted := app.hookTokens.Mint(webhook.Grant{User: "robo", Endpoint: on, Expires: time.Now().Add(time.Minute)})
	c, _ := dialRaw(t, httpServer)
	if failure, _ := c.call(t, "auth", "auth", map[string]any{"scheme": "token", "token": minted})["error"].(map[string]any); failure["code"] != float64(CodeDenied) {
		t.Fatalf("auth with a call token while disabled: %#v", failure)
	}
	shutdown(t, app)

	app, httpServer, _, _, _ = webhookTestServer(t, func(c *Config) { c.Store = memory })
	waitHook(t, app, on, "on")
	alice = dialTestClient(t, httpServer)
	save(t, alice, "enabled", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	if call := next(t, bot.calls, "call once enabled"); call.path != "/on" || call.params["since"] != nil {
		t.Fatalf("call once enabled: %s %s", call.path, call.body)
	}
	none(t, bot.calls, "call")
}

// Records that come while a call is out ride in the next call, which
// stays within maxWebhookCallBytes by splitting them over several calls,
// each since where the last ended, in log_id order, none lost.
func TestWebhookCallsBatchAndSplit(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", map[string]any{"triggers": []any{"joined"}})["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	_ = robo.ws.CloseNow()
	// The first call is held while the rest are posted.
	hold := make(chan struct{})
	bot.mu.Lock()
	bot.answers["/apron"] = nil
	bot.mu.Unlock()
	held := false
	release := func() {
		if !held {
			held = true
			close(hold)
		}
	}
	defer release()
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hold
		bot.serve(w, r)
	}))
	defer gate.Close()
	// The webhook's url is the gate's, which passes requests on to the bot.
	app.mu.Lock()
	p := app.pushes.Endpoint(endpointID)
	app.pushes.Remove(p)
	p.URL = gate.URL + "/apron"
	app.pushes.Add(p)
	app.unlock()
	text := strings.Repeat("x", 20<<10)
	var posted []string
	for i := range 30 {
		id, _ := save(t, alice, "big-"+strconv.Itoa(i), map[string]any{"body": map[string]any{"text": text}})
		posted = append(posted, id)
	}
	release()
	var got []string
	since := ""
	for len(got) < len(posted) {
		call := next(t, bot.calls, "call")
		if len(call.body) > maxWebhookCallBytes {
			t.Fatalf("a call of %d bytes", len(call.body))
		}
		if s, _ := call.params["since"].(string); since != "" && s != since {
			t.Fatalf("since %q, want %q", s, since)
		}
		since = call.params["last_log_id"].(string)
		for _, m := range call.params["messages"].([]any) {
			got = append(got, m.(map[string]any)["message_id"].(string))
		}
	}
	if !slices.Equal(got, posted) {
		t.Fatalf("messages called %v, posted %v", got, posted)
	}
	none(t, bot.calls, "call")
}

// A full call stays within maxWebhookCallBytes with its token, which names
// each room the call carries a record of, and so grows with them: a call
// of maxWebhookCallRecords records, each in a room of its own, is measured
// with the token its last attempt carries, whatever its size near the
// bound.
func TestWebhookFullCallFitsWithItsToken(t *testing.T) {
	app, _, _, _, _ := webhookTestServer(t)
	app.mu.Lock()
	defer app.unlock()
	p := &pushRegistration{User: "robo", Kind: "webhook", URL: "https://bot.example/apron", EndpointID: "wh_SIZE", Mode: "full", Triggers: triggerMentions, Verified: true}
	app.pushes.Add(p)
	h := app.webhookStateLocked(p.EndpointID)
	// items are maxWebhookCallRecords messages, each in a room of its own,
	// the first with pad bytes more text.
	items := func(pad int) []webhookItem {
		var list []webhookItem
		for i := range maxWebhookCallRecords {
			id := int64(1_000_000 + i)
			text := "hello"
			if i == 0 {
				text += strings.Repeat("x", pad)
			}
			room := "room-" + strconv.Itoa(i)
			record := roomlog.New(id, roomlog.KindMessage, map[string]any{
				"message_id": formatID(id), "log_id": formatID(id), "room_id": room,
				"from": map[string]any{"user_id": "alice"}, "body": map[string]any{"text": text},
			})
			record.Rooms, record.Message = []string{room}, formatID(id)
			list = append(list, webhookItem{logID: id, record: record, matched: triggerMentions})
		}
		return list
	}
	// Without its token, the call of every item takes base bytes and pad.
	u := app.users.Get("robo")
	base := len(notification("webhook", app.buildFullCallLocked(webhookParams{Server: p.Server, You: u.object(completeUser, true)}, u, items(0), nil, false, false)))
	whole := 0
	for pad := maxWebhookCallBytes - base - 2048; pad <= maxWebhookCallBytes-base; pad += 64 {
		h.queue, h.since = items(pad), ""
		for len(h.queue) > 0 {
			call := app.nextWebhookCallLocked(h)
			if call == nil {
				t.Fatalf("pad %d: no call", pad)
			}
			if len(call.rooms) == maxWebhookCallRecords {
				whole++
			}
			if size := len(app.webhookBody(call, len(app.hookRetry)+1, time.Now())); size > maxWebhookCallBytes {
				t.Fatalf("pad %d: a call of %d records in %d rooms is %d bytes, over %d", pad, len(call.params.Messages), len(call.rooms), size, maxWebhookCallBytes)
			}
		}
	}
	if whole == 0 {
		t.Fatal("no call carried every record: none came near the bound")
	}
}

// An answer runs 2 frames for each record that called, beyond the
// 10 any answer may hold (recipes/bot.md): a bot that reacts to and
// answers each of a batch of mentions loses none of its answers.
func TestWebhookAnswerFramesPerMessage(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	robo.drain(t)
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	// The first call is held while the rest are posted, so that they come
	// in one call: they are posted once it has arrived.
	hold, arrived := make(chan struct{}), make(chan struct{}, 1)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-hold
		bot.serve(w, r)
	}))
	defer gate.Close()
	app.mu.Lock()
	p := app.pushes.Endpoint(endpointID)
	app.pushes.Remove(p)
	p.URL = gate.URL + "/apron"
	app.pushes.Add(p)
	app.unlock()
	var posted []string
	for i := range 12 {
		id, _ := save(t, alice, "mention-"+strconv.Itoa(i), map[string]any{"body": map[string]any{"text": "@robo " + strconv.Itoa(i), "mentions": []any{"robo"}}})
		posted = append(posted, id)
		if i == 0 {
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
				t.Fatal("no first call")
			}
		}
	}
	var frames strings.Builder
	for _, id := range posted[1:] {
		frames.WriteString(`{"method":"reactions","id":"r-` + id + `","params":{"message_id":"` + id + `","emojis":["👀"]}}` + "\n")
		frames.WriteString(`{"method":"message","id":"a-` + id + `","params":{"room_id":"general","reply_to":{"message_id":"` + id + `"},"body":{"text":"ok"}}}` + "\n")
	}
	bot.answer("/apron", botAnswer{status: http.StatusAccepted}, botAnswer{status: http.StatusOK, body: frames.String()})
	close(hold)
	if n := len(next(t, bot.calls, "call").params["messages"].([]any)); n != 1 {
		t.Fatalf("the first call carries %d messages", n)
	}
	if n := len(next(t, bot.calls, "call").params["messages"].([]any)); n != len(posted)-1 {
		t.Fatalf("the second call carries %d messages, want %d", n, len(posted)-1)
	}
	answered := map[string]bool{}
	for len(answered) < len(posted)-1 {
		frame := alice.read(t)
		if frame["method"] != "message" {
			continue
		}
		m := frame["params"].(map[string]any)
		if m["from"].(map[string]any)["user_id"] == "robo" {
			answered[m["reply_to"].(map[string]any)["message_id"].(string)] = true
		}
	}
	for _, id := range posted[1:] {
		if !answered[id] {
			t.Fatalf("no answer to %s", id)
		}
	}
	if _, problem := hookState(app, endpointID); problem != "" {
		t.Fatalf("error after the answer: %q", problem)
	}
}

// A reason says a call timed out only when it did: a refused connection
// is no answer, not one that took 30 seconds. It follows its subject,
// "delivery: " or "verification: " (§4.9.1).
func TestWebhookCallProblem(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	for _, tc := range []struct {
		response webhook.Response
		want     string
	}{
		{webhook.Response{Err: fmt.Errorf("post: %w", context.DeadlineExceeded)}, "no answer within 30s"},
		{webhook.Response{Err: refused}, "no answer (dial tcp: connect: connection refused)"},
		{webhook.Response{Status: http.StatusInternalServerError}, "HTTP 500 from the URL"},
	} {
		if got := callProblem(tc.response); got != tc.want {
			t.Errorf("callProblem(%+v) = %q, want %q", tc.response, got, tc.want)
		}
	}
	for _, tc := range []struct {
		response webhook.Response
		want     string
	}{
		{webhook.Response{Status: http.StatusNoContent}, "no webhook-challenge-response in the answer"},
		{webhook.Response{Status: http.StatusNoContent, ChallengeResponse: "v1a,x"}, "the webhook-challenge-response does not match the endpoint_id and the signature_keys"},
		{webhook.Response{Status: http.StatusBadGateway}, "HTTP 502 from the URL"},
	} {
		if got := verificationProblem(tc.response); got != tc.want {
			t.Errorf("verificationProblem(%+v) = %q, want %q", tc.response, got, tc.want)
		}
	}
	if got := reasonProse("delivery: HTTP 503 from the URL"); got != "The latest delivery failed (HTTP 503 from the URL)." {
		t.Errorf("reasonProse: %q", got)
	}
}

// A call waiting to be retried goes out at once when the bot registers
// again, as a bot does when it starts (recipes/bot.md), or when its url
// passes a verification: the bot is back, and the records that wait
// behind the call reach it then, not after the wait.
func TestWebhookRetryWhenBack(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	app.hookRetry = []time.Duration{0, 10 * time.Millisecond, time.Hour}
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	alice := dialTestClient(t, httpServer)
	mention := func(id string) {
		t.Helper()
		save(t, alice, id, map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	}
	// failUntilWait has the bot fail the next call's attempts until its
	// retry waits an hour.
	failUntilWait := func(id string) string {
		t.Helper()
		bot.answer("/apron", botAnswer{status: 500}, botAnswer{status: 500}, botAnswer{status: 500})
		mention(id)
		var webhookID string
		for i := range 3 {
			call := next(t, bot.calls, "attempt")
			if call.params["attempt"] != float64(i+1) {
				t.Fatalf("attempt %v, want %d", call.params["attempt"], i+1)
			}
			webhookID = call.header.Get("webhook-id")
		}
		none(t, bot.calls, "call")
		return webhookID
	}
	resumed := func(webhookID string) {
		t.Helper()
		call := next(t, bot.calls, "retry")
		if call.params["attempt"] != float64(4) || call.header.Get("webhook-id") != webhookID {
			t.Fatalf("retry: attempt %v, webhook-id %s, want 4 and %s", call.params["attempt"], call.header.Get("webhook-id"), webhookID)
		}
	}

	// Registering again, while the webhook is on, retries at once.
	webhookID := failUntilWait("first")
	robo.drain(t)
	if result := registerHook(t, robo, bot, "/apron", nil); result["state"] != "on" {
		t.Fatalf("registered again: %#v", result)
	}
	none(t, bot.verifications, "verification")
	resumed(webhookID)
	waitHook(t, app, endpointID, "on")

	// While it is failing, registering again verifies the url first; once
	// it passes, the waiting call goes out.
	webhookID = failUntilWait("second")
	app.mu.Lock()
	app.pushes.Endpoint(endpointID).Failing = true
	app.unlock()
	robo.drain(t)
	if result := registerHook(t, robo, bot, "/apron", nil); result["state"] != "failing" {
		t.Fatalf("registered again: %#v", result)
	}
	next(t, bot.verifications, "verification")
	resumed(webhookID)
	waitHook(t, app, endpointID, "on")
	none(t, bot.calls, "call")
}

// A call's server is the address the registration was made on (§4.9.4):
// the one the registering connection came through, not Config.PublicURL
// when that names another host.
func TestWebhookServerIsTheRegistrationsAddress(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t, func(c *Config) { c.PublicURL = "https://chat.example" })
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	if verification := next(t, bot.verifications, "verification"); verification.params["server"] != wsURL(httpServer) {
		t.Fatalf("server %v, want %s", verification.params["server"], wsURL(httpServer))
	}
	waitHook(t, app, endpointID, "on")

	for _, c := range []struct {
		target, host string
		tls          bool
		want         string
	}{
		// The connection's own address: its host and path, wss over TLS.
		{"/ws", "127.0.0.1:8080", false, "ws://127.0.0.1:8080/ws"},
		{"/ws", "localhost:8443", true, "wss://localhost:8443/ws"},
		{"/chat/ws?x=1", "10.0.0.2", false, "ws://10.0.0.2/chat/ws"},
		// PublicURL's host came through PublicURL, which a proxy in front
		// may serve over TLS.
		{"/ws", "chat.example", false, "wss://chat.example/ws"},
		{"/ws", "CHAT.example", false, "wss://chat.example/ws"},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://"+c.host+c.target, nil)
		r.Host = c.host
		if !c.tls {
			r.TLS = nil
		} else if r.TLS == nil {
			r.TLS = new(tls.ConnectionState)
		}
		if got := app.connectionAddress(r); got != c.want {
			t.Errorf("%s %s (TLS %v): %s, want %s", c.host, c.target, c.tls, got, c.want)
		}
	}
}

// A call's token acts in rooms (message, reactions, activity, history with
// a room_id, room_leave) only in the rooms the bot joined and those its
// call listed (§4.9.4): a full call's, the rooms of the records it
// carries; a thin call's, its rooms. A thread of a joined room is neither,
// until a call lists it. history without a room_id, room_list, and me are
// not scoped. A room the bot left is no longer one of its rooms.
func TestWebhookTokenRooms(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	full := registerHook(t, robo, bot, "/full", nil)["endpoint_id"].(string)
	thin := registerHook(t, robo, bot, "/thin", map[string]any{"mode": "thin"})["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	next(t, bot.verifications, "verification")
	waitHook(t, app, full, "on")
	waitHook(t, app, thin, "on")
	robo.drain(t)
	ownInGeneral, _ := save(t, robo, "own", map[string]any{"body": map[string]any{"text": "mine"}})
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	side, _ := saveRoom(t, alice, "side", map[string]any{"title": "Side"})
	other, _ := saveRoom(t, alice, "other", map[string]any{"title": "Other"})
	thread, _ := saveRoom(t, alice, "thread", map[string]any{"title": "Thread", "parent_room_id": "general"})
	inOther, _ := save(t, alice, "in-other", map[string]any{"room_id": other, "body": map[string]any{"text": "elsewhere"}})
	asked, _ := save(t, alice, "ask", map[string]any{"room_id": side, "body": map[string]any{"text": "@robo here?", "mentions": []any{"robo"}}})
	calls := map[string]botCall{}
	for range 2 {
		call := next(t, bot.calls, "call")
		calls[call.path] = call
	}
	if !reflect.DeepEqual(calls["/thin"].params["rooms"], []any{map[string]any{"room_id": side, "latest_log_id": asked}}) {
		t.Fatalf("thin call: %s", calls["/thin"].body)
	}
	// reply sends a request on c, and returns its reply, whatever comes
	// before it.
	reply := func(c *testClient, method, id string, params map[string]any) map[string]any {
		t.Helper()
		c.write(t, map[string]any{"method": method, "id": id, "params": params})
		for {
			if frame := c.read(t); frame["id"] == id {
				return frame
			}
		}
	}
	signIn := func(call botCall) *testClient {
		t.Helper()
		c, _ := dialRaw(t, httpServer)
		c.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": call.params["token"]})
		c.userID = "robo"
		return c
	}
	allowed := func(c *testClient, method, id string, params map[string]any) {
		t.Helper()
		if frame := reply(c, method, id, params); frame["error"] != nil {
			t.Fatalf("%s %s: %#v", method, id, frame)
		}
	}
	denied := func(c *testClient, method, id string, params map[string]any) {
		t.Helper()
		frame := reply(c, method, id, params)
		failure, _ := frame["error"].(map[string]any)
		if failure["code"] != float64(CodeDenied) || failure["message"] != method+": a webhook token acts only in the bot's rooms and the rooms its call listed" {
			t.Fatalf("%s %s: %#v", method, id, frame)
		}
	}

	back := signIn(calls["/full"])
	// A room the bot joined.
	allowed(back, "message", "in-general", map[string]any{"room_id": "general", "body": map[string]any{"text": "here"}})
	allowed(back, "history", "read-general", map[string]any{"room_id": "general", "limit": 1})
	// A room the call listed, which the bot has not joined; a reaction
	// finds its room from the message.
	allowed(back, "message", "in-side", map[string]any{"room_id": side, "reply_to": map[string]any{"message_id": asked}, "body": map[string]any{"text": "here too"}})
	allowed(back, "history", "read-side", map[string]any{"room_id": side, "limit": 1})
	allowed(back, "reactions", "react-side", map[string]any{"message_id": asked, "emojis": []any{"👀"}})
	// Any other room, a thread of a joined room included.
	denied(back, "message", "in-other", map[string]any{"room_id": other, "body": map[string]any{"text": "stray"}})
	denied(back, "history", "read-other", map[string]any{"room_id": other})
	denied(back, "history", "read-thread", map[string]any{"room_id": thread})
	denied(back, "reactions", "react-other", map[string]any{"message_id": inOther, "emojis": []any{"👀"}})
	denied(back, "room_leave", "leave-other", map[string]any{"room_id": other})
	// A save that moves the bot's message out of its room to another.
	denied(back, "message", "move-other", map[string]any{"message_id": ownInGeneral, "room_id": other, "body": map[string]any{"text": "mine"}})
	// Not scoped: history of every room it receives, room_list, and me.
	allowed(back, "history", "read-all", map[string]any{"limit": 1})
	allowed(back, "room_list", "list", map[string]any{})
	allowed(back, "me", "me", map[string]any{})
	// Once the bot leaves general, which the call did not list, it is not
	// one of its rooms.
	allowed(back, "room_leave", "leave-general", map[string]any{"room_id": "general"})
	denied(back, "message", "after-leave", map[string]any{"room_id": "general", "body": map[string]any{"text": "gone"}})
	denied(back, "history", "read-after-leave", map[string]any{"room_id": "general"})
	_ = back.ws.CloseNow()

	// A thin call's token acts in the rooms it lists.
	thinBack := signIn(calls["/thin"])
	allowed(thinBack, "history", "thin-side", map[string]any{"room_id": side})
	denied(thinBack, "history", "thin-other", map[string]any{"room_id": other})
	denied(thinBack, "history", "thin-thread", map[string]any{"room_id": thread})
	_ = thinBack.ws.CloseNow()
	// Once a call lists the thread, its token reads it, though the bot never
	// joined it.
	alice.drain(t)
	save(t, alice, "in-thread", map[string]any{"room_id": thread, "body": map[string]any{"text": "@robo in the thread", "mentions": []any{"robo"}}})
	// Calls of the bot's own leave of general may come first.
	for {
		call := next(t, bot.calls, "call")
		if call.path != "/thin" || !strings.Contains(string(call.body), `"room_id":"`+thread+`"`) {
			continue
		}
		if !reflect.DeepEqual(call.params["rooms"], []any{map[string]any{"room_id": thread, "latest_log_id": call.params["latest_log_id"]}}) {
			t.Fatalf("thin call of the thread: %s", call.body)
		}
		inThread := signIn(call)
		allowed(inThread, "history", "thread", map[string]any{"room_id": thread})
		denied(inThread, "history", "thread-side", map[string]any{"room_id": side})
		break
	}
}

// A response's frames run only on a connection the call's token signed in
// (§4.9.4): when it does not, such as when the webhook was paused between
// the call and its answer, none runs, and each request is refused; and an
// auth among them never signs the connection in as anyone else.
func TestWebhookAnswerRunsOnlyWithItsToken(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	answer := strings.Join([]string{
		`{"method":"auth","id":"again","params":{"scheme":"guest"}}`,
		`{"method":"activity","params":{"room_id":"general","typing":3}}`,
		`{"method":"message","id":"post","params":{"room_id":"general","body":{"text":"answered"}}}`,
	}, "\n")

	minted := app.hookTokens.Mint(webhook.Grant{User: "robo", Endpoint: endpointID, Expires: time.Now().Add(time.Minute)})
	host := &Host{s: app}
	host.PauseWebhook("robo", endpointID, true)
	errs := app.runAnswer(minted, []byte(answer), maxAnswerFrames)
	why := "not run, as the call's token did not sign in (the webhook token is not valid, or expired)"
	want := []errorReply{
		{ID: new("again"), Error: &Error{Code: CodeDenied, Message: "auth: " + why}},
		{ID: new("post"), Error: &Error{Code: CodeDenied, Message: "message: " + why}},
	}
	if !reflect.DeepEqual(errs, want) {
		t.Fatalf("errors of an answer whose token does not sign in: %s, want %s", encodeJSON(errs), encodeJSON(want))
	}
	alice.expectQuiet(t)

	// With a token that signs in, an auth is refused, and what follows runs
	// as the bot.
	host.PauseWebhook("robo", endpointID, false)
	errs = app.runAnswer(minted, []byte(answer), maxAnswerFrames)
	want = []errorReply{{ID: new("again"), Error: grantRefusal("auth")}}
	if !reflect.DeepEqual(errs, want) {
		t.Fatalf("errors of an answer with an auth: %s, want %s", encodeJSON(errs), encodeJSON(want))
	}
	var posted map[string]any
	for _, frame := range alice.drain(t) {
		if frame["method"] == "message" {
			posted = frame["params"].(map[string]any)
		}
	}
	if posted == nil || posted["from"].(map[string]any)["user_id"] != "robo" || posted["body"].(map[string]any)["text"] != "answered" {
		t.Fatalf("the answer's message: %#v", posted)
	}
}

// The requests to one account's webhooks share maxAccountWebhookCalls
// slots, so that it cannot hold every slot of the server's, and one that
// waited for a slot goes out only if it is still wanted once it has one,
// or gives up while it waits as its verification ends.
func TestWebhookSlots(t *testing.T) {
	app, httpServer, _, _, _ := webhookTestServer(t)
	dialTestClient(t, httpServer)
	arrived, release := make(chan string, 16), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- r.Header.Get("webhook-id")
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	app.mu.RLock()
	var guest string
	for _, id := range app.users.IDs() {
		if u := app.users.Get(id); !u.Account() {
			guest = id
		}
	}
	app.mu.RUnlock()
	request := func(id string) webhook.Request {
		return webhook.Request{URL: slow.URL, Keys: app.webhookKeys(), EndpointID: "wh_SLOTS", MsgID: id, Body: []byte(`{}`), Now: time.Now()}
	}
	results := make(chan error, 16)
	send := func(user, id string, wanted func() bool, ended chan struct{}) {
		go func() { results <- app.sendWebhook(user, request(id), wanted, ended).Err }()
	}
	always := func() bool { return true }
	for i := range maxAccountWebhookCalls {
		send("robo", fmt.Sprint("msg_", i), always, nil)
	}
	for range maxAccountWebhookCalls {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("a request within the account's slots did not go out")
		}
	}
	// The account's slots are full: its next requests wait, another
	// account's goes out.
	var mu sync.Mutex
	stillWanted := true
	send("robo", "msg_unwanted", func() bool { mu.Lock(); defer mu.Unlock(); return stillWanted }, nil)
	ended := make(chan struct{})
	send("robo", "msg_ended", always, ended)
	send(guest, "msg_other", always, nil)
	select {
	case id := <-arrived:
		if id != "msg_other" {
			t.Fatalf("%s went out past the account's slots", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("another account's request waited for this one's slots")
	}
	close(ended)
	select {
	case err := <-results:
		if !errors.Is(err, errWebhookUnwanted) {
			t.Fatalf("a request whose wait ended: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request whose wait ended still waits")
	}
	mu.Lock()
	stillWanted = false
	mu.Unlock()
	close(release)
	var unwanted int
	for range maxAccountWebhookCalls + 2 {
		select {
		case err := <-results:
			if errors.Is(err, errWebhookUnwanted) {
				unwanted++
			} else if err != nil {
				t.Fatalf("a request: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a request did not end")
		}
	}
	if unwanted != 1 {
		t.Fatalf("%d requests were not sent, want the one no longer wanted", unwanted)
	}
	select {
	case id := <-arrived:
		t.Fatalf("%s went out", id)
	default:
	}
}

// A verification that a newer one replaced gives up at once, also while
// it waits to retry.
func TestWebhookReplacedVerificationEndsItsWait(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	// A verification that waits an hour to retry once it is refused.
	bot.refuseChallenges("/apron", true)
	app.mu.Lock()
	p := app.pushes.Endpoint(endpointID)
	p.Verified = false
	app.hookRetry = []time.Duration{time.Hour}
	app.verifyWebhookLocked(p)
	h := app.hooks[endpointID]
	ended := h.verificationEnded
	app.unlock()
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "verifying")
	bot.refuseChallenges("/apron", false)
	registerHook(t, robo, bot, "/apron", nil)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("a replaced verification did not end")
	}
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
}

// A webhook still verifying when the server stops is verified once it
// starts again, and so is one resumed while the server offered no
// webhooks, once it offers them again.
func TestWebhookVerifiesAfterRestart(t *testing.T) {
	memory := store.NewMemory()
	app, httpServer, _, _, token := webhookTestServer(t, func(c *Config) { c.Store = memory })
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	bot.refuseChallenges("/apron", true)
	app.mu.Lock()
	app.hookRetry = []time.Duration{time.Hour}
	app.unlock()
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "verifying")
	bot.refuseChallenges("/apron", false)
	shutdown(t, app)

	app, _, _, host, _ := webhookTestServer(t, func(c *Config) { c.Store = memory; c.DisableWebhooks = true })
	host.PauseWebhook("robo", endpointID, true)
	host.PauseWebhook("robo", endpointID, false)
	none(t, bot.verifications, "verification while disabled")
	waitHook(t, app, endpointID, "verifying")
	shutdown(t, app)

	app, _, _, _, _ = webhookTestServer(t, func(c *Config) { c.Store = memory })
	next(t, bot.verifications, "verification after a restart")
	waitHook(t, app, endpointID, "on")
}

// push_unregister with kind webhook and without url removes every webhook
// of the caller's, as removing one does: their calls stop, and the
// connections their call tokens signed in close; the caller's other kinds
// stay. With url, kind is ignored (§4.9.1).
func TestWebhookUnregisterByKind(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	var endpoints []string
	for _, path := range []string{"/one", "/two", "/three"} {
		endpointID := registerHook(t, robo, bot, path, nil)["endpoint_id"].(string)
		next(t, bot.verifications, "verification")
		waitHook(t, app, endpointID, "on")
		endpoints = append(endpoints, endpointID)
	}
	app.mu.Lock()
	app.pushes.Add(push.New(pushRegistration{User: "robo", Kind: "webpush", URL: bot.URL + "/phone", Keys: newTestKeys(), Triggers: defaultTriggers, Renewed: time.Now()}))
	app.unlock()
	// With url, kind is ignored: the webhook goes.
	robo.result(t, "push_unregister", "url-wins", map[string]any{"url": bot.URL + "/three", "kind": "webpush"})
	if state, _ := hookState(app, endpoints[2]); state != "" {
		t.Fatalf("a webhook unregistered by url is %s", state)
	}
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	save(t, alice, "before", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	var callToken any
	for range 2 {
		callToken = next(t, bot.calls, "call").params["token"]
	}
	none(t, bot.calls, "call to the webhook unregistered by url")
	signedIn, _ := dialRaw(t, httpServer)
	signedIn.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": callToken})

	robo.drain(t)
	robo.result(t, "push_unregister", "webhooks", map[string]any{"kind": "webhook"})
	for _, endpointID := range endpoints[:2] {
		if state, _ := hookState(app, endpointID); state != "" {
			t.Fatalf("webhook %s unregistered by kind is %s", endpointID, state)
		}
	}
	expectClosed(t, signedIn)
	app.mu.RLock()
	kept := app.pushes.Of("robo")
	app.mu.RUnlock()
	if len(kept) != 1 || kept[0].Kind != "webpush" {
		t.Fatalf("registrations after unregistering every webhook: %#v", kept)
	}
	alice.drain(t)
	save(t, alice, "after", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	none(t, bot.calls, "call after unregistering every webhook")
}

// A service token that may not manage its account removes by kind only
// the webhooks it registered, not those of the account's other tokens; one
// that manages it removes them all (§4.9.1).
func TestWebhookUnregisterByKindOfServiceTokens(t *testing.T) {
	app, httpServer, robot, _, token := webhookTestServer(t)
	issue := func(manage bool) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		issued, err := robot.IssueToken(ctx, ServiceTokenOptions{Name: "another", Lifetime: time.Hour, ManageAccount: manage})
		if err != nil {
			t.Fatal(err)
		}
		return issued.Token
	}
	first, config := signInBot(t, httpServer, token)
	second, _ := signInBot(t, httpServer, issue(false))
	manager, _ := signInBot(t, httpServer, issue(true))
	bot := newTestBot(t, config["signature_keys"].([]any))
	a := registerHook(t, first, bot, "/a", nil)["endpoint_id"].(string)
	b := registerHook(t, second, bot, "/b", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	next(t, bot.verifications, "verification")
	first.result(t, "push_unregister", "mine", map[string]any{"kind": "webhook"})
	if state, _ := hookState(app, a); state != "" {
		t.Fatalf("the token's own webhook is %s", state)
	}
	if state, _ := hookState(app, b); state == "" {
		t.Fatal("a token removed another token's webhook by kind")
	}
	manager.result(t, "push_unregister", "all", map[string]any{"kind": "webhook"})
	if state, _ := hookState(app, b); state != "" {
		t.Fatalf("a webhook after the managing token removed every webhook: %s", state)
	}
}

// A webhook whose account no longer holds the role bot is not called,
// and its call tokens no longer sign in: the connections they signed in
// close. With the role again, it is called again.
func TestWebhookFollowsTheRoleBot(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	endpointID := registerHook(t, robo, bot, "/apron", nil)["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, endpointID, "on")
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	mention := func(id string) {
		t.Helper()
		save(t, alice, id, map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	}
	mention("before")
	signedIn, _ := dialRaw(t, httpServer)
	signedIn.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": next(t, bot.calls, "call").params["token"]})

	setRoles := func(roles []string) {
		app.mu.Lock()
		defer app.unlock()
		u := app.users.Get("robo")
		before := u.views()
		u.roles = roles
		app.refreshCapsLocked(u)
		app.rolesChangedLocked(u, nil, before)
	}
	setRoles(nil)
	expectClosed(t, signedIn)
	alice.drain(t)
	mention("without the role")
	none(t, bot.calls, "call without the role")
	minted := app.hookTokens.Mint(webhook.Grant{User: "robo", Endpoint: endpointID, Expires: time.Now().Add(time.Minute)})
	c, _ := dialRaw(t, httpServer)
	c.expectError(t, "auth", "auth", map[string]any{"scheme": "token", "token": minted}, CodeDenied)

	setRoles([]string{RoleBot})
	alice.drain(t)
	mention("with the role")
	next(t, bot.calls, "call with the role again")
}
