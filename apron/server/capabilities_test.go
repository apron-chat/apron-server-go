package server

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

func req(params string) *Request {
	r, err := detachedRequest("", jsontext.Value(params), nil)
	if err != nil {
		panic(err)
	}
	return r
}

func logOf(ids ...apron.LogID) []apron.Record {
	var log []apron.Record
	for _, id := range ids {
		log = append(log, apron.Record{LogID: id, Message: &apron.Message{MessageID: id, LogID: id}})
	}
	return log
}

func TestPage(t *testing.T) {
	records := logOf(10, 20, 30, 40, 50)
	cases := []struct {
		name        string
		p           apron.HistoryParams
		limit       int
		lower       apron.LogID
		first, last apron.LogID
		more        bool
		count       int
	}{
		{"newest without after", apron.HistoryParams{}, 2, 10, 40, 50, true, 2},
		{"oldest with after", apron.HistoryParams{After: apron.At(15)}, 2, 10, 20, 30, true, 2},
		{"inclusive bounds", apron.HistoryParams{After: apron.At(20), Before: apron.At(40)}, 10, 10, 20, 40, false, 3},
		{"one record", apron.HistoryParams{After: apron.At(30), Before: apron.At(30)}, 10, 10, 30, 30, false, 1},
		{"client limit under the server's", apron.HistoryParams{Limit: 1}, 10, 10, 50, 50, true, 1},
		{"below the lower bound", apron.HistoryParams{Before: apron.At(25)}, 10, 30, 0, 0, false, 0},
		{"empty", apron.HistoryParams{After: apron.At(60)}, 10, 10, 0, 0, false, 0},
		{"a limit of 0 is 1", apron.HistoryParams{}, 0, 10, 50, 50, true, 1},
		{"a negative limit is 1", apron.HistoryParams{After: apron.At(10)}, -5, 10, 10, 10, true, 1},
	}
	for _, c := range cases {
		r := Page(Log{Records: records, Lower: c.lower, Latest: 50}, c.p, c.limit)
		if r.FirstLogID != c.first || r.LastLogID != c.last || r.More != c.more || len(r.Messages) != c.count {
			t.Errorf("%s: got first %v last %v more %v count %d", c.name, r.FirstLogID, r.LastLogID, r.More, len(r.Messages))
		}
		if r.LatestLogID != 50 || r.HistoryLogID != c.lower {
			t.Errorf("%s: bounds %v %v", c.name, r.LatestLogID, r.HistoryLogID)
		}
	}
	if r := Page(Log{}, apron.HistoryParams{}, 10); r.HistoryLogID != 0 || r.LatestLogID != 0 || r.More {
		t.Errorf("empty log: %+v", r)
	}
}

func TestIDs(t *testing.T) {
	clock := &Clock{}
	ids := &MessageIDs[string]{Clock: clock, Size: 2}
	past := time.UnixMilli(1000)
	a := ids.ID("a", past)
	if a != 1000 {
		t.Fatalf("an ID is derived from its time: %s", a)
	}
	// The same time again: unique, and still increasing.
	if b := ids.ID("b", past); b != 1001 {
		t.Fatalf("b: %s", b)
	}
	if again := ids.ID("a", time.Now()); again != a {
		t.Fatalf("the same key keeps its ID: %s", again)
	}
	if key, ok := ids.Key(a); !ok || key != "a" {
		t.Fatalf("Key: %q %v", key, ok)
	}
	// Past Size, the oldest is forgotten.
	ids.ID("c", past)
	if _, ok := ids.Lookup("a"); ok {
		t.Fatal("a was kept past Size")
	}
	if _, ok := ids.Key(a); ok {
		t.Fatal("a's ID was kept past Size")
	}
	if clock.Last() != 1002 {
		t.Fatalf("Last: %s", clock.Last())
	}
}

func TestIDsZero(t *testing.T) {
	var ids MessageIDs[string]
	if a, b := ids.ID("a", time.UnixMilli(1000)), ids.ID("b", time.UnixMilli(1000)); a != 1000 || b != 1001 {
		t.Fatalf("the zero MessageIDs: %s %s", a, b)
	}
}

