package store_test

import (
	"context"
	"fmt"
	"log"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// Open names a backend as aprond's --store flag does. A store is given to the
// server as aprond.Config.Store, which closes it on Shutdown.
func ExampleOpen() {
	s, err := store.Open("memory")
	if err != nil {
		log.Fatal(err)
	}
	defer s.Close()
	if err := s.Apply(context.Background(), store.Batch{
		Entries: []store.Entry{{Kind: "note", ID: "1", Value: []byte(`"hello"`)}},
		Records: []store.Record{{LogID: 7, Kind: store.KindMessage, RoomIDs: []string{"general"}, MessageID: "7", Raw: []byte(`{"log_id":"7"}`)}},
	}); err != nil {
		log.Fatal(err)
	}
	s.Load(context.Background(), func(e store.Entry) error {
		fmt.Printf("%s/%s = %s\n", e.Kind, e.ID, e.Value)
		return nil
	})
	page, err := s.History(context.Background(), store.HistoryParams{RoomIDs: []string{"general"}, After: apron.At(0), Limit: 100})
	if err != nil {
		log.Fatal(err)
	}
	for _, r := range page.Records {
		fmt.Printf("record %d = %s\n", r.LogID, r.Raw)
	}
	// Output:
	// note/1 = "hello"
	// record 7 = {"log_id":"7"}
}
