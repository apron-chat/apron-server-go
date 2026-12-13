package aprond

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/store"
)

// reactionsHooks signs the bot in, and registers a webhook at each path
// with its params, each verified and on. It returns the bot's connection,
// the test bot, and the endpoint_ids by path.
func reactionsHooks(t *testing.T, app *Server, httpServer *httptest.Server, token string, hooks map[string]map[string]any) (*testClient, *testBot, map[string]string) {
	t.Helper()
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	ids := make(map[string]string)
	for _, path := range slices.Sorted(func(yield func(string) bool) {
		for path := range hooks {
			if !yield(path) {
				return
			}
		}
	}) {
		ids[path] = registerHook(t, robo, bot, path, hooks[path])["endpoint_id"].(string)
		next(t, bot.verifications, "verification")
		waitHook(t, app, ids[path], "on")
	}
	robo.drain(t)
	return robo, bot, ids
}

// callsTo takes n calls, by path, and checks that no other comes.
func callsTo(t *testing.T, bot *testBot, n int) map[string]botCall {
	t.Helper()
	got := make(map[string]botCall)
	for range n {
		call := next(t, bot.calls, "call")
		if _, twice := got[call.path]; twice {
			t.Fatalf("two calls to %s: %s", call.path, call.body)
		}
		got[call.path] = call
	}
	none(t, bot.calls, "call")
	return got
}

// reactionFilters are push_register params with ext.push_filters.reactions.
func reactionFilters(triggers []any, filters map[string]any) map[string]any {
	return map[string]any{"triggers": triggers, "ext": map[string]any{"push_filters": map[string]any{"reactions": filters}}}
}

// The trigger reactions calls with other users' new reaction sets in the
// rooms the bot joined (§4.9.2), never with the bot's own. A full call
// carries the current snapshot of the reacted message besides, which
// called nothing: first_log_id and last_log_id bound only the reaction
// set, and there are no matches (§4.9.4). A thin call names the reaction
// set as it names any record that called.
func TestWebhookReactionsTrigger(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, _ := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/full": {"triggers": []any{"reactions"}},
		"/thin": {"triggers": []any{"reactions"}, "mode": "thin"},
	})
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	// A message, and a join, select no reaction.
	id, _ := save(t, alice, "report", map[string]any{"body": map[string]any{"text": "The deploy button does nothing"}})
	callsTo(t, bot, 0)

	set := react(t, alice, "bug", id, "👍", "🐛")
	got := callsTo(t, bot, 2)
	p := got["/full"].params
	if !reflect.DeepEqual(keysOf(p), []string{"attempt", "first_log_id", "last_log_id", "messages", "reactions", "rooms", "server", "token", "token_expires", "users", "you"}) {
		t.Fatalf("full call: %s", got["/full"].body)
	}
	if !reflect.DeepEqual(p["reactions"], []any{set}) || p["first_log_id"] != set["log_id"] || p["last_log_id"] != set["log_id"] {
		t.Fatalf("the reaction set and the call's bounds: %s", got["/full"].body)
	}
	messages := p["messages"].([]any)
	if len(messages) != 1 || messages[0].(map[string]any)["message_id"] != id || messages[0].(map[string]any)["log_id"] != id ||
		messages[0].(map[string]any)["body"].(map[string]any)["text"] != "The deploy button does nothing" {
		t.Fatalf("the reacted message: %#v", p["messages"])
	}
	if users := p["users"].([]any); len(users) != 1 || users[0].(map[string]any)["user_id"] != alice.userID {
		t.Fatalf("users: %#v", p["users"])
	}
	if rooms := p["rooms"].([]any); len(rooms) != 1 || rooms[0].(map[string]any)["room_id"] != "general" {
		t.Fatalf("rooms: %#v", p["rooms"])
	}
	if call := got["/thin"]; call.params["latest_log_id"] != set["log_id"] ||
		!reflect.DeepEqual(call.params["rooms"], []any{map[string]any{"room_id": "general", "latest_log_id": set["log_id"]}}) {
		t.Fatalf("thin call: %s", call.body)
	}

	// The bot's own reaction set matches only records, which neither
	// registration chose.
	robo.drain(t)
	react(t, robo, "own", id, "👀")
	alice.notification(t, "reactions")
	callsTo(t, bot, 0)

	// The snapshot is the message's current one, here an edit; removing
	// a whole set is a new set too, an empty one.
	_, edited := save(t, alice, "edit", map[string]any{"message_id": id, "body": map[string]any{"text": "The deploy button does nothing in Safari"}})
	robo.drain(t)
	callsTo(t, bot, 0)
	cleared := react(t, alice, "clear", id)
	got = callsTo(t, bot, 2)
	p = got["/full"].params
	if p["since"] != set["log_id"] || !reflect.DeepEqual(p["reactions"], []any{cleared}) {
		t.Fatalf("call of a cleared set: %s", got["/full"].body)
	}
	if messages := p["messages"].([]any); len(messages) != 1 || messages[0].(map[string]any)["log_id"] != edited["log_id"] {
		t.Fatalf("the reacted message after an edit, %v: %#v", edited["log_id"], p["messages"])
	}

	// The answer's frames run with the call's token, as any call's: a
	// reply to the reacted message.
	bot.answer("/full", botAnswer{status: http.StatusOK, body: `{"method":"message","id":"filed","params":{"room_id":"general","reply_to":{"message_id":"` + id + `"},"body":{"text":"Filed"}}}`})
	react(t, alice, "again", id, "🐛")
	callsTo(t, bot, 2)
	if posted := alice.notification(t, "message"); posted["from"].(map[string]any)["user_id"] != "robo" || posted["body"].(map[string]any)["text"] != "Filed" {
		t.Fatalf("the answer: %#v", posted)
	}
}