func TestParseStatus(t *testing.T) {
	p, err := parseStatus(req(`{"idle": false, "mute": 3600, "room_id": "general"}`))
	if err != nil || p.Idle.Attention != apron.Attended || p.Mute != apron.MuteFor(time.Hour) || p.RoomID != "general" {
		t.Fatalf("got %+v %v", p, err)
	}
	p, err = parseStatus(req(`{"idle": 300}`))
	if err != nil || p.Idle != (apron.IdleReport{Attention: apron.Unattended, Seconds: 300}) || p.Idle.Duration() != 5*time.Minute || p.Mute.State != apron.MuteUnchanged {
		t.Fatalf("got %+v %v", p, err)
	}
	for _, bad := range []string{`{"room_id": "general", "idle": 5}`, `{"idle": true}`, `{"idle": -1}`, `{"mute": 0}`, `{"mute": "x"}`} {
		if _, err := parseStatus(req(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	for m, want := range map[apron.Mute]string{{State: apron.Unmuted}: "false", apron.MuteFor(0): "true", apron.MuteFor(59500 * time.Millisecond): "60"} {
		if got, err := apron.Marshal(&m); err != nil || string(got) != want {
			t.Errorf("%+v encodes as %s, %v", m, got, err)
		}
	}
	if _, err := apron.Marshal(&apron.Mute{}); err == nil {
		t.Error("a mute that changes nothing was encoded")
	}
}

func TestParseHistory(t *testing.T) {
	p, err := parseHistory(req(`{"room_id": "general", "after": "10", "before": "20", "limit": 5}`))
	if err != nil || p.After != apron.At(10) || p.Before != apron.At(20) || p.Limit != 5 {
		t.Fatalf("got %+v %v", p, err)
	}
	for _, bad := range []string{`{"after": "x"}`, `{"after": 10}`, `{"after": null}`, `{"before": "-1"}`, `{"before": "+1"}`, `{"after": "010"}`, `{"limit": 0}`, `{"room_id": "a b"}`} {
		if _, err := parseHistory(req(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// A room list that applied latest_log_id has left, empty too, and one
// that did not has none; with members, every room has them, empty too.
func TestNormalizeRoomListSinceAndMembers(t *testing.T) {
	p := apron.RoomListParams{Filter: apron.RoomsAll, Members: true}
	backend := []apron.RoomView{{Room: apron.Room{RoomID: "a"}}}
	r, _ := normalizeRoomList(p, apron.RoomListResult{Joined: backend, Since: true}, RoomListMembers{})
	if r.Left == nil || len(r.Joined) != 1 || r.Joined[0].Members == nil || backend[0].Members != nil {
		t.Errorf("since, with members: %+v", r)
	}
	if r, _ := normalizeRoomList(p, apron.RoomListResult{Left: []apron.RoomRef{{RoomID: "b"}}}, RoomListMembers{}); r.Left != nil {
		t.Errorf("left without since: %+v", r.Left)
	}
}

// reactions, room_join, and room_leave read ext (§4.13), which an
// extension such as ext:remote uses to tell whom a request acts as.
func TestParseExtOfReactionsAndMemberships(t *testing.T) {
	const ext = `"ext":{"remote":{"user_id":"bob"}}`
	react, err := parseReact(req(`{"message_id":"1700000000000","emojis":["+1"],` + ext + `}`))
	if err != nil || string(react.Ext["remote"]) != `{"user_id":"bob"}` {
		t.Errorf("reactions: %+v, %v", react, err)
	}
	join, err := parseRoomJoin(req(`{"room_id":"r",` + ext + `}`))
	if err != nil || string(join.Ext["remote"]) != `{"user_id":"bob"}` {
		t.Errorf("room_join: %+v, %v", join, err)
	}
	leave, err := parseRoomLeave(req(`{"room_id":"r",` + ext + `}`))
	if err != nil || string(leave.Ext["remote"]) != `{"user_id":"bob"}` {
		t.Errorf("room_leave: %+v, %v", leave, err)
	}
	if join, err := parseRoomJoin(req(`{"room_id":"r","ext":1}`)); err == nil {
		t.Errorf("an ext that is no object: %+v", join)
	}
}

// An encoded user's user_id reads as it was, escaped or not.
func TestEncodedUserID(t *testing.T) {
	for _, id := range []string{"ada", `a"b`, `a\b`, "é"} {
		u, err := EncodeUser(apron.CurrentUser{User: apron.User{UserID: id, Name: "N"}})
		if err != nil || u.userID() != id {
			t.Errorf("%q: %q, %v", id, u.userID(), err)
		}
	}
}
