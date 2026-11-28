package apron

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"testing"
)

// A body ParseBody takes is the Body it decodes as (Body.UnmarshalJSONFrom),
// the fields it carried and the members it does not know included.
func TestParseBodyDecodes(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"text":"hi"}`,
		` { "text" : "", "format" : "markdown", "mentions": [], "x": {"y": [1, 2]} } `,
		`{"mentions":["a","b"],"embeds":[{"kind":"image","url":"u"}],"z":null,"text":"é"}`,
		`{"embeds":[],"format":"plain"}`,
		`{"text":"a\"b\u00e9\n\ud83d\ude00 \\","format":"pl\u0061in"}`,
		"{\"text\":\"\x7f tab\\t\"}",
	} {
		got, err := ParseBody(jsontext.Value(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		var want Body
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: parsed %#v, decodes as %#v", raw, got, want)
		}
	}
}

// A history result with its records raw is the result with them decoded
// into its arrays.
func TestHistoryResultRaw(t *testing.T) {
	typed := HistoryResult{
		Rooms:      []Room{{RoomID: "general", LogID: 5}},
		Messages:   []Message{{MessageID: 6, LogID: 7, RoomID: "general", From: User{UserID: "a", Name: "é"}, Body: Body{Text: "hi"}}},
		FirstLogID: 5, LastLogID: 7, More: true, LatestLogID: 9, HistoryLogID: 1,
	}
	raw := HistoryResult{FirstLogID: 5, LastLogID: 7, More: true, LatestLogID: 9, HistoryLogID: 1}
	for _, r := range typed.Rooms {
		encoded, _ := Marshal(r)
		raw.Raw.Rooms = append(raw.Raw.Rooms, encoded)
	}
	for _, m := range typed.Messages {
		encoded, _ := Marshal(m)
		raw.Raw.Messages = append(raw.Raw.Messages, encoded)
	}
	want, err := Marshal(typed)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Marshal(raw)
	if err != nil || string(got) != string(want) {
		t.Errorf("raw: %s, %v; want %s", got, err, want)
	}
	if empty, _ := Marshal(HistoryResult{Raw: RawRecords{Messages: []jsontext.Value{}}}); string(empty) != `{"more":false,"history_log_id":null}` {
		t.Errorf("empty: %s", empty)
	}
}

// A body decodes as it arrived, and encodes so again: a member it carried,
// null and empty too, is sent, one it left out is not, and members this
// package does not know are kept; values a body cannot have are refused.
func TestBodyUnmarshal(t *testing.T) {
	for raw, want := range map[string]string{
		`{}`:                                    `{}`,
		`{"text":"hi"}`:                         `{"text":"hi"}`,
		`{"text":null}`:                         `{"text":""}`,
		`{"text":"","mentions":[],"embeds":[]}`: `{"text":"","mentions":[],"embeds":[]}`,
		` { "x" : { "y" : [ 1 , 2 ] } , "text" : "a" , "z" : null } `:                             `{"text":"a","x":{"y":[1,2]},"z":null}`,
		`{"\u0074ext":"escaped name","t\u0065xt2":1}`:                                             `{"text":"escaped name","text2":1}`,
		`{"format":"markdown","mentions":["a","b"],"embeds":[{"kind":"image"},{ "kind" : "x" }]}`: `{"format":"markdown","mentions":["a","b"],"embeds":[{"kind":"image"},{"kind":"x"}]}`,
		`{"a":1,"b":2,"c":3}`: `{"a":1,"b":2,"c":3}`,
	} {
		var b Body
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		if got, err := json.Marshal(&b); err != nil || string(got) != want {
			t.Errorf("%s: encoded as %s, %v; want %s", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		`"x"`, `[]`, `{"text":5}`, `{"format":true}`, `{"mentions":"a"}`, `{"embeds":{}}`,
		"{\"text\":\"\xff\"}", "{\"x\":\"\xff\"}", `{"text":"a","text":"b"}`,
	} {
		var b Body
		if err := json.Unmarshal([]byte(raw), &b); err == nil {
			t.Errorf("%s was decoded", raw)
		}
	}
	// A message's body null is no body.
	var m Message
	if err := json.Unmarshal([]byte(`{"from":{"user_id":"a"},"body":null}`), &m); err != nil || !m.Body.IsZero() {
		t.Errorf("body null: %+v, %v", m.Body, err)
	}
}

// A message without a body has the zero Body, which is left out; one
// decoded with a body, {} too, keeps it, and null is none.
func TestMessageBodyValue(t *testing.T) {
	tombstone := Message{MessageID: 7, LogID: 9, RoomID: "general", From: User{UserID: "a"}, Deleted: true}
	if raw, _ := Marshal(tombstone); string(raw) != `{"deleted":true,"from":{"user_id":"a"},"log_id":"9","message_id":"7","room_id":"general"}` && bytes.Contains(raw, []byte("body")) {
		t.Errorf("a tombstone: %s", raw)
	}
	for raw, zero := range map[string]bool{
		`{"from":{"user_id":"a"}}`:                      true,
		`{"from":{"user_id":"a"},"body":null}`:          true,
		`{"from":{"user_id":"a"},"body":{}}`:            false,
		`{"from":{"user_id":"a"},"body":{"text":"hi"}}`: false,
		`{"from":{"user_id":"a"},"body":{"x":[1]}}`:     false,
	} {
		var m Message
		if err := json.Unmarshal([]byte(raw), &m); err != nil || m.Body.IsZero() != zero {
			t.Errorf("%s: zero %v, %v", raw, m.Body.IsZero(), err)
		}
		again, _ := Marshal(m)
		if zero == bytes.Contains(again, []byte(`"body"`)) {
			t.Errorf("%s encodes as %s", raw, again)
		}
	}
	if (&Body{}).HasContent() || (*Body)(nil).HasContent() || !(&Body{Text: "hi"}).HasContent() {
		t.Error("an empty body is not Empty")
	}
}

// Omit leaves a member out as a body decoded without it, and Include
// sends one empty too; Has tells which a body sends.
func TestBodyMembers(t *testing.T) {
	var b Body
	if err := json.Unmarshal([]byte(`{"text":"hi","mentions":[],"embeds":[{"kind":"x"}]}`), &b); err != nil {
		t.Fatal(err)
	}
	if !b.Has(BodyText) || !b.Has(BodyMentions) || !b.Has(BodyEmbeds) || b.Has(BodyFormat) {
		t.Fatalf("Has of %#v", b)
	}
	b.Omit(BodyEmbeds, BodyText)
	b.Include(BodyFormat)
	if got, _ := json.Marshal(&b); string(got) != `{"format":"","mentions":[]}` || b.Has(BodyText) || b.Embeds != nil {
		t.Fatalf("after Omit and Include: %s", got)
	}
	// A body built in Go sends its text until it is omitted.
	built := Body{}
	if !built.Has(BodyText) {
		t.Fatal("a built body does not send its text")
	}
	built.Omit(BodyText)
	if got, _ := json.Marshal(&built); string(got) != `{}` || built.IsZero() {
		t.Fatalf("a built body without text: %s", got)
	}
}