// For each reaction set that the trigger reactions matched, a full call
// carries the current snapshot of its message (§4.9.4), once, in
// log_id order with the records that called: not again when the call
// carries that snapshot already, and the current one when the message
// changed after the reaction, even past last_log_id. matches has an entry
// only for a message that called. A set that called only by records
// brings none: records carries every message already.
func TestWebhookReactedMessageSnapshots(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/records":   {"triggers": []any{"records"}},
		"/reactions": {"triggers": []any{"reactions"}},
	})
	alice := dialTestClient(t, httpServer)
	callsTo(t, bot, 1) // alice's join, a record
	robo.drain(t)

	// The bot's own reaction set calls records, without the message.
	id, _ := save(t, alice, "report", map[string]any{"body": map[string]any{"text": "Crash on start"}})
	callsTo(t, bot, 1)
	robo.drain(t)
	own := react(t, robo, "own", id, "👀")
	alice.notification(t, "reactions")
	p := callsTo(t, bot, 1)["/records"].params
	if !reflect.DeepEqual(p["reactions"], []any{own}) || p["messages"] != nil || p["matches"] != nil ||
		p["first_log_id"] != own["log_id"] || p["last_log_id"] != own["log_id"] {
		t.Fatalf("records call of the bot's own reaction: %v", p)
	}

	// The calls are held while records come, so that they ride in one
	// call each.
	hold, arrived := make(chan struct{}), make(chan struct{}, 2)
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
	for _, endpointID := range ids {
		p := app.pushes.Endpoint(endpointID)
		app.pushes.Remove(p)
		p.URL = gate.URL + strings.TrimPrefix(p.URL, bot.URL)
		app.pushes.Add(p)
	}
	app.unlock()
	held := react(t, alice, "held", id, "👍")
	for range 2 {
		<-arrived
	}
	// records: a new message, a reaction to it, and an edit of it; then
	// another message, a reaction, and its deletion, all of which called,
	// and no snapshot besides. reactions: only the reaction sets
	// called, and their snapshots are the edit, newer than the set, and
	// the tombstone.
	second, posted := save(t, alice, "second", map[string]any{"body": map[string]any{"text": "Slow login"}})
	set := react(t, alice, "slow", second, "🐢")
	_, edit := save(t, alice, "edit", map[string]any{"message_id": second, "body": map[string]any{"text": "Slow login on Firefox"}})
	third, _ := save(t, alice, "third", map[string]any{"body": map[string]any{"text": "Typo on the home page"}})
	thirdSet := react(t, alice, "typo", third, "✏️")
	_, tombstone := save(t, alice, "delete", map[string]any{"message_id": third, "deleted": true})
	close(hold)
	for range 2 {
		if call := next(t, bot.calls, "call"); !reflect.DeepEqual(call.params["reactions"], []any{held}) || call.params["first_log_id"] != held["log_id"] {
			t.Fatalf("held call: %s", call.body)
		}
	}
	got := callsTo(t, bot, 2)
	p = got["/records"].params
	messages := p["messages"].([]any)
	if len(messages) != 4 || !reflect.DeepEqual(messages[:2], []any{posted, edit}) || !reflect.DeepEqual(messages[3], tombstone) ||
		!reflect.DeepEqual(p["reactions"], []any{set, thirdSet}) || p["first_log_id"] != second || p["last_log_id"] != tombstone["log_id"] ||
		!reflect.DeepEqual(p["matches"], []any{map[string]any{"message_id": second, "triggers": []any{"joined", "records"}}, map[string]any{"message_id": third, "triggers": []any{"joined", "records"}}}) {
		t.Fatalf("records call: %s", got["/records"].body)
	}
	p = got["/reactions"].params
	if !reflect.DeepEqual(p["messages"], []any{edit, tombstone}) || !reflect.DeepEqual(p["reactions"], []any{set, thirdSet}) ||
		p["first_log_id"] != set["log_id"] || p["last_log_id"] != thirdSet["log_id"] || p["matches"] != nil {
		t.Fatalf("reactions call: %s", got["/reactions"].body)
	}
	if parseID(t, edit["log_id"]) <= parseID(t, set["log_id"]) || parseID(t, tombstone["log_id"]) <= parseID(t, p["last_log_id"]) {
		t.Fatalf("the edit %v is not after the set %v, or the tombstone %v not after last_log_id", edit["log_id"], set["log_id"], tombstone["log_id"])
	}
}

