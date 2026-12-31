//go:build slow

package federation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/store"
)

// Scale measurements of trusted federation: what catching up costs a
// mirror after an outage, and what it keeps for each message it copied
// (its store keys). Both servers run in this process, over loopback
// WebSockets, so times are of the whole system. They are slow, and build
// only with the slow tag (make test-slow):
//
//	go test -tags slow ./aprond/federation -run 'TestScale' -v

// TestScaleCatchUp has the owner post K messages, a tenth of them edited
// and a tenth reacted to, while the mirror is down, then measures the
// mirror's catch-up once it starts again, and counts its store's keys of
// the extension's by kind.
func TestScaleCatchUp(t *testing.T) {
	for _, k := range []int{300, 1200} {
		t.Run(fmt.Sprintf("K=%d", k), func(t *testing.T) {
			w := setUp(t, false)
			if err := w.b.Shutdown(testContext(t)); err != nil {
				t.Fatal(err)
			}
			var last string
			for i := range k {
				id, err := w.carol.Post(w.ownerRoom, fmt.Sprintf("carol %d", i))
				if err != nil {
					t.Fatal(err)
				}
				switch i % 10 {
				case 3:
					err = w.carol.Edit(w.ownerRoom, id, fmt.Sprintf("carol %d (edited)", i))
				case 7:
					err = w.carol.Call("reactions", map[string]any{"message_id": id, "emojis": []string{"👍"}}, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				last = id.String()
			}
			start := time.Now()
			b, _ := serve(t, addressB, w.storeB, addressA+"="+w.a.WebSocketURL())
			dave := b.Member("dave2", aprond.RoleAdmin)
			if err := dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Minute)
			for {
				msgs := messages(t, dave, w.mirrorRoom)
				if slices.ContainsFunc(msgs, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == last }) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the mirror did not catch up")
				}
				time.Sleep(50 * time.Millisecond)
			}
			elapsed := time.Since(start)
			t.Logf("catch-up of %d messages: %v, %.0f µs a message", k, elapsed, float64(elapsed.Microseconds())/float64(k))
			counts := make(map[string]int)
			_ = w.storeB.Load(context.Background(), func(e store.Entry) error {
				if e.Kind == "ext/"+Name {
					kind, _, _ := strings.Cut(e.ID, " ")
					counts[kind]++
				}
				return nil
			})
			kinds := make([]string, 0, len(counts))
			for kind := range counts {
				kinds = append(kinds, kind)
			}
			slices.Sort(kinds)
			for _, kind := range kinds {
				t.Logf("the mirror's store: %-10s %6d keys, %.2f a message", kind, counts[kind], float64(counts[kind])/float64(k))
			}
		})
	}
}
