package apron_test

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/allocs"
)

// A typed history page encodes without an allocation for each record: the
// IsZero methods encoding/json/v2 calls for each field have pointer
// receivers, which it calls without boxing the field (package doc). One
// with a value receiver costs each record of the page allocations of its
// own, which this budget catches.
func TestBudgetTypedHistoryPage(t *testing.T) {
	allocs.Skip(t)
	page := apron.HistoryResult{FirstLogID: 1_700_000_000_000, LastLogID: 1_700_000_000_099, More: true, LatestLogID: 1_700_000_001_000, HistoryLogID: 1_700_000_000_000}
	for i := range 100 {
		id := apron.LogID(1_700_000_000_000 + i)
		page.Messages = append(page.Messages, apron.Message{
			MessageID: id, LogID: id, RoomID: "general", From: apron.User{UserID: "guest_1", Name: "Ada"},
			Body: apron.Body{Text: "Hello, everyone"}, ReplyTo: apron.MessageRef{MessageID: id - 1},
		})
	}
	n := allocs.Of(func() {
		if _, err := apron.Marshal(&page); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("a typed page of 100 messages encodes with %v allocations", n)
	const budget = 1
	if n > budget {
		t.Errorf("a typed page of 100 messages encodes with %v allocations; budget: %d", n, budget)
	}
}