// A registration with records and reactions gets the snapshot of the
// message for the sets that reactions matched, another user's, and not
// for its own, which only records matched.
func TestWebhookRecordsAndReactionsSnapshots(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, _ := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/both": {"triggers": []any{"records", "reactions"}},
	})
	alice := dialTestClient(t, httpServer)
	callsTo(t, bot, 1) // alice's join, a record
	robo.drain(t)
	id, message := save(t, alice, "report", map[string]any{"body": map[string]any{"text": "Crash on start"}})
	callsTo(t, bot, 1)
	robo.drain(t)
	own := react(t, robo, "own", id, "👀")
	alice.notification(t, "reactions")
	if p := callsTo(t, bot, 1)["/both"].params; !reflect.DeepEqual(p["reactions"], []any{own}) || p["messages"] != nil {
		t.Fatalf("call of the bot's own set: %v", p)
	}
	set := react(t, alice, "bug", id, "🐛")
	if p := callsTo(t, bot, 1)["/both"].params; !reflect.DeepEqual(p["reactions"], []any{set}) || !reflect.DeepEqual(p["messages"], []any{message}) ||
		p["matches"] != nil || p["first_log_id"] != set["log_id"] || p["last_log_id"] != set["log_id"] {
		t.Fatalf("call of another user's set: %v", p)
	}
}

// An answer runs 2 frames for each record that called, reaction sets as
// messages, but none for a reacted message's snapshot (§4.9.4): two sets
// on one message, which share its snapshot, allow 10 + 4.
func TestWebhookAnswerFramesPerReactionSet(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/reactions": {"triggers": []any{"reactions"}},
	})
	_ = robo.ws.CloseNow()
	alice := dialTestClient(t, httpServer)
	bob := dialTestClient(t, httpServer)
	alice.drain(t)
	id, _ := save(t, alice, "report", map[string]any{"body": map[string]any{"text": "Crash on start"}})
	bob.drain(t)
	// The first call is held while the two sets come, so that they ride
	// in the next.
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
	p := app.pushes.Endpoint(ids["/reactions"])
	app.pushes.Remove(p)
	p.URL = gate.URL + "/reactions"
	app.pushes.Add(p)
	app.unlock()
	react(t, alice, "held", id, "👀")
	bob.drain(t)
	<-arrived
	aliceSet := react(t, alice, "bug", id, "🐛")
	bob.drain(t)
	bobSet := react(t, bob, "bug", id, "🐛")
	alice.drain(t)

	limit := maxAnswerFrames + 2*answerFramesPerRecord
	var lines []string
	for i := range limit + 1 {
		lines = append(lines, `{"method":"history","id":"h-`+strconv.Itoa(i)+`","params":{"room_id":"general","limit":1}}`)
	}
	bot.answer("/reactions", botAnswer{status: http.StatusAccepted}, botAnswer{status: http.StatusOK, body: strings.Join(lines, "\n")})
	close(hold)
	next(t, bot.calls, "held call")
	call := next(t, bot.calls, "call")
	if !reflect.DeepEqual(call.params["reactions"], []any{aliceSet, bobSet}) || len(call.params["messages"].([]any)) != 1 {
		t.Fatalf("call of two sets: %s", call.body)
	}
	errorCall := next(t, bot.calls, "error call")
	want := []any{map[string]any{"id": "h-" + strconv.Itoa(limit), "error": map[string]any{"code": float64(CodeDenied), "message": "history: past the " + strconv.Itoa(limit) + " frames this response may run"}}}
	if !reflect.DeepEqual(errorCall.params["errors"], want) {
		t.Fatalf("error call: %s, want errors %v", errorCall.body, want)
	}
}

// Every record in a full call that called counts toward its answer's
// frames, a membership too, here alice's join; a thin call carries no
// record, and its answer runs only the 10 of any answer.
func TestWebhookAnswerFramesOfMembershipsAndThin(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, _ := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/full": {"triggers": []any{"records"}},
		"/thin": {"triggers": []any{"records"}, "mode": "thin"},
	})
	_ = robo.ws.CloseNow()
	var lines []string
	for i := range maxAnswerFrames + answerFramesPerRecord + 1 {
		lines = append(lines, `{"method":"history","id":"h-`+strconv.Itoa(i)+`","params":{"room_id":"general","limit":1}}`)
	}
	bot.answer("/full", botAnswer{status: http.StatusOK, body: strings.Join(lines, "\n")})
	bot.answer("/thin", botAnswer{status: http.StatusOK, body: strings.Join(lines, "\n")})
	dialTestClient(t, httpServer)
	past := func(from, limit int) []any {
		var errs []any
		for i := from; i < len(lines); i++ {
			errs = append(errs, map[string]any{"id": "h-" + strconv.Itoa(i), "error": map[string]any{"code": float64(CodeDenied), "message": "history: past the " + strconv.Itoa(limit) + " frames this response may run"}})
		}
		return errs
	}
	want := map[string][]any{
		"/full": past(maxAnswerFrames+answerFramesPerRecord, maxAnswerFrames+answerFramesPerRecord),
		"/thin": past(maxAnswerFrames, maxAnswerFrames),
	}
	errorCalls := make(map[string]botCall)
	for range 4 {
		call := next(t, bot.calls, "call")
		if call.params["errors"] != nil {
			errorCalls[call.path] = call
		} else if call.path == "/full" && len(call.params["memberships"].([]any)) != 1 {
			t.Fatalf("call of a join: %s", call.body)
		}
	}
	for path, errs := range want {
		if call := errorCalls[path]; !reflect.DeepEqual(call.params["errors"], errs) {
			t.Errorf("%s error call: %s, want errors %v", path, call.body, errs)
		}
	}
}

