package roomlog

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/apron-chat/apron-server-go/store"
)

// pausedStore is a store whose History, once paused, waits to be let go,
// before it reads the store, or after, before it answers.
type pausedStore struct {
	*store.Memory
	pause, after bool
	waiting      chan struct{}
	release      chan struct{}
}

func (s *pausedStore) History(ctx context.Context, p store.HistoryParams) (store.HistoryResult, error) {
	wait := func() {
		if s.pause {
			s.waiting <- struct{}{}
			<-s.release
		}
	}
	if !s.after {
		wait()
	}
	res, err := s.Memory.History(ctx, p)
	if s.after {
		wait()
	}
	return res, err
}

// A read answers with every record written before it started, once, as
// last written, wherever the writer is between taking it from the overlay
// and the store applying it: the writer's steps run while the read waits
// before it reads the store, or after, before the store answers.
func TestReadWhileApplying(t *testing.T) {
	type writer struct {
		name string
		// before is what the log holds before the read; then the change
		// the read must see.
		before, change func(l *Log, st *store.Memory)
		want           []int64
		deleted        int64 // a record that must read as deleted
	}
	appendAt := func(l *Log, id int64) *Record {
		r := New(id, KindMessage, map[string]any{"log_id": FormatID(id), "message_id": FormatID(id), "body": map[string]any{"text": "hi"}})
		r.Message = FormatID(id)
		l.Append(r, NewTimeline("a", 1, 0))
		return r
	}
	applied := func(l *Log, st *store.Memory) {
		appendAt(l, 1)
		appendAt(l, 2)
		_ = st.Apply(context.Background(), store.Batch{Records: l.Entries(1)})
		l.Applied(1)
	}
	writers := []writer{
		{"append", applied, func(l *Log, _ *store.Memory) { appendAt(l, 3) }, []int64{1, 2, 3}, 0},
		{"redact", applied, func(l *Log, _ *store.Memory) { l.Redact(l.Records(2)[0], false) }, []int64{1, 2}, 2},
		{"forget", applied, func(l *Log, _ *store.Memory) { l.Forget(map[int64]bool{1: true}) }, []int64{2}, 0},
		{"redact unapplied", func(l *Log, _ *store.Memory) { appendAt(l, 1); appendAt(l, 2) }, func(l *Log, _ *store.Memory) { l.Redact(l.Records(2)[0], false) }, []int64{1, 2}, 2},
	}
	// The writer's steps once the change is made: it takes the change from
	// the overlay, the store applies it, and the overlay lets go of it.
	const batch = 2
	steps := []func(l *Log, st *store.Memory, taken *[]store.Record){
		func(l *Log, _ *store.Memory, taken *[]store.Record) { *taken = l.Entries(batch) },
		func(_ *Log, st *store.Memory, taken *[]store.Record) {
			_ = st.Apply(context.Background(), store.Batch{Records: *taken})
		},
		func(l *Log, _ *store.Memory, _ *[]store.Record) { l.Applied(batch) },
	}
	for _, w := range writers {
		for done := range len(steps) + 1 {
			for _, after := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %d steps, after %v", w.name, done, after), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						mem := store.NewMemory()
						st := &pausedStore{Memory: mem, after: after, waiting: make(chan struct{}), release: make(chan struct{})}
						l := NewLog(st)
						w.before(l, mem)
						w.change(l, mem)
						st.pause = true
						type answer struct {
							records []*Record
							err     error
						}
						answered := make(chan answer, 1)
						go func() {
							records, _, err := l.Read(context.Background(), store.HistoryParams{RoomIDs: []string{"a"}, Limit: 10})
							answered <- answer{records, err}
						}()
						<-st.waiting
						var taken []store.Record
						for _, step := range steps[:done] {
							step(l, mem, &taken)
						}
						st.release <- struct{}{}
						got := <-answered
						if got.err != nil {
							t.Fatal(got.err)
						}
						if g := ids(got.records); !slices.Equal(g, w.want) {
							t.Fatalf("read %v, want %v", g, w.want)
						}
						for _, r := range got.records {
							if deleted := bytes.Contains(r.Raw, []byte(`"deleted":true`)); deleted != (r.ID == w.deleted) {
								t.Errorf("record %d reads as %s", r.ID, r.Raw)
							}
						}
					})
				})
			}
		}
	}
}

// Reads beside a writer that appends, deletes, and flushes to SQLite, in
// batches the store applies while the writer goes on, answer with every
// record written before they started, in order, once, deleted once
// deleted: run with -race.
func TestReadStress(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "stress.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	l := NewLog(st)
	rooms := []*Timeline{NewTimeline("a", 1, 0), NewTimeline("b", 1, 0), NewTimeline("c", 1, 0)}
	n := int64(1500)
	if testing.Short() {
		n = 300
	}
	var (
		mu       sync.Mutex // the server's lock
		records  []*Record
		redacted = map[int64]bool{}
		done     = make(chan struct{})
		flushes  = make(chan int64, 4)
		failures = make(chan error, 16)
	)
	// The store writer applies batches off the lock, as persist does.
	var flushed sync.WaitGroup
	flushed.Go(func() {
		pending := map[int64][]store.Record{}
		for batch := range flushes {
			mu.Lock()
			pending[batch] = l.Entries(batch)
			mu.Unlock()
			if err := st.Apply(context.Background(), store.Batch{Records: pending[batch]}); err != nil {
				failures <- err
				return
			}
			mu.Lock()
			l.Applied(batch)
			mu.Unlock()
		}
	})
	var writes sync.WaitGroup
	writes.Go(func() {
		defer close(done)
		rng := rand.New(rand.NewPCG(1, 2))
		batch := int64(0)
		for id := int64(1); id <= n; id++ {
			mu.Lock()
			r := New(id, KindMessage, map[string]any{"log_id": FormatID(id), "message_id": FormatID(id), "body": map[string]any{"text": "hi"}})
			r.Message = FormatID(id)
			l.Append(r, rooms[rng.IntN(len(rooms))])
			records = append(records, r)
			if rng.IntN(8) == 0 {
				victim := records[rng.IntN(len(records))]
				if !redacted[victim.ID] {
					l.Redact(victim, false)
					redacted[victim.ID] = true
				}
			}
			mu.Unlock()
			if id%25 == 0 {
				batch++
				flushes <- batch
			}
		}
		batch++
		flushes <- batch
		close(flushes)
	})
	var reads sync.WaitGroup
	for range 4 {
		reads.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				mu.Lock()
				last := l.Last()
				deleted := make(map[int64]bool, len(redacted))
				for id := range redacted {
					deleted[id] = true
				}
				mu.Unlock()
				got, _, err := l.Read(context.Background(), store.HistoryParams{AllRooms: true, Limit: int(n) + 1})
				if err != nil {
					failures <- err
					return
				}
				for i := range last {
					if int64(i) >= int64(len(got)) || got[i].ID != i+1 {
						failures <- fmt.Errorf("a read after %d has %v at %d", last, ids(got[:min(len(got), int(last))]), i)
						return
					}
					if deleted[got[i].ID] && !bytes.Contains(got[i].Raw, []byte(`"deleted":true`)) {
						failures <- fmt.Errorf("record %d reads as %s after its deletion", got[i].ID, got[i].Raw)
						return
					}
				}
			}
		})
	}
	writes.Wait()
	reads.Wait()
	flushed.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if l.Overlaid() != 0 {
		t.Errorf("the overlay holds %d records the store applied", l.Overlaid())
	}
}
