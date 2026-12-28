package apron_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

func TestExt(t *testing.T) {
	ext := apron.Ext{}.With("irc", map[string]any{"nick": "ada_"})
	if string(ext["irc"]) != `{"nick":"ada_"}` {
		t.Fatalf("With: %s", ext["irc"])
	}
	more := ext.With("tz", "Europe/Oslo").With("raw", jsontext.Value(` [1, 2] `))
	if len(ext) != 1 || len(more) != 3 || string(more["tz"]) != `"Europe/Oslo"` || string(more["raw"]) != `[1,2]` {
		t.Fatalf("With: %v, %v", ext, more)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("With of a value that cannot be encoded did not panic")
		}
	}()
	apron.Ext{}.With("bad", func() {})
}

// Get decodes what With encodes, and leaves v zero for a key that is not
// there, and for a value of another type.
func TestExtGet(t *testing.T) {
	type irc struct {
		Nick string `json:"nick"`
	}
	ext := apron.Ext{}.With("irc", irc{Nick: "ada_"}).With("tz", "UTC").With("none", nil)
	var got irc
	if !ext.Get("irc", &got) || got.Nick != "ada_" {
		t.Fatalf("Get(irc) = %+v", got)
	}
	got = irc{Nick: "stale"}
	if ext.Get("missing", &got) || got != (irc{}) {
		t.Fatalf("Get(missing) = %+v", got)
	}
	got = irc{Nick: "stale"}
	if ext.Get("tz", &got) || got != (irc{}) {
		t.Fatalf("Get(tz) into a struct = %+v", got)
	}
	got = irc{Nick: "stale"}
	if !ext.Get("none", &got) || got != (irc{}) {
		t.Fatalf("Get(none) = %+v", got)
	}
	var tz string
	if !ext.Get("tz", &tz) || tz != "UTC" {
		t.Fatalf("Get(tz) = %q", tz)
	}
	if (apron.Ext)(nil).Get("tz", &tz) || tz != "" {
		t.Fatalf("Get of a nil ext = %q", tz)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Get into a value that is no pointer did not panic")
		}
	}()
	ext.Get("tz", tz)
}

// The frames keep the members they have no field for, and send them again.
func TestUnknownMembers(t *testing.T) {
	for _, c := range []struct {
		name string
		v    any
		in   string
	}{
		{"body", &apron.Body{}, `{"text":"hi","color":"red","rich":{"a":[1,2]}}`},
		{"user", &apron.User{}, `{"user_id":"ada","name":"Ada","pronouns":"she/her"}`},
		{"room", &apron.Room{}, `{"room_id":"r","title":"R","topic_color":"#fff","ext":{"x":1}}`},
		{"room view", &apron.RoomView{}, `{"room_id":"r","member_count":2,"new_field":true}`},
		{"message", &apron.Message{}, `{"message_id":"5","log_id":"5","from":{"user_id":"ada"},"pinned":true}`},
		{"server", &apron.ServerInfo{}, `{"apron":11,"auth":["guest"],"future":{"x":1}}`},
		{"activity", &apron.Activity{}, `{"room_id":"r","from":{"user_id":"ada"},"typing":0,"ext:seen_at":"now"}`},
		{"embed write", &apron.EmbedWrite{}, `{"embed_id":"e1","kind":"upload","write_url":"https://chat.example/w/1","expires":"soon"}`},
		{"message result", &apron.MessageResult{}, `{"message_id":"5","embeds":[{"embed_id":"e1","kind":"append","write_url":"https://chat.example/w/1","x":1}],"note":true}`},
		{"command result", &apron.CommandResult{}, `{"embeds":[{"embed_id":"e1","kind":"terminal","write_url":"https://chat.example/w/1"}],"note":true}`},
	} {
		if err := json.Unmarshal([]byte(c.in), c.v); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		out, err := json.Marshal(c.v)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var want, got map[string]any
		_ = json.Unmarshal([]byte(c.in), &want)
		_ = json.Unmarshal(out, &got)
		w, _ := json.Marshal(want, json.Deterministic(true))
		g, _ := json.Marshal(got, json.Deterministic(true))
		if string(w) != string(g) {
			t.Errorf("%s: %s, want %s", c.name, out, c.in)
		}
	}
}

