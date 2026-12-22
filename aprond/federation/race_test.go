package federation

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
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

// inviteTo has Carol invite B to A's room, and returns the invite.
func (w *world) inviteTo(ownerRoom string) string {
	w.t.Helper()
	notices, err := w.carol.Command(ownerRoom, "/remote invite "+addressB)
	if err != nil {
		w.t.Fatal(err)
	}
	return regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
}

// Two admins who connect one room at once make one mirror room of it: the
// other is told so.
func TestConnectAtOnce(t *testing.T) {
	w := setUp(t, false)
	room, err := w.carol.CreateRoom("Second", false)
	if err != nil {
		t.Fatal(err)
	}
	invite := w.inviteTo(room)
	admins := []*aprondtest.Client{w.dave, w.b.Member("erin", aprond.RoleAdmin)}
	errs := make([]error, len(admins))
	var wg sync.WaitGroup
	for i, admin := range admins {
		wg.Go(func() { _, errs[i] = admin.Command("general", "/remote connect "+invite) })
	}
	wg.Wait()
	refused := 0
	for _, err := range errs {
		if err != nil {
			refused++
			if !strings.Contains(err.Error(), "already") {
				t.Fatal(err)
			}
		}
	}
	made := 0
	w.fb.mu.Lock()
	for _, s := range w.fb.rooms {
		if s.OwnerRoom == room {
			made++
		}
	}
	w.fb.mu.Unlock()
	if made != 1 || refused != 1 {
		t.Fatalf("%d mirror rooms of one room, and %d of %d refused", made, refused, len(admins))
	}
}