// With ext:push_filters' emojis, the trigger reactions matches only a
// change that adds or removes one of them, compared without U+FE0F (§4.7);
// registering again replaces the filters.
func TestWebhookReactionEmojisFilter(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/bugs": reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{"🐛", "❤", "🐛"}}),
	})
	app.mu.RLock()
	kept := app.pushes.Endpoint(ids["/bugs"]).Filters
	app.mu.RUnlock()
	// Kept fully qualified, each once.
	if !reflect.DeepEqual(kept, push.Filters{Emojis: []string{"🐛", "❤️"}}) {
		t.Fatalf("filters: %#v", kept)
	}
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	id, _ := save(t, alice, "report", map[string]any{"body": map[string]any{"text": "The deploy button does nothing"}})
	for _, step := range []struct {
		name   string
		emojis []string
		calls  bool
	}{
		{"an unrelated emoji", []string{"👍"}, false},
		{"adds 🐛", []string{"👍", "🐛"}, true},
		{"removes 👍 only", []string{"🐛"}, false},
		{"adds 🎉 only", []string{"🐛", "🎉"}, false},
		{"removes 🐛", []string{"🎉"}, true},
		// ❤ is ❤️ (U+FE0F) as the filter has it, and so is the set.
		{"adds ❤️", []string{"🎉", "❤️"}, true},
		{"removes ❤", []string{"🎉"}, true},
		{"adds ❤", []string{"❤"}, true},
		{"clears the set", nil, true},
	} {
		set := react(t, alice, step.name, id, step.emojis...)
		if !step.calls {
			callsTo(t, bot, 0)
			continue
		}
		if p := callsTo(t, bot, 1)["/bugs"].params; !reflect.DeepEqual(p["reactions"], []any{set}) {
			t.Fatalf("%s: %v", step.name, p)
		}
	}
	// Registering again without ext replaces the filters: every change
	// matches.
	robo.drain(t)
	registerHook(t, robo, bot, "/bugs", map[string]any{"triggers": []any{"reactions"}})
	app.mu.RLock()
	kept = app.pushes.Endpoint(ids["/bugs"]).Filters
	app.mu.RUnlock()
	if !kept.IsZero() {
		t.Fatalf("filters after registering again: %#v", kept)
	}
	react(t, alice, "thumbs", id, "👍")
	callsTo(t, bot, 1)
}

// With ext:push_filters' emojis_on_mine, the trigger reactions matches a
// change of one of them only on the account's own messages; with emojis
// too, a change that either one selects. all_public_rooms needs only one
// of them.
func TestWebhookReactionEmojisOnMineFilter(t *testing.T) {
	app, httpServer, _, host, token := webhookTestServer(t)
	robo, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/both": reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{"📣"}, "emojis_on_mine": []any{"👍", "🥷"}, "all_public_rooms": true}),
		"/mine": reactionFilters([]any{"reactions"}, map[string]any{"emojis_on_mine": []any{"👍"}, "all_public_rooms": true}),
	})
	app.mu.RLock()
	both, mine := app.pushes.Endpoint(ids["/both"]).Filters, app.pushes.Endpoint(ids["/mine"]).Filters
	app.mu.RUnlock()
	if !reflect.DeepEqual(both, push.Filters{Emojis: []string{"📣"}, EmojisOnMine: []string{"👍", "🥷"}, AllPublicRooms: true}) ||
		!reflect.DeepEqual(mine, push.Filters{EmojisOnMine: []string{"👍"}, AllPublicRooms: true}) {
		t.Fatalf("filters: %#v, %#v", both, mine)
	}
	hooks := host.Webhooks("robo")
	if i := slices.IndexFunc(hooks, func(w Webhook) bool { return w.EndpointID == ids["/mine"] }); i < 0 || hooks[i].ReactionEmojis != nil || !slices.Equal(hooks[i].ReactionEmojisOnMine, []string{"👍"}) {
		t.Fatalf("webhooks: %#v", hooks)
	}
	out, _ := runCommand(t, robo, "/webhook")
	if text := noticeText(t, out[len(out)-1]); !strings.Contains(text, "Its reactions are those that add or remove 📣, and on its own messages 👍 🥷.") ||
		!strings.Contains(text, "Its reactions are those on its own messages that add or remove 👍.") {
		t.Fatalf("/webhook: %s", text)
	}
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	theirs, _ := save(t, alice, "post", map[string]any{"body": map[string]any{"text": "Ship it"}})
	robo.drain(t)
	own, _ := save(t, robo, "prompt", map[string]any{"body": map[string]any{"text": "May I publish this?"}})
	alice.drain(t)
	for _, step := range []struct {
		name, messageID string
		emojis          []string
		paths           []string
	}{
		{"👍 on another's message", theirs, []string{"👍"}, nil},
		{"📣 on another's message", theirs, []string{"👍", "📣"}, []string{"/both"}},
		{"👍 on the bot's message", own, []string{"👍"}, []string{"/both", "/mine"}},
		{"🎉 on the bot's message", own, []string{"👍", "🎉"}, nil},
		{"📣 on the bot's message", own, []string{"👍", "🎉", "📣"}, []string{"/both"}},
		{"removes 👍 from the bot's message", own, []string{"🎉", "📣"}, []string{"/both", "/mine"}},
		{"swaps 📣 for 🥷 on the bot's message", own, []string{"🎉", "🥷"}, []string{"/both"}},
	} {
		set := react(t, alice, step.name, step.messageID, step.emojis...)
		calls := callsTo(t, bot, len(step.paths))
		for _, path := range step.paths {
			if p := calls[path].params; !reflect.DeepEqual(p["reactions"], []any{set}) {
				t.Fatalf("%s: %s: %v", step.name, path, p)
			}
		}
	}
	// The account's own change matches nothing (§4.9.2).
	robo.drain(t)
	react(t, robo, "own", own, "👍")
	callsTo(t, bot, 0)
	// An empty emojis_on_mine filters nothing, and fails.
	empty := reactionFilters([]any{"reactions"}, map[string]any{"emojis_on_mine": []any{}})
	empty["kind"], empty["url"] = "webhook", bot.URL+"/empty"
	robo.drain(t)
	robo.expectError(t, "push_register", "empty", empty, CodeInvalidParams)
}