// An embed write encodes its fields in order, and what it has no field for
// after them, as it arrived.
func TestEmbedWrite(t *testing.T) {
	built := apron.MessageResult{MessageID: 5, Embeds: []apron.EmbedWrite{{EmbedID: "embed_1", Kind: "upload", WriteURL: "https://chat.example/w/1"}}}
	out, err := json.Marshal(built)
	if want := `{"message_id":"5","embeds":[{"embed_id":"embed_1","kind":"upload","write_url":"https://chat.example/w/1"}]}`; err != nil || string(out) != want {
		t.Fatalf("built: %s %v, want %s", out, err, want)
	}
	in := `{"embed_id":"embed_1","kind":"append","write_url":"https://chat.example/w/1","expires":"soon","limits":{"bytes":1}}`
	var write apron.EmbedWrite
	if err := json.Unmarshal([]byte(in), &write); err != nil || write.Kind != "append" || write.WriteURL != "https://chat.example/w/1" {
		t.Fatalf("decoded %+v %v", write, err)
	}
	if out, err := json.Marshal(write); err != nil || string(out) != in {
		t.Fatalf("decoded and encoded: %s %v, want %s", out, err, in)
	}
}

func TestEncode(t *testing.T) {
	for _, c := range []struct {
		n    apron.Notification
		want string
	}{
		{apron.StatusUpdate{RoomID: "random", Mute: apron.MuteFor(0)}, `{"method":"status","params":{"room_id":"random","mute":true}}`},
		{apron.StatusUpdate{Mute: apron.MuteFor(time.Hour)}, `{"method":"status","params":{"mute":3600}}`},
		{apron.Reactions{LogID: 11, MessageID: 3, RoomID: "r", Reactions: []apron.Reaction{{From: apron.User{UserID: "carol"}, Emojis: []string{"👍"}}}},
			`{"method":"reactions","params":{"log_id":"11","message_id":"3","room_id":"r","reactions":[{"from":{"user_id":"carol"},"emojis":["👍"]}]}}`},
		{apron.UserUpdate{New: apron.CurrentUser{UserID: "ada", Cleared: []string{"roles"}}}, `{"method":"user","params":{"new":{"user_id":"ada","roles":[]}}}`},
		{apron.RoomUpdate{Left: []apron.RoomRef{{RoomID: "r"}}}, `{"method":"room_update","params":{"left":[{"room_id":"r"}]}}`},
		{apron.Notice("", "hi"), `{"method":"message","params":{"from":{"user_id":"~private","name":"Only you"},"body":{"text":"hi"}}}`},
		{apron.Activity{RoomID: "general", From: apron.User{UserID: "alice"}, Typing: apron.TypingFor(8 * time.Second), ReadMessageID: 1724803312050},
			`{"method":"activity","params":{"from":{"user_id":"alice"},"read_message_id":"1724803312050","room_id":"general","typing":8}}`},
		{apron.Activity{RoomID: "r", From: apron.User{UserID: "bob", Name: "Bob"}, Typing: apron.TypingFor(0)}, `{"method":"activity","params":{"from":{"user_id":"bob","name":"Bob"},"room_id":"r","typing":0}}`},
	} {
		frame, err := apron.Encode(c.n)
		if err != nil || string(frame) != c.want {
			t.Errorf("Encode(%T) = %s, %v; want %s", c.n, frame, err, c.want)
		}
	}
	if _, err := apron.Encode[apron.Notification](nil); err == nil {
		t.Error("Encode(nil) succeeded")
	}
	// Marshal encodes as frames are: keys sorted, a nil slice as [] and a
	// nil map as {}, HTML characters as they are.
	if got, err := apron.Marshal(map[string]any{"b": []string(nil), "c": map[string]int(nil), "a": "<&>"}); err != nil || string(got) != `{"a":"<&>","b":[],"c":{}}` {
		t.Errorf("Marshal = %s, %v", got, err)
	}
	var mute apron.Mute
	for raw, want := range map[string]apron.Mute{"true": apron.MuteFor(0), "false": {State: apron.Unmuted}, "60": apron.MuteFor(time.Minute)} {
		if err := json.Unmarshal([]byte(raw), &mute); err != nil || mute != want {
			t.Errorf("mute %s: %+v %v", raw, mute, err)
		}
	}
	for _, raw := range []string{"0", "null", `"x"`, "1.5"} {
		if json.Unmarshal([]byte(raw), &mute) == nil {
			t.Errorf("mute %s was accepted", raw)
		}
	}
}

