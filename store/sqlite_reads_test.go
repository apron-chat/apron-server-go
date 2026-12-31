package store_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// More reads of rooms' history at once than the read pool has
// connections, each in a transaction of its own, all answer.
func TestSQLiteConcurrentHistory(t *testing.T) {
	s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var b store.Batch
	for i := 1; i <= 2000; i++ {
		b.Records = append(b.Records, store.Record{LogID: apron.LogID(i), Kind: store.KindMessage, RoomIDs: []string{"general", "other"}, Raw: []byte(`{}`)})
	}
	if err := s.Apply(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				if _, err := s.History(context.Background(), store.HistoryParams{RoomIDs: []string{"general", "other"}, Limit: 1000}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}
