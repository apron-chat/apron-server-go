package server_test

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// A history result sent raw is the result with its records decoded, as a
// client gets it, and as a handler's test reads it.
func TestSendRawHistory(t *testing.T) {
	typed := apron.HistoryResult{
		Rooms:      []apron.Room{{RoomID: "general", LogID: 5}},
		Messages:   []apron.Message{{MessageID: 6, LogID: 7, RoomID: "general", From: apron.User{UserID: "a", Name: "é"}, Body: apron.Body{Text: "hi"}}},
		FirstLogID: 5, LastLogID: 7, More: true, LatestLogID: 9, HistoryLogID: 1,
	}
	raw := server.RawHistory{FirstLogID: 5, LastLogID: 7, More: true, LatestLogID: 9, HistoryLogID: 1}
	for _, r := range typed.Rooms {
		encoded, _ := apron.Marshal(r)
		raw.Rooms = append(raw.Rooms, encoded)
	}
	for _, m := range typed.Messages {
		encoded, _ := apron.Marshal(m)
		raw.Messages = append(raw.Messages, encoded)
	}
	reply, rec := aprontest.NewReply[apron.HistoryResult](aprontest.NewRequest("history", apron.HistoryParams{}))
	if err := server.SendRawHistory(reply, raw); err != nil {
		t.Fatal(err)
	}
	want, _ := apron.Marshal(typed)
	if got := rec.Raw(); !jsonEqual(got, want) {
		t.Errorf("sent %s, want %s", got, want)
	}
	if got, _ := apron.Marshal(rec.Result()); !jsonEqual(got, want) {
		t.Errorf("Result %s, want %s", got, want)
	}

	reply, rec = aprontest.NewReply[apron.HistoryResult](aprontest.NewRequest("history", apron.HistoryParams{}))
	if err := server.SendRawHistory(reply, server.RawHistory{Messages: []jsontext.Value{}}); err != nil {
		t.Fatal(err)
	}
	if got := string(rec.Raw()); got != `{"more":false,"history_log_id":null}` {
		t.Errorf("empty: %s", got)
	}
}

// jsonEqual reports whether a and b are the same JSON, in canonical form.
func jsonEqual(a, b jsontext.Value) bool {
	a, b = a.Clone(), b.Clone()
	return a.Canonicalize() == nil && b.Canonicalize() == nil && string(a) == string(b)
}