func TestCurrentUser(t *testing.T) {
	u := apron.CurrentUser{UserID: "ada", Name: "Ada", Avatar: "https://a", Ext: apron.Ext{}.With("tz", "UTC"), Cleared: []string{"avatar", "roles", "ext"}}
	out, err := json.Marshal(u)
	if err != nil || string(out) != `{"user_id":"ada","name":"Ada","avatar":"","roles":[],"ext":{}}` {
		t.Fatalf("marshal: %s %v", out, err)
	}
	var back apron.CurrentUser
	if err := json.Unmarshal(out, &back); err != nil || back.Name != "Ada" || !slices.Equal(back.Cleared, []string{"avatar", "roles", "ext"}) {
		t.Fatalf("unmarshal: %+v %v", back, err)
	}
	if _, err := json.Marshal(apron.CurrentUser{UserID: "ada", Cleared: []string{"user_id"}}); err == nil {
		t.Fatal("cleared user_id was encoded")
	}
	// Without Cleared, it is the User.
	if out, _ := json.Marshal(apron.CurrentUser{UserID: "ada", Roles: []string{"op"}}); string(out) != `{"user_id":"ada","roles":["op"]}` {
		t.Fatalf("plain: %s", out)
	}
}

func TestPatch(t *testing.T) {
	old := apron.User{UserID: "ada", Name: "Ada", Roles: []string{"op"}, Status: "online", Ext: apron.Ext{"irc": jsontext.Value(`{"nick":"a"}`), "tz": jsontext.Value(`"UTC"`), "keep": jsontext.Value(`1`)}}
	if _, changed := old.Patch(old); changed {
		t.Fatal("an unchanged user patched")
	}
	cur := old
	cur.Roles = nil
	cur.Name = "Ada L"
	cur.Status = ""
	cur.Ext = apron.Ext{"tz": jsontext.Value(`"Europe/Oslo"`), "keep": jsontext.Value(`1`)}
	patch, changed := cur.Patch(old)
	if !changed {
		t.Fatal("no change")
	}
	out, _ := json.Marshal(patch, json.Deterministic(true))
	if want := `{"user_id":"ada","name":"Ada L","roles":[],"status":"","ext":{"irc":{},"tz":"Europe/Oslo"}}`; string(out) != want {
		t.Fatalf("patch = %s, want %s", out, want)
	}
	// Another user, or none: all of it.
	if patch, changed := cur.Patch(apron.User{}); !changed || patch.Name != "Ada L" || len(patch.Ext) != 2 || patch.Cleared != nil {
		t.Fatalf("from nothing: %+v", patch)
	}
}

