package federation

import (
	"fmt"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
)

// The keys B keeps of each copy, and of a hidden one, go once B's history
// retention lets go of the copy; those of the copies it keeps stay, and
// an edit of a message whose copy went is copied anew.
func TestRetentionForgetsCopies(t *testing.T) {
	t.Parallel()
	w := setUpWith(t, false, func(config *aprond.Config) { config.HistoryRecords = 20 })
	m := w.mirror()
	kv := w.fb.host.Store()
	keysOf := func(id apron.LogID) []string {
		var found []string
		for _, k := range [][2]string{{"copy", m.copyKey(id)}, {"seen", m.seenKey(id)}, {"reactions", m.reactionsKey(id)}} {
			if ok, _ := kv.Get(k[1], new(any)); ok {
				found = append(found, k[0])
			}
		}
		return found
	}
	var ids []apron.LogID
	post := func(n int) {
		t.Helper()
		for range n {
			id, err := w.carol.Post(w.ownerRoom, fmt.Sprintf("m%d", len(ids)))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
	}
	react := func(i int) {
		t.Helper()
		if err := w.carol.Call("reactions", map[string]any{"message_id": ids[i], "emojis": []string{"👍"}}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "B applies the reactions", func() bool { return len(keysOf(ids[i])) == 3 })
	}
	post(2)
	react(0)
	// Dave hides the copy of m1.
	hidden := find(t, w.dave, w.mirrorRoom, withText("m1"))
	if err := w.dave.Delete(w.mirrorRoom, hidden.MessageID); err != nil {
		t.Fatal(err)
	}
	if !w.fb.hidden(hidden.MessageID) {
		t.Fatal("Dave's hide is not kept")
	}
	post(38)
	react(39)
	find(t, w.dave, w.mirrorRoom, withText("m39"))

	w.b.RetainHistory()
	w.b.Settle()
	for _, i := range []int{0, 1, 2} {
		if got := keysOf(ids[i]); len(got) != 0 {
			t.Errorf("m%d's keys after retention: %q", i, got)
		}
	}
	if w.fb.hidden(hidden.MessageID) {
		t.Error("the hide of a copy retention let go of is kept")
	}
	if got := keysOf(ids[39]); !slices.Equal(got, []string{"copy", "seen", "reactions"}) {
		t.Errorf("m39's keys after retention: %q", got)
	}
	if copies := len(kv.Keys(m.prefix(kindCopy))); copies > 20 {
		t.Errorf("%d copies' keys kept, past the 20 records B keeps", copies)
	}

	// Carol edits a message whose copy went: a new copy.
	if err := w.carol.Edit(w.ownerRoom, ids[2], "m2, edited"); err != nil {
		t.Fatal(err)
	}
	find(t, w.dave, w.mirrorRoom, withText("m2, edited"))
}