// With ext:push_filters' all_public_rooms, the trigger reactions also
// matches in the public rooms the bot has not joined, never in a private
// one it cannot see; the call lists the room, whose token acts in it, as
// any room the call lists (§4.9.4). Without it, a room the bot has not
// joined matches nothing.
func TestWebhookReactionsInAllPublicRooms(t *testing.T) {
	app, httpServer, _, host, token := webhookTestServer(t)
	robo, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/joined": {"triggers": []any{"reactions"}},
		"/public": reactionFilters([]any{"reactions"}, map[string]any{"all_public_rooms": true, "emojis": []any{"🐛"}}),
	})
	// The owner controls show the filters (Host.Webhooks, /webhook).
	hooks := host.Webhooks("robo")
	if i := slices.IndexFunc(hooks, func(w Webhook) bool { return w.EndpointID == ids["/public"] }); i < 0 || !hooks[i].AllPublicRooms || !slices.Equal(hooks[i].ReactionEmojis, []string{"🐛"}) {
		t.Fatalf("webhooks: %#v", hooks)
	}
	before, _ := runCommand(t, robo, "/webhook")
	if text := noticeText(t, before[len(before)-1]); !strings.Contains(text, "Its reactions are those that add or remove 🐛. Its reactions come from every public room, joined or not.") {
		t.Fatalf("/webhook: %s", text)
	}
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	_ = robo.ws.CloseNow()
	lobby, _ := saveRoom(t, alice, "lobby", map[string]any{"title": "Lobby"})
	secret, _ := saveRoom(t, alice, "secret", map[string]any{"title": "Secret", "private": true})
	inLobby, _ := save(t, alice, "lobby-report", map[string]any{"room_id": lobby, "body": map[string]any{"text": "Crash on start"}})
	inSecret, _ := save(t, alice, "secret-report", map[string]any{"room_id": secret, "body": map[string]any{"text": "Crash on start"}})
	inGeneral, _ := save(t, alice, "general-report", map[string]any{"body": map[string]any{"text": "Crash on start"}})
	callsTo(t, bot, 0)

	react(t, alice, "secret-bug", inSecret, "🐛")
	callsTo(t, bot, 0)
	react(t, alice, "general-bug", inGeneral, "🐛")
	callsTo(t, bot, 2)

	bot.answer("/public", botAnswer{status: http.StatusOK, body: `{"method":"reactions","id":"ack","params":{"message_id":"` + inLobby + `","emojis":["👀"]}}`})
	set := react(t, alice, "lobby-bug", inLobby, "🐛")
	call := callsTo(t, bot, 1)["/public"]
	p := call.params
	if !reflect.DeepEqual(p["reactions"], []any{set}) || len(p["messages"].([]any)) != 1 || p["messages"].([]any)[0].(map[string]any)["message_id"] != inLobby {
		t.Fatalf("call of a public room's reaction: %s", call.body)
	}
	if rooms := p["rooms"].([]any); len(rooms) != 1 || rooms[0].(map[string]any)["room_id"] != lobby {
		t.Fatalf("rooms: %#v", p["rooms"])
	}
	ack := alice.notification(t, "reactions")
	if ack["message_id"] != inLobby || ack["reactions"].([]any)[0].(map[string]any)["from"].(map[string]any)["user_id"] != "robo" {
		t.Fatalf("the answer's reaction: %#v", ack)
	}
	app.mu.RLock()
	joined := app.users.Get("robo").joined[lobby] != nil
	app.mu.RUnlock()
	if joined {
		t.Fatal("the bot joined the public room")
	}
	// The filter emojis still applies there.
	react(t, alice, "lobby-thumbs", inLobby, "🐛", "👍")
	callsTo(t, bot, 0)
}

