package client

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/allocs"
)

// The client hands a notification it receives to OnFrame without decoding
// or copying it: receiving one allocates nothing (package
// internal/allocs; BenchmarkClientReceive measures it too).
func TestBudgetReceive(t *testing.T) {
	allocs.Skip(t)
	frame, err := apron.Encode(apron.Message{
		MessageID: 1_700_000_000_000, LogID: 1_700_000_000_000, RoomID: "general",
		From: apron.User{UserID: "guest_1", Name: "Ada"}, Body: apron.Body{Text: "Hello, everyone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &Conn{frames: make(chan apron.Frame, 1), calls: map[string]*pending{}, done: make(chan struct{})}
	receive := func() {
		c.receive(frame)
		<-c.frames
	}
	if n := allocs.Of(receive); n != 0 {
		t.Errorf("receiving a notification allocates %v times; budget: 0", n)
	}
}
