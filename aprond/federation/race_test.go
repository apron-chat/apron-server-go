package federation

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// Races between what one mirror has under way at once: /remote's
// commands, on their connections' goroutines, the mirror's goroutine,
// which applies the owner's records, and its users' writes.

// boundRooms are the rooms here that the mirror's link is bound with, and
// those of its shares that mirror now, both sorted.
func (w *world) boundRooms() (bound, mirrored []string) {
	m := w.mirror()
	for _, room := range m.p.link.Options().Rooms {
		bound = append(bound, room.Room)
	}
	for _, s := range m.sharesList() {
		if !s.Stopped {
			mirrored = append(mirrored, s.MirrorRoom)
		}
	}
	slices.Sort(bound)
	slices.Sort(mirrored)
	return bound, mirrored
}

// The link is bound with every room that mirrors, whoever binds it at
// once: a bind that listed the rooms before a thread was mirrored does
// not land after the thread's, and take it from the link.
func TestBindAtOnce(t *testing.T) {
	w := setUp(t, false)
	m := w.mirror()
	parent, _ := m.share(w.ownerRoom)
	for i := range 100 {
		made := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for {
					if err := w.fb.bind(m.p); err != nil {
						t.Error(err)
					}
					select {
					case <-made:
						return
					default:
					}
				}
			})
		}
		record := apron.Room{RoomID: fmt.Sprintf("owner-thread-%d", i), ParentRoomID: w.ownerRoom, Title: "At once"}
		_, err := m.makeThread(testContext(t), record, &parent, 0, nil, nil)
		close(made)
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if bound, mirrored := w.boundRooms(); !slices.Equal(bound, mirrored) {
			t.Fatalf("round %d: the link is bound with %v, and %v mirror", i, bound, mirrored)
		}
	}
}