// A registration depends on each of its filters (ext:push_filters): one
// the server does not apply, an unknown one included, or a filter of a
// trigger the registration does not have, fails it with invalid_params,
// and registers nothing. all_public_rooms is the server's policy's: a
// bot's alone, and only with emojis (denied).
func TestWebhookPushFiltersRefused(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	for name, params := range map[string]map[string]any{
		"an unknown trigger's filters": {"triggers": []any{"reactions", "mentions"}, "ext": map[string]any{"push_filters": map[string]any{"mentions": map[string]any{"rooms": []any{"general"}}}}},
		"an unknown filter":            reactionFilters([]any{"reactions"}, map[string]any{"users": []any{"alice"}}),
		"an unknown filter beside":     reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{"🐛"}, "rooms": []any{"general"}}),
		"emojis not an array":          reactionFilters([]any{"reactions"}, map[string]any{"emojis": "🐛"}),
		"emojis null":                  reactionFilters([]any{"reactions"}, map[string]any{"emojis": nil}),
		"emojis empty":                 reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{}}),
		"emojis not strings":           reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{1}}),
		"an empty emoji":               reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{"\uFE0F"}}),
		"all_public_rooms not a bool":  reactionFilters([]any{"reactions"}, map[string]any{"all_public_rooms": "yes"}),
		"reactions not an object":      {"triggers": []any{"reactions"}, "ext": map[string]any{"push_filters": map[string]any{"reactions": []any{"🐛"}}}},
		"push_filters not an object":   {"triggers": []any{"reactions"}, "ext": map[string]any{"push_filters": true}},
		"without the trigger":          reactionFilters([]any{"mentions", "records"}, map[string]any{"emojis": []any{"🐛"}}),
		"with the default triggers":    {"ext": map[string]any{"push_filters": map[string]any{"reactions": map[string]any{"all_public_rooms": true}}}},
		// A key of reactions fails without the trigger even when it
		// filters nothing.
		"all_public_rooms false without the trigger": reactionFilters([]any{"records"}, map[string]any{"all_public_rooms": false}),
		"no filter without the trigger":              reactionFilters([]any{"records"}, map[string]any{}),
	} {
		params["kind"], params["url"] = "webhook", bot.URL+"/refused"
		if failure, _ := robo.call(t, "push_register", "refused-"+strings.ReplaceAll(name, " ", "-"), params)["error"].(map[string]any); failure["code"] != float64(CodeInvalidParams) ||
			!strings.HasPrefix(failure["message"].(string), "ext.push_filters") {
			t.Errorf("%s: %#v", name, failure)
		}
	}
	// webpush supports no reactions, so its filters do not apply.
	alice := dialTestClient(t, httpServer)
	_, keys := testSubscription(t)
	webpush := map[string]any{
		"kind": "webpush", "url": "https://push.example/sub", "subscription_keys": keys,
		"triggers": []any{"mentions", "reactions"}, "ext": map[string]any{"push_filters": map[string]any{"reactions": map[string]any{"emojis": []any{"🐛"}}}},
	}
	alice.expectError(t, "push_register", "webpush", webpush, CodeInvalidParams)
	// An account that is not a bot may not have all_public_rooms, nor a
	// webhook, on this server.
	public := reactionFilters([]any{"reactions"}, map[string]any{"all_public_rooms": true})
	public["kind"], public["url"] = "webhook", bot.URL+"/alice"
	alice.expectError(t, "push_register", "public", public, CodeDenied)
	app.mu.RLock()
	bots, others, left := mayFilterAllPublicRooms(app.users.Get("robo")), mayFilterAllPublicRooms(app.users.Get(alice.userID)), app.pushes.Count("robo")+app.pushes.Count(alice.userID)
	app.mu.RUnlock()
	if !bots || others {
		t.Fatal("all_public_rooms is a bot's alone")
	}
	if left != 0 {
		t.Fatalf("the refused registrations left %d", left)
	}
	// all_public_rooms needs emojis, by the server's policy: a bot follows
	// every public room only for the emoji it acts on.
	everything := reactionFilters([]any{"reactions"}, map[string]any{"all_public_rooms": true})
	everything["kind"], everything["url"] = "webhook", bot.URL+"/everything"
	robo.drain(t)
	if failure, _ := robo.call(t, "push_register", "everything", everything)["error"].(map[string]any); failure["code"] != float64(CodeDenied) ||
		failure["message"] != allPublicRoomsWithoutEmojis {
		t.Fatalf("all_public_rooms without emojis: %#v", failure)
	}
	app.mu.RLock()
	left = app.pushes.Count("robo")
	app.mu.RUnlock()
	if left != 0 {
		t.Fatalf("all_public_rooms without emojis registered %d", left)
	}
	// Other members of ext are no filters, and an ext that is no object
	// holds none: push_register ignores them, as other fields.
	robo.drain(t)
	registerHook(t, robo, bot, "/other", map[string]any{"ext": map[string]any{"other": map[string]any{"x": 1}}})
	registerHook(t, robo, bot, "/scalar", map[string]any{"ext": "x"})
}