// A complete object carries every field the server publishes, those the
// user has empty as their empty values, whatever the client kept (§3.3.1):
// roles: [] for a user without roles; and seen never, nor what the server
// does not publish.
func TestCompleteWith(t *testing.T) {
	ada := apron.User{UserID: "ada", Name: "Ada", Status: "online"}
	for _, c := range []struct {
		old       apron.User
		published []string
		want      string
	}{
		// Signing in: the client keeps nothing.
		{apron.User{}, []string{"name", "roles", "status"}, `{"user_id":"ada","name":"Ada","roles":[],"status":"online"}`},
		{apron.User{}, apron.ProfileFields(), `{"user_id":"ada","name":"Ada","avatar":"","roles":[],"status":"online","ext":{}}`},
		{apron.User{}, nil, `{"user_id":"ada","name":"Ada","status":"online"}`},
		{apron.User{}, []string{"seen", "user_id", "nope"}, `{"user_id":"ada","name":"Ada","status":"online"}`},
		// A me result: what old had and ada has not is cleared too, once.
		{apron.User{UserID: "ada", Avatar: "https://a.example/1.png", Roles: []string{"op"}}, []string{"roles"}, `{"user_id":"ada","name":"Ada","avatar":"","roles":[],"status":"online"}`},
	} {
		complete := ada.CompleteWith(c.old, c.published...)
		got, err := json.Marshal(complete, json.Deterministic(true))
		if err != nil || string(got) != c.want {
			t.Errorf("published %v, old %+v: %s, %v; want %s", c.published, c.old, got, err, c.want)
		}
		if !slices.IsSortedFunc(complete.Cleared, func(a, b string) int {
			return slices.Index(apron.ProfileFields(), a) - slices.Index(apron.ProfileFields(), b)
		}) || len(slices.Compact(slices.Clone(complete.Cleared))) != len(complete.Cleared) {
			t.Errorf("published %v: Cleared %v, not in User's order once each", c.published, complete.Cleared)
		}
	}
	if fields := apron.ProfileFields(); !slices.Equal(fields, []string{"name", "avatar", "roles", "status", "ext"}) {
		t.Errorf("ProfileFields: %v", fields)
	}
}

func TestServerInfoChecks(t *testing.T) {
	info := apron.ServerInfo{Auth: []string{"token"}, Signup: []string{"guest"}, Capabilities: []string{"history", "rooms"}}
	if !info.Has("history") || info.Has("edit") {
		t.Error("Has")
	}
	if !info.Offers("token") || !info.Offers("guest") || info.Offers("email") {
		t.Error("Offers")
	}
}

// The params a client sends encode as the protocol names them.
func TestClientParams(t *testing.T) {
	latest := apron.LogID(42)
	for _, c := range []struct {
		params any
		want   string
	}{
		{apron.RoomListParams{}, `{}`},
		{apron.RoomListParams{Filter: apron.RoomsJoined, Members: true, LatestLogID: apron.At(latest)}, `{"filter":"joined","members":true,"latest_log_id":"42"}`},
		{apron.RoomListParams{RoomID: "general", ParentRoomID: "p", UserID: "ada"}, `{"parent_room_id":"p","room_id":"general","user_id":"ada"}`},
		{apron.RoomLeaveParams{RoomID: "general"}, `{"room_id":"general"}`},
		{apron.RoomJoinParams{RoomID: "general", UserID: "bob"}, `{"room_id":"general","user_id":"bob"}`},
	} {
		got, err := apron.Marshal(c.params)
		if err != nil || string(got) != c.want {
			t.Errorf("%+v: %s, %v; want %s", c.params, got, err, c.want)
		}
	}
}

func TestMessagePredicates(t *testing.T) {
	m := apron.Message{MessageID: 10, LogID: 10, From: apron.User{UserID: "ada"},
		Body: apron.Body{Text: "hi @bo", Mentions: []string{"bo"}}, ReplyTo: apron.MessageRef{MessageID: 7}}
	if !m.IsNew() || !m.Mentions("bo") || m.Mentions("ada") || !m.RepliesTo(3, 7) || m.RepliesTo(3) {
		t.Errorf("a new message: IsNew %t, Mentions(bo) %t, Mentions(ada) %t, RepliesTo(3, 7) %t, RepliesTo(3) %t",
			m.IsNew(), m.Mentions("bo"), m.Mentions("ada"), m.RepliesTo(3, 7), m.RepliesTo(3))
	}
	edit := m
	edit.LogID, edit.PrevLogID = 12, 10
	deleted := apron.Message{MessageID: 10, LogID: 13, PrevLogID: 12, Deleted: true}
	for name, m := range map[string]apron.Message{"edit": edit, "deletion": deleted, "notice": apron.Notice("general", "hi")} {
		if m.IsNew() {
			t.Errorf("%s: IsNew", name)
		}
	}
	if (apron.Message{}).RepliesTo(0) {
		t.Error("a message that replies to nothing RepliesTo(0)")
	}
}
