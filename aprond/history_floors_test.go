package aprond

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// floorsWatcher is an extension that records the floors its OnHistory is
// called with, and calls hold, if set, in each call.
type floorsWatcher struct {
	mu    sync.Mutex
	calls []map[string]apron.LogID
	hold  func(call int) error
}

func (*floorsWatcher) Name() string { return "floors" }

func (f *floorsWatcher) Init(r *Registrar) error {
	r.OnHistory(func(_ context.Context, floors map[string]apron.LogID) error {
		f.mu.Lock()
		call := len(f.calls)
		f.mu.Unlock()
		if f.hold != nil {
			if err := f.hold(call); err != nil {
				f.mu.Lock()
				f.calls = append(f.calls, nil)
				f.mu.Unlock()
				return err
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, floors)
		f.mu.Unlock()
		return nil
	})
	return nil
}

func (f *floorsWatcher) called() []map[string]apron.LogID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]apron.LogID(nil), f.calls...)
}

func postN(t *testing.T, c *benchClient, n int) {
	t.Helper()
	for range n {
		c.call(t, "message", map[string]any{"body": map[string]any{"text": "x"}})
	}
}

// OnHistory is called first with every room that retention trimmed, then
// as passes trim more; a floor that moves twice while fn runs comes once
// more, at its latest; Settle waits for the calls due.
func TestOnHistory(t *testing.T) {
	st := store.NewMemory()
	trimmed := newBenchServer(t, Config{Store: st, HistoryRecords: 3})
	postN(t, trimmed.guest(), 10)
	retainNow(trimmed.s, time.Now())
	first := apron.LogID(historyLogID(t, trimmed.s, defaultRoomID))
	if err := trimmed.s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	gate := make(chan struct{})
	entered := make(chan int, 4)
	w := &floorsWatcher{hold: func(call int) error {
		entered <- call
		if call == 1 {
			<-gate
		}
		return nil
	}}
	bs := newBenchServer(t, Config{Store: st, HistoryRecords: 3, Extensions: defaults().Add(w)})
	if err := bs.s.settle(bs.ctx); err != nil {
		t.Fatal(err)
	}
	calls := w.called()
	if len(calls) != 1 || calls[0][defaultRoomID] < first {
		t.Fatalf("first calls %v, want general from %d", calls, first)
	}
	g := bs.guest()
	postN(t, g, 5)
	retainNow(bs.s, time.Now())
	for <-entered != 1 {
	}
	// fn is held in its second call: the floor moves twice meanwhile.
	for range 2 {
		postN(t, g, 5)
		retainNow(bs.s, time.Now())
	}
	latest := apron.LogID(historyLogID(t, bs.s, defaultRoomID))
	close(gate)
	if err := bs.s.settle(bs.ctx); err != nil {
		t.Fatal(err)
	}
	calls = w.called()
	if len(calls) != 3 || calls[2][defaultRoomID] != latest || calls[1][defaultRoomID] >= latest {
		t.Fatalf("calls %v, want three, the last at %d", calls, latest)
	}
}

// A call that fails is made again with its floors, merged with later
// ones, a second later.
func TestOnHistoryRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &floorsWatcher{hold: func(call int) error {
			if call == 0 {
				return errors.New("not now")
			}
			return nil
		}}
		bs := newBenchServer(t, Config{HistoryRecords: 3, Extensions: defaults().Add(w)})
		postN(t, bs.guest(), 10)
		retainNow(bs.s, time.Now())
		synctest.Wait()
		if calls := w.called(); len(calls) != 1 || calls[0] != nil {
			t.Fatalf("calls %v, want one failed", calls)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		calls := w.called()
		if len(calls) != 2 || calls[1][defaultRoomID] != apron.LogID(historyLogID(t, bs.s, defaultRoomID)) {
			t.Fatalf("calls %v, want the retry with general", calls)
		}
	})
}