// Filters are kept with their registration in the store (§4.9.1), and
// apply after a restart.
func TestWebhookPushFiltersAfterRestart(t *testing.T) {
	memory := store.NewMemory()
	app, httpServer, _, _, token := webhookTestServer(t, func(c *Config) { c.Store = memory })
	_, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/bugs": reactionFilters([]any{"reactions"}, map[string]any{"emojis": []any{"🐛"}, "all_public_rooms": true}),
	})
	shutdown(t, app)

	app, httpServer, _, _, _ = webhookTestServer(t, func(c *Config) { c.Store = memory })
	waitHook(t, app, ids["/bugs"], "on")
	app.mu.RLock()
	p := app.pushes.Endpoint(ids["/bugs"])
	kept, triggers := p.Filters, p.Triggers
	app.mu.RUnlock()
	if !reflect.DeepEqual(kept, push.Filters{Emojis: []string{"🐛"}, AllPublicRooms: true}) || triggers != triggerReactions {
		t.Fatalf("after a restart: %v, %#v", triggers.Names(), kept)
	}
	alice := dialTestClient(t, httpServer)
	lobby, _ := saveRoom(t, alice, "lobby", map[string]any{"title": "Lobby"})
	id, _ := save(t, alice, "report", map[string]any{"room_id": lobby, "body": map[string]any{"text": "Crash on start"}})
	react(t, alice, "thumbs", id, "👍")
	callsTo(t, bot, 0)
	set := react(t, alice, "bug", id, "👍", "🐛")
	if p := callsTo(t, bot, 1)["/bugs"].params; !reflect.DeepEqual(p["reactions"], []any{set}) {
		t.Fatalf("call after a restart: %v", p)
	}
}

// A move logs the message's reaction sets again in its new room, a
// reactions record of sets that no one changed: the trigger records
// selects it, in a room the bot joined, and the trigger reactions does
// not (§4.9.2).
func TestWebhookMoveReactionsRecordOnlyRecords(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, _ := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/records":   {"triggers": []any{"records"}},
		"/reactions": {"triggers": []any{"reactions"}},
	})
	alice := dialTestClient(t, httpServer)
	callsTo(t, bot, 1) // alice's join, a record
	side, _ := saveRoom(t, alice, "side", map[string]any{"title": "Side"})
	robo.drain(t)
	robo.request(t, "room_join", "join-side", map[string]any{"room_id": side})
	callsTo(t, bot, 2) // the bot's join calls each of its webhooks
	alice.drain(t)
	id, _ := save(t, alice, "report", map[string]any{"body": map[string]any{"text": "Crash on start"}})
	callsTo(t, bot, 1)
	set := react(t, alice, "bug", id, "🐛")
	if got := callsTo(t, bot, 2); !reflect.DeepEqual(got["/reactions"].params["reactions"], []any{set}) {
		t.Fatalf("call of the reaction: %s", got["/reactions"].body)
	}
	robo.drain(t)

	before, _ := alice.request(t, "message", "move", map[string]any{"message_id": id, "room_id": side, "body": map[string]any{"text": "Crash on start"}})
	if !reflect.DeepEqual(methods(before), []string{"message", "reactions"}) {
		t.Fatalf("move frames: %#v", before)
	}
	carried := notificationParams(t, before[1], "reactions")
	p := callsTo(t, bot, 1)["/records"].params
	if !reflect.DeepEqual(p["reactions"], []any{carried}) || len(p["messages"].([]any)) != 1 {
		t.Fatalf("records call of the move: %v", p)
	}
}

