package push

import (
	"encoding/json/jsontext"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTriggers(t *testing.T) {
	if got := (Urgent | Records).Names(); !slices.Equal(got, []string{"mentions", "replies", "private", "records"}) {
		t.Fatalf("Names = %v", got)
	}
	if got := Supported(Webhook).Names(); !slices.Equal(got, []string{"mentions", "replies", "private", "joined", "reactions", "records"}) {
		t.Fatalf("webhook's Names = %v", got)
	}
	if got := Triggers(0).Names(); got == nil || len(got) != 0 {
		t.Fatalf("no triggers = %#v, want []", got)
	}
	if ParseTriggers([]string{"joined", "ext:later", "unknown", "replies"}) != Joined|Replies {
		t.Fatal("ParseTriggers")
	}
	if Supported(WebPush)&Records != 0 || Supported(WebPush)&Unread == 0 || Supported(Webhook)&Unread != 0 || Supported(Webhook)&Records == 0 || Supported("other") != 0 ||
		Supported(WebPush)&Reactions != 0 || Supported(Webhook)&Reactions == 0 {
		t.Fatal("Supported")
	}
	if Default(WebPush) != Mentions|Replies || Default(Webhook) != Mentions|Replies|Private {
		t.Fatal("Default")
	}
}

func TestTable(t *testing.T) {
	now := time.Now()
	table := NewTable(nil)
	a := New(Registration{User: "ada", Kind: WebPush, URL: "https://b.example", Renewed: now})
	b := New(Registration{User: "ada", Kind: WebPush, URL: "https://a.example", Renewed: now.Add(-Expiry)})
	c := New(Registration{User: "bob", Kind: WebPush, URL: "https://a.example", Renewed: now})
	hook := New(Registration{User: "bot", Kind: Webhook, URL: "https://bot.example", EndpointID: "wh_1", Renewed: now.Add(-2 * Expiry)})
	for _, p := range []*Registration{a, b, c, hook} {
		table.Add(p)
	}
	if table.Len() != 4 || table.Count("ada") != 2 || table.Get("bob", "https://a.example") != c || table.Endpoint("wh_1") != hook {
		t.Fatal("lookups")
	}
	if got := table.Of("ada"); !slices.Equal(got, []*Registration{b, a}) {
		t.Fatalf("Of sorts by url: %v", got)
	}
	// A webhook never expires.
	if table.Oldest("ada") != b || !slices.Equal(table.Expired(now), []*Registration{b}) {
		t.Fatal("Oldest, Expired")
	}
	again := New(Registration{User: "ada", Kind: WebPush, URL: "https://b.example", Renewed: now})
	table.Add(again)
	if table.Remove(a) || table.Get("ada", a.URL) != again {
		t.Fatal("a replaced registration is removed")
	}
	// One registration for each url, of any kind (§4.9.1).
	other := New(Registration{User: "bot", Kind: WebPush, URL: "https://bot.example", Renewed: now})
	table.Add(other)
	if table.Endpoint("wh_1") != nil || table.Get("bot", "https://bot.example") != other {
		t.Fatal("a webpush registration did not replace the webhook of its url")
	}
	if !table.Remove(c) || table.Count("bob") != 0 {
		t.Fatal("Remove")
	}
	entries := table.Entries()
	if len(entries) != 4 {
		t.Fatalf("entries %v", entries)
	}
	for _, e := range entries {
		if (e.Value == nil) != (e.ID == Key("bob", "https://a.example")) {
			t.Fatalf("entry %s = %s", e.ID, e.Value)
		}
	}
}

// A registration's state, and its reason, which comes only while
// verifying, failing, or paused because the server stopped the failing
// calls (§4.9.1).
func TestState(t *testing.T) {
	p := Registration{Kind: Webhook}
	for i, step := range []struct {
		change        func()
		state, reason string
	}{
		{func() {}, "verifying", ""},
		{func() { p.Reason = "verification: HTTP 500 from the URL" }, "verifying", "verification: HTTP 500 from the URL"},
		{func() { p.Failing = true }, "failing", "verification: HTTP 500 from the URL"},
		{func() { p.Failing, p.Verified, p.Reason = false, true, "" }, "on", ""},
		{func() { p.Failing, p.Reason = true, "delivery: HTTP 503 from the URL" }, "failing", "delivery: HTTP 503 from the URL"},
		{func() { p.Stopped = true }, "paused", "delivery: HTTP 503 from the URL"},
		{func() { p.Paused = true }, "paused", ""},
		{func() { p.Stopped = false }, "paused", ""},
	} {
		step.change()
		if state, reason := p.StateReason(); state != step.state || reason != step.reason || p.State() != state {
			t.Fatalf("step %d: state %s, reason %q; want %s, %q", i, state, reason, step.state, step.reason)
		}
	}
	// Web Push has no verification: it is on until a push fails.
	web := Registration{Kind: WebPush}
	if state, _ := web.StateReason(); state != "on" {
		t.Fatalf("webpush: %s", state)
	}
	web.Failing, web.Reason = true, "delivery: HTTP 500 from the push service"
	if state, reason := web.StateReason(); state != "failing" || reason != web.Reason {
		t.Fatalf("failing webpush: %s, %q", state, reason)
	}
}

func TestDay(t *testing.T) {
	var d Day
	now := time.Date(2026, 1, 1, 23, 0, 0, 0, time.UTC)
	d.Accepted(now)
	d.Accepted(now)
	if d.Count(now) != 2 || d.Count(now.Add(2*time.Hour)) != 0 {
		t.Fatal("Day")
	}
}

// Restore keeps what keep accepts, deletes the others from the store, and
// keeps a registration stored by its url alone by its key. It keeps the
// triggers it supports of a registration's, and drops one whose triggers
// it supports none of. The store keeps older names, which
// older servers read: triggers as wake, a reason as error, and the mode
// thin as the format knock.
func TestRestore(t *testing.T) {
	table := NewTable(nil)
	keys := `"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"`
	err := table.Restore(map[string]jsontext.Value{
		"https://old.example":      jsontext.Value(`{"user":"ada","kind":"webpush","url":"https://old.example","wake":["mentions","unknown"],` + keys + `}`),
		"gone https://x.example":   jsontext.Value(`{"user":"gone","kind":"webpush","url":"https://x.example","wake":["mentions"],` + keys + `}`),
		"ada https://web.example":  jsontext.Value(`{"user":"ada","kind":"webpush","url":"https://web.example","device":"zz","wake":["replies"],` + keys + `}`),
		"ada https://none.example": jsontext.Value(`{"user":"ada","kind":"webpush","url":"https://none.example","wake":["ext:later"],` + keys + `}`),
		"bot https://bot.example":  jsontext.Value(`{"user":"bot","kind":"webhook","url":"https://bot.example","wake":["records"],"format":"knock","endpoint_id":"wh_1","verified":true,"failing":true,"error":"delivery: HTTP 503 from the URL"}`),
	}, func(p *Registration) bool { return p.User != "gone" })
	if err != nil {
		t.Fatal(err)
	}
	if p := table.Get("ada", "https://old.example"); p == nil || p.Triggers != Mentions {
		t.Fatalf("restored %#v", p)
	}
	if p := table.Endpoint("wh_1"); p == nil || p.Mode != ModeThin || p.Triggers != Records || p.State() != "failing" || p.Reason != "delivery: HTTP 503 from the URL" {
		t.Fatalf("restored webhook %#v", p)
	}
	var put, deleted []string
	for _, e := range table.Entries() {
		if e.Value == nil {
			deleted = append(deleted, e.ID)
		} else {
			put = append(put, e.ID)
		}
		if e.ID == "bot https://bot.example" && !strings.Contains(string(e.Value), `"wake":["records"]`) ||
			e.ID == "bot https://bot.example" && !strings.Contains(string(e.Value), `"format":"knock"`) ||
			e.ID == "bot https://bot.example" && !strings.Contains(string(e.Value), `"error":"delivery: HTTP 503 from the URL"`) {
			t.Fatalf("stored %s", e.Value)
		}
	}
	slices.Sort(put)
	slices.Sort(deleted)
	if !slices.Equal(put, []string{"ada https://old.example", "ada https://web.example", "bot https://bot.example"}) ||
		!slices.Equal(deleted, []string{"ada https://none.example", "gone https://x.example"}) {
		t.Fatalf("put %v, deleted %v", put, deleted)
	}
	if table.Restore(map[string]jsontext.Value{"k": jsontext.Value(`{"user":"ada","kind":"webpush","p256dh":"x","auth":"y","wake":[]}`)}, func(*Registration) bool { return true }) == nil {
		t.Fatal("bad keys restore")
	}
}

// ParseFilters reads ext.push_filters: filters of reactions alone, emojis
// and all_public_rooms, as given; anything else is a problem, which fails
// the registration.
func TestParseFilters(t *testing.T) {
	for raw, want := range map[string]Filters{
		`{}`:               {},
		`{"reactions":{}}`: {},
		`{"reactions":{"all_public_rooms":false}}`:                     {},
		`{"reactions":{"emojis":["🐛","❤"]}}`:                           {Emojis: []string{"🐛", "❤"}},
		` {"reactions": {"all_public_rooms": true, "emojis": ["🐛"]}} `: {Emojis: []string{"🐛"}, AllPublicRooms: true},
		`{"reactions":{"emojis_on_mine":["👍"]}}`:                       {EmojisOnMine: []string{"👍"}},
		`{"reactions":{"emojis":["📣"],"emojis_on_mine":["👍","👎"]}}`:    {Emojis: []string{"📣"}, EmojisOnMine: []string{"👍", "👎"}},
	} {
		got, keyed, problem := ParseFilters(jsontext.Value(raw))
		// Each key of a trigger is keyed, even one that filters nothing.
		wantKeyed := Reactions
		if raw == `{}` {
			wantKeyed = 0
		}
		if problem != "" || !reflect.DeepEqual(got, want) || keyed != wantKeyed {
			t.Errorf("%s: %#v, %v, %q", raw, got, keyed, problem)
		}
	}
	for _, raw := range []string{
		`[]`, `null`, `"reactions"`, `{"mentions":{}}`, `{"reactions":{},"ext:later":{}}`, `{"reactions":null}`, `{"reactions":[]}`,
		`{"reactions":{"users":["ada"]}}`, `{"reactions":{"emojis":"🐛"}}`, `{"reactions":{"emojis":null}}`, `{"reactions":{"emojis":[]}}`,
		`{"reactions":{"emojis":[1]}}`, `{"reactions":{"all_public_rooms":1}}`, `{"reactions":{"all_public_rooms":null}}`,
		`{"reactions":{"emojis":["🐛"],"emojis":["👍"]}}`, `{"reactions":{"emojis_on_mine":[]}}`, `{"reactions":{"emojis_on_mine":"👍"}}`,
	} {
		if got, _, problem := ParseFilters(jsontext.Value(raw)); problem == "" || !got.IsZero() {
			t.Errorf("%s: %#v, no problem", raw, got)
		}
	}
}

// The filter emojis passes a change that adds or removes one of them,
// compared without U+FE0F (§4.7), and every change without it.
func TestReactionChange(t *testing.T) {
	bugs := Filters{Emojis: []string{"🐛", "❤\uFE0F"}}
	for _, step := range []struct {
		before, after []string
		passes        bool
	}{
		{nil, []string{"👍"}, false},
		{[]string{"👍"}, []string{"👍", "🐛"}, true},
		{[]string{"👍", "🐛"}, []string{"🐛"}, false},
		{[]string{"🐛"}, nil, true},
		{nil, []string{"❤"}, true},
		{[]string{"❤"}, []string{"❤\uFE0F"}, false},
		{[]string{"❤\uFE0F", "👍"}, []string{"👍"}, true},
		{[]string{"🐛"}, []string{"🐛"}, false},
	} {
		for _, mine := range []bool{false, true} {
			if got := bugs.ReactionChange(step.before, step.after, mine); got != step.passes {
				t.Errorf("%q to %q: %v", step.before, step.after, got)
			}
			// emojis_on_mine passes the same changes, only on the user's own message.
			if got := (Filters{EmojisOnMine: bugs.Emojis}).ReactionChange(step.before, step.after, mine); got != (step.passes && mine) {
				t.Errorf("%q to %q, mine %v: emojis_on_mine %v", step.before, step.after, mine, got)
			}
		}
		if !(Filters{AllPublicRooms: true}).ReactionChange(step.before, step.after, false) {
			t.Errorf("%q to %q: without emojis, no change passes", step.before, step.after)
		}
	}
}

// The store keeps a registration's filters, as ext.push_filters has them;
// one with a filter this server does not apply, or of a trigger it does
// not have, is deleted, as the registration depends on it.
func TestRestoreFilters(t *testing.T) {
	table := NewTable(nil)
	filters := Filters{Emojis: []string{"🐛"}, EmojisOnMine: []string{"👍"}, AllPublicRooms: true}
	table.Add(New(Registration{User: "bot", Kind: Webhook, URL: "https://bot.example", EndpointID: "wh_1", Triggers: Reactions | Mentions, Filters: filters}))
	table.Add(New(Registration{User: "bot", Kind: Webhook, URL: "https://plain.example", EndpointID: "wh_2", Triggers: Mentions}))
	stored := make(map[string]jsontext.Value)
	for _, e := range table.Snapshot() {
		stored[e.ID] = e.Value
	}
	if value := string(stored["bot https://bot.example"]); !strings.Contains(value, `"filters":{"reactions":{"all_public_rooms":true,"emojis":["🐛"],"emojis_on_mine":["👍"]}}`) || strings.Contains(string(stored["bot https://plain.example"]), "filters") {
		t.Fatalf("stored %s", value)
	}
	stored["bot https://later.example"] = jsontext.Value(`{"user":"bot","kind":"webhook","url":"https://later.example","wake":["reactions"],"endpoint_id":"wh_3","filters":{"reactions":{"rooms":["general"]}}}`)
	stored["bot https://other.example"] = jsontext.Value(`{"user":"bot","kind":"webhook","url":"https://other.example","wake":["mentions","ext:later"],"endpoint_id":"wh_4","filters":{"reactions":{"emojis":["🐛"]}}}`)
	restored := NewTable(nil)
	if err := restored.Restore(stored, func(*Registration) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if p := restored.Endpoint("wh_1"); p == nil || !reflect.DeepEqual(p.Filters, filters) || p.Triggers != Reactions|Mentions {
		t.Fatalf("restored %#v", p)
	}
	if p := restored.Endpoint("wh_2"); p == nil || !p.Filters.IsZero() {
		t.Fatalf("restored %#v", p)
	}
	if restored.Endpoint("wh_3") != nil || restored.Endpoint("wh_4") != nil {
		t.Fatal("restored a registration with a filter that this server does not apply")
	}
}
