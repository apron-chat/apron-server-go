package apron_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

func TestHistoryNext(t *testing.T) {
	page := apron.HistoryResult{FirstLogID: 100, LastLogID: 200, More: true}
	for _, c := range []struct {
		name   string
		p      apron.HistoryParams
		r      apron.HistoryResult
		want   apron.HistoryParams
		wantOK bool
	}{
		{"forward", apron.HistoryParams{RoomID: "r", After: apron.At(1), Before: apron.At(500), Limit: 10}, page,
			apron.HistoryParams{RoomID: "r", After: apron.At(201), Before: apron.At(500), Limit: 10}, true},
		{"backward", apron.HistoryParams{RoomID: "r", Limit: 10}, page,
			apron.HistoryParams{RoomID: "r", Before: apron.At(99), Limit: 10}, true},
		{"backward to after", apron.HistoryParams{Before: apron.At(300)}, page,
			apron.HistoryParams{Before: apron.At(99)}, true},
		{"no more", apron.HistoryParams{After: apron.At(1)}, apron.HistoryResult{FirstLogID: 1, LastLogID: 2}, apron.HistoryParams{}, false},
		{"empty", apron.HistoryParams{After: apron.At(1)}, apron.HistoryResult{More: true}, apron.HistoryParams{}, false},
		{"forward past before", apron.HistoryParams{After: apron.At(1), Before: apron.At(200)}, page, apron.HistoryParams{}, false},
		{"back past the start", apron.HistoryParams{}, apron.HistoryResult{FirstLogID: 1, LastLogID: 5, More: true}, apron.HistoryParams{}, false},
	} {
		got, ok := c.p.Next(c.r)
		if ok != c.wantOK || ok && got != c.want {
			t.Errorf("%s: Next = %+v, %v; want %+v, %v", c.name, got, ok, c.want, c.wantOK)
		}
	}
}

func TestLowerBound(t *testing.T) {
	if got := (apron.HistoryResult{HistoryLogID: 5, LatestLogID: 9}).LowerBound(); got != 5 {
		t.Errorf("history_log_id: %v", got)
	}
	if got := (apron.HistoryResult{LatestLogID: 9}).LowerBound(); got != 10 {
		t.Errorf("null history_log_id: %v", got)
	}
	zero, five := apron.LogID(0), apron.LogID(5)
	for _, c := range []struct {
		view apron.RoomView
		want apron.LogID
		ok   bool
	}{
		{apron.RoomView{LatestLogID: 9, HistoryLogID: apron.At(five)}, 5, true},
		{apron.RoomView{LatestLogID: 9, HistoryLogID: apron.At(zero)}, 10, true},
		{apron.RoomView{LatestLogID: 9}, 0, false},
	} {
		if got, ok := c.view.LowerBound(); got != c.want || ok != c.ok {
			t.Errorf("%+v: LowerBound = %v, %v", c.view, got, ok)
		}
	}
}

// A bound of 0 is sent as "0", not null, which would leave it out.
func TestHistoryParamsJSON(t *testing.T) {
	zero, ten := apron.LogID(0), apron.LogID(10)
	for _, c := range []struct {
		p    apron.HistoryParams
		want string
	}{
		{apron.HistoryParams{}, `{}`},
		{apron.HistoryParams{RoomID: "r", After: apron.At(zero), Before: apron.At(ten), Limit: 5}, `{"room_id":"r","after":"0","before":"10","limit":5}`},
	} {
		got, err := apron.Marshal(c.p)
		if err != nil || string(got) != c.want {
			t.Errorf("%+v: %s, %v; want %s", c.p, got, err, c.want)
		}
		var back apron.HistoryParams
		if err := json.Unmarshal(got, &back); err != nil || back != c.p {
			t.Errorf("%s decodes as %+v, %v", got, back, err)
		}
	}
	negative := apron.LogID(-1)
	if _, err := apron.Marshal(apron.HistoryParams{After: apron.At(negative)}); err == nil {
		t.Error("a negative bound encoded")
	}
}

// A room whose history_log_id is null has history, none of it retrievable,
// and a decoded view says so; a bound of 0 is sent as "0", never null.
func TestBoundNullAndZero(t *testing.T) {
	var v apron.RoomView
	if err := json.Unmarshal([]byte(`{"room_id":"r","log_id":"5","latest_log_id":"7","history_log_id":null}`), &v); err != nil {
		t.Fatal(err)
	}
	if lower, ok := v.LowerBound(); !ok || lower != 8 || v.HistoryLogID != apron.At(0) {
		t.Errorf("null history_log_id: %v %v, %+v", lower, ok, v.HistoryLogID)
	}
	if again, _ := apron.Marshal(&v); !strings.Contains(string(again), `"history_log_id":null`) {
		t.Errorf("encoded again as %s", again)
	}
	for _, p := range []any{&apron.RoomListParams{LatestLogID: apron.At(0)}, &apron.HistoryParams{After: apron.At(0)}} {
		if raw, err := apron.Marshal(p); err != nil || !strings.Contains(string(raw), `":"0"`) {
			t.Errorf("%T with a bound of 0: %s, %v", p, raw, err)
		}
	}
}