// A reacted message's snapshot is left out of a call when the bot cannot
// see the room the message is in by then, and so is that room from the
// call's token (§4.9.4). A message moves only to a room as many can see,
// so here it moves from ops to an open thread of secret, two private rooms
// of alice and the bot, and the bot is removed from secret, which hides
// the thread, before the call: the bot's leave of secret calls with the
// set, left lists secret and the thread it hides, and the token names
// secret, whose membership record the call carries, but not the thread.
func TestWebhookReactedMessageMovedOutOfSight(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, ids := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/reactions": {"triggers": []any{"reactions"}},
	})
	alice := dialTestClient(t, httpServer)
	ops, _ := saveRoom(t, alice, "ops", map[string]any{"title": "Ops", "private": true})
	secret, _ := saveRoom(t, alice, "secret", map[string]any{"title": "Secret", "private": true})
	for _, room := range []string{ops, secret} {
		alice.request(t, "room_join", "add-robo-"+room, map[string]any{"room_id": room, "user_id": "robo"})
	}
	// The bot's joins, each called.
	for range 2 {
		next(t, bot.calls, "call of a join")
	}
	_ = robo.ws.CloseNow()
	open, _ := saveRoom(t, alice, "open", map[string]any{"title": "Open", "parent_room_id": secret, "private": false})
	id, _ := save(t, alice, "report", map[string]any{"room_id": ops, "body": map[string]any{"text": "Crash on start"}})
	callsTo(t, bot, 0)

	// The calls are held while the message moves and the bot is removed,
	// so that the set rides in the next call.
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
	p := app.pushes.Endpoint(ids["/reactions"])
	app.pushes.Remove(p)
	p.URL = gate.URL + "/reactions"
	app.pushes.Add(p)
	app.unlock()
	react(t, alice, "held", id, "👀")
	<-arrived
	set := react(t, alice, "bug", id, "🐛")
	alice.request(t, "message", "move", map[string]any{"message_id": id, "room_id": open, "body": map[string]any{"text": "Crash on start"}})
	alice.request(t, "room_leave", "remove-robo", map[string]any{"room_id": secret, "user_id": "robo"})
	close(hold)
	next(t, bot.calls, "held call")
	call := callsTo(t, bot, 1)["/reactions"]
	params := call.params
	if !reflect.DeepEqual(params["reactions"], []any{set}) || params["messages"] != nil ||
		!reflect.DeepEqual(params["left"], []any{map[string]any{"room_id": secret}, map[string]any{"room_id": open}}) {
		t.Fatalf("call of a set whose message the bot no longer sees: %s", call.body)
	}
	for _, room := range params["rooms"].([]any) {
		if room.(map[string]any)["room_id"] == open {
			t.Fatalf("rooms list the hidden thread: %#v", params["rooms"])
		}
	}
	grant, ok := app.hookTokens.Parse(params["token"].(string), time.Now())
	if !ok || !app.hookTokens.NamesRoom(grant, ops) || !app.hookTokens.NamesRoom(grant, secret) || app.hookTokens.NamesRoom(grant, open) {
		t.Fatalf("the token names ops %v, secret %v, the thread %v", app.hookTokens.NamesRoom(grant, ops), app.hookTokens.NamesRoom(grant, secret), app.hookTokens.NamesRoom(grant, open))
	}
}

// all_public_rooms matches in a thread of a public room, which the bot
// has not joined, as in any public room (ext:push_filters). A thread of a
// private room the bot is not in is hidden from it (§4.2.4), and matches
// nothing: one that takes the room's private, as a thread does by
// default, and one made not private, which only the room hides.
func TestWebhookReactionsInThreads(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, bot, _ := reactionsHooks(t, app, httpServer, token, map[string]map[string]any{
		"/joined": {"triggers": []any{"reactions"}},
		"/public": reactionFilters([]any{"reactions"}, map[string]any{"all_public_rooms": true, "emojis": []any{"🐛"}}),
	})
	alice := dialTestClient(t, httpServer)
	_ = robo.ws.CloseNow()
	thread, _ := saveRoom(t, alice, "thread", map[string]any{"title": "Thread", "parent_room_id": "general"})
	secret, _ := saveRoom(t, alice, "secret", map[string]any{"title": "Secret", "private": true})
	hidden, _ := saveRoom(t, alice, "hidden", map[string]any{"title": "Hidden", "parent_room_id": secret})
	open, _ := saveRoom(t, alice, "open", map[string]any{"title": "Open", "parent_room_id": secret, "private": false})
	inThread, _ := save(t, alice, "thread-report", map[string]any{"room_id": thread, "body": map[string]any{"text": "Crash on start"}})
	inHidden, _ := save(t, alice, "hidden-report", map[string]any{"room_id": hidden, "body": map[string]any{"text": "Crash on start"}})
	inOpen, _ := save(t, alice, "open-report", map[string]any{"room_id": open, "body": map[string]any{"text": "Crash on start"}})
	app.mu.RLock()
	hiddenPrivate, openPrivate := app.rooms.Get(hidden).Private(), app.rooms.Get(open).Private()
	app.mu.RUnlock()
	if !hiddenPrivate || openPrivate {
		t.Fatalf("hidden private %v, open private %v", hiddenPrivate, openPrivate)
	}
	callsTo(t, bot, 0)

	react(t, alice, "hidden-bug", inHidden, "🐛")
	callsTo(t, bot, 0)
	react(t, alice, "open-bug", inOpen, "🐛")
	callsTo(t, bot, 0)

	set := react(t, alice, "thread-bug", inThread, "🐛")
	call := callsTo(t, bot, 1)["/public"]
	p := call.params
	if !reflect.DeepEqual(p["reactions"], []any{set}) || len(p["messages"].([]any)) != 1 || p["messages"].([]any)[0].(map[string]any)["message_id"] != inThread {
		t.Fatalf("call of a reaction in a public room's thread: %s", call.body)
	}
	if rooms := p["rooms"].([]any); len(rooms) != 1 || rooms[0].(map[string]any)["room_id"] != thread {
		t.Fatalf("rooms: %#v", p["rooms"])
	}
}
