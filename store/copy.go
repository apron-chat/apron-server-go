package store

import (
	"context"

	"github.com/apron-chat/apron-server-go/apron"
)

// copyPage is how many records, or messages, Copy reads and writes at a
// time.
const copyPage = 5000

// Copy writes everything src holds into dst: its entries, records, and
// messages, as batches of at most copyPage records or messages each, the
// entries with the first. dst may hold some of it already, which Copy
// replaces; it leaves what dst holds beside it as it is. It reads a
// snapshot of src when src is a Snapshotter, so src may be written
// meanwhile, and takes dst's lock when dst is a Locker.
func Copy(ctx context.Context, dst Store, src Reader) error {
	if locker, ok := dst.(Locker); ok {
		if err := locker.Lock(ctx); err != nil {
			return err
		}
	}
	if snapshotter, ok := src.(Snapshotter); ok {
		snapshot, err := snapshotter.Snapshot(ctx)
		if err != nil {
			return err
		}
		defer snapshot.Close()
		src = snapshot
	}
	var first Batch
	if err := src.Load(ctx, func(e Entry) error {
		first.Entries = append(first.Entries, e)
		return nil
	}); err != nil {
		return err
	}
	pending := first
	flush := func() error {
		if pending.Empty() {
			return nil
		}
		err := dst.Apply(ctx, pending)
		pending = Batch{}
		return err
	}
	after := apron.At(0)
	for {
		page, err := src.History(ctx, HistoryParams{AllRooms: true, After: after, Limit: copyPage})
		if err != nil {
			return err
		}
		pending.Records = page.Records
		if err := flush(); err != nil {
			return err
		}
		if !page.More || len(page.Records) == 0 {
			break
		}
		after = apron.At(page.LastLogID + 1)
	}
	for last := ""; ; {
		messages, err := src.ScanMessages(ctx, last, copyPage)
		if err != nil {
			return err
		}
		if len(messages) == 0 {
			break
		}
		pending.Messages = messages
		if err := flush(); err != nil {
			return err
		}
		last = messages[len(messages)-1].MessageID
	}
	return flush()
}
