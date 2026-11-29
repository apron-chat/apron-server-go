package push

import (
	"encoding/json/jsontext"
	"slices"
	"testing"
	"time"
)

func TestWake(t *testing.T) {
	if got := (Urgent | Records).Names(); !slices.Equal(got, []string{"mentions", "replies", "private", "records"}) {
		t.Fatalf("Names = %v", got)
	}
	if got := Wake(0).Names(); got == nil || len(got) != 0 {
		t.Fatalf("no scopes = %#v, want []", got)
	}
	if ParseWake([]string{"joined", "ext:later", "badge", "replies"}) != Joined|Replies {
		t.Fatal("ParseWake")
	}
	if Supported(WebPush)&Records != 0 || Supported(Webhook)&Records == 0 || Supported("relay") != 0 {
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

func TestState(t *testing.T) {
	p := Registration{Kind: Webhook}
	for _, step := range []struct {
		change func()
		state  string
	}{
		{func() {}, "verifying"},
		{func() { p.Failing = true }, "failing"},
		{func() { p.Failing, p.Verified = false, true }, "on"},
		{func() { p.Failing = true }, "failing"},
		{func() { p.Paused = true }, "paused"},
	} {
		step.change()
		if got := p.State(); got != step.state {
			t.Fatalf("state %s, want %s", got, step.state)
		}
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
// keeps a registration stored by its url alone by its key. It drops what
// version 11 retired: relay registrations, and those that woke only for
// badge.
func TestRestore(t *testing.T) {
	table := NewTable(nil)
	keys := `"p256dh":"BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4","auth":"BTBZMqHH6r4Tts7J_aSIgg"`
	err := table.Restore(map[string]jsontext.Value{
		"https://old.example":       jsontext.Value(`{"user":"ada","kind":"webpush","url":"https://old.example","wake":["mentions"],` + keys + `}`),
		"gone https://x.example":    jsontext.Value(`{"user":"gone","kind":"webpush","url":"https://x.example","wake":["mentions"],` + keys + `}`),
		"ada https://web.example":   jsontext.Value(`{"user":"ada","kind":"webpush","url":"https://web.example","device":"zz","wake":["replies"],` + keys + `}`),
		"ada https://relay.example": jsontext.Value(`{"user":"ada","kind":"relay","url":"https://relay.example","token":"t","wake":["mentions"]}`),
		"ada https://badge.example": jsontext.Value(`{"user":"ada","kind":"webpush","url":"https://badge.example","wake":["badge"],` + keys + `}`),
		"bot https://bot.example":   jsontext.Value(`{"user":"bot","kind":"webhook","url":"https://bot.example","wake":["records"],"format":"knock","endpoint_id":"wh_1","verified":true,"error":"x"}`),
	}, func(p *Registration) bool { return p.User != "gone" })
	if err != nil {
		t.Fatal(err)
	}
	if p := table.Get("ada", "https://old.example"); p == nil || p.Wake != Mentions {
		t.Fatalf("restored %#v", p)
	}
	if p := table.Endpoint("wh_1"); p == nil || p.Format != FormatKnock || p.Wake != Records || p.State() != "on" || p.Error != "x" {
		t.Fatalf("restored webhook %#v", p)
	}
	var put, deleted []string
	for _, e := range table.Entries() {
		if e.Value == nil {
			deleted = append(deleted, e.ID)
		} else {
			put = append(put, e.ID)
		}
	}
	slices.Sort(put)
	slices.Sort(deleted)
	if !slices.Equal(put, []string{"ada https://old.example", "ada https://web.example", "bot https://bot.example"}) ||
		!slices.Equal(deleted, []string{"ada https://badge.example", "ada https://relay.example", "gone https://x.example"}) {
		t.Fatalf("put %v, deleted %v", put, deleted)
	}
	if table.Restore(map[string]jsontext.Value{"k": jsontext.Value(`{"user":"ada","kind":"webpush","p256dh":"x","auth":"y","wake":[]}`)}, func(*Registration) bool { return true }) == nil {
		t.Fatal("bad keys restore")
	}
}
