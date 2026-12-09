package apron

import (
	"encoding/json/v2"
	"testing"
)

func TestParamsEncode(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{
		{&ReactionsParams{MessageID: 7}, `{"message_id":"7","emojis":[]}`},
		{&ReactionsParams{MessageID: 7, Emojis: []string{"👍"}}, `{"message_id":"7","emojis":["👍"]}`},
		{&ActivityParams{}, `{}`},
		{&ActivityParams{RoomID: "r", Typing: TypingFor(0), ReadMessageID: 3}, `{"room_id":"r","typing":0,"read_message_id":"3"}`},
		{&ActivityParams{Typing: TypingFor(1500e6)}, `{"typing":2}`},
	} {
		b, err := json.Marshal(c.v)
		if err != nil || string(b) != c.want {
			t.Errorf("Marshal(%+v) = %s, %v; want %s", c.v, b, err, c.want)
		}
	}
}
