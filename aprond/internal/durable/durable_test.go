package durable

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/store"
)

// failing is a store whose Apply fails from the failAt-th batch on.
// history is the part of a store the writer does not read.
type history = store.History

type failing struct {
	history
	mu      sync.Mutex
	applied [][]store.Entry
	failAt  int
}

func (f *failing) Load(context.Context, func(store.Entry) error) error { return nil }
func (f *failing) Close() error                                        { return nil }
func (f *failing) Apply(ctx context.Context, batch store.Batch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAt > 0 && len(f.applied)+1 >= f.failAt {
		return errors.New("disk full")
	}
	f.applied = append(f.applied, batch.Entries)
	return nil
}

var (
	errClosed = errors.New("closed")
	errFailed = errors.New("failed")
)

func entry(id string) store.Batch {
	return store.Batch{Entries: []store.Entry{{Kind: "k", ID: id, Value: []byte(`true`)}}}
}

func TestFencesWaitForEarlierBatches(t *testing.T) {
	st := store.NewMemory()
	w := Start(st, slog.Default(), nil, errFailed, errClosed)
	w.Queue(entry("a"))
	f := w.Fence()
	w.Queue(entry("b"))
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	_ = st.Load(context.Background(), func(e store.Entry) error { ids = append(ids, e.ID); return nil })
	if len(ids) != 2 {
		t.Fatalf("stored %v, want a and b", ids)
	}
	// A fence with nothing to write still waits for what came before.
	f = w.Fence()
	w.Queue(store.Batch{})
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.Stop()
	f = w.Fence()
	w.Queue(entry("c"))
	if err := f.Wait(context.Background()); !errors.Is(err, errClosed) {
		t.Fatalf("a fence after Stop: %v", err)
	}
}

// A batch fence waits as a fence does, but only a fence for every change
// makes Fenced report it, until the next Queue.
func TestBatchFenceIsNotFenced(t *testing.T) {
	st := store.NewMemory()
	w := Start(st, slog.Default(), nil, errFailed, errClosed)
	defer w.Stop()
	f := w.BatchFence()
	if w.Fenced() {
		t.Fatal("Fenced with only a batch fence")
	}
	w.Queue(entry("a"))
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.BatchFence()
	f = w.Fence()
	if !w.Fenced() {
		t.Fatal("not Fenced with a fence")
	}
	w.Queue(entry("b"))
	if w.Fenced() {
		t.Fatal("Fenced after the Queue")
	}
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFailureIsFinal(t *testing.T) {
	st := &failing{failAt: 2}
	reported := make(chan error, 1)
	w := Start(st, slog.Default(), func(err error) { reported <- err }, errFailed, errClosed)
	f := w.Fence()
	w.Queue(entry("a"))
	if err := f.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.Queue(entry("b"))
	f = w.Fence()
	w.Queue(entry("c"))
	if err := f.Wait(context.Background()); !errors.Is(err, errFailed) {
		t.Fatalf("fence after the failure: %v", err)
	}
	if err := <-reported; !errors.Is(err, errFailed) || !errors.Is(w.Err(), errFailed) {
		t.Fatalf("reported %v, Err %v", err, w.Err())
	}
	w.Stop()
	if len(st.applied) != 1 {
		t.Fatalf("applied %d batches, want only the one before the failure", len(st.applied))
	}
}

// blocking is a store whose first Apply waits until release is closed.
type blocking struct {
	failing
	started, release chan struct{}
	once             sync.Once
}

func (b *blocking) Apply(ctx context.Context, batch store.Batch) error {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return b.failing.Apply(ctx, batch)
}

// The batches that wait while the store applies one are applied as one
// next, in order, keeping the last of the entries with one kind and ID, and
// their fences are released after it.
func TestWaitingBatchesMerge(t *testing.T) {
	st := &blocking{started: make(chan struct{}), release: make(chan struct{})}
	w := Start(st, slog.Default(), nil, errFailed, errClosed)
	defer w.Stop()
	w.Queue(entry("a"))
	<-st.started
	var fences []*Fence
	for _, id := range []string{"b", "c", "b", "d"} {
		fences = append(fences, w.Fence())
		w.Queue(entry(id))
	}
	close(st.release)
	for _, f := range fences {
		if err := f.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var got [][]string
	for _, batch := range st.applied {
		var ids []string
		for _, e := range batch {
			ids = append(ids, e.ID)
		}
		got = append(got, ids)
	}
	// The second b replaces the first.
	if want := [][]string{{"a"}, {"c", "b", "d"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("applied %v, want %v", got, want)
	}
}
