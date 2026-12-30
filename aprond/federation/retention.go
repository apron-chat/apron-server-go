package federation

import (
	"context"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// History retention here. The mirror keeps, for each copy it made, the
// owner's room it was copied in (copyKey), the latest snapshot and the
// latest reactions record it applied (seenKey, reactionsKey), and, for a
// copy an admin or a moderator hid, the hide (hideKey). Once this
// server's history retention lets go of a copy (Config.HistoryRecords,
// HistoryMaxAge), which the link's index then forgets (Link.Find), these
// go too, so that what the mirror keeps is bounded as the history is. A
// later snapshot of the owner's message, such as an edit of an old one,
// finds no copy, and is copied anew, as a message the mirror never had
// is.

// retained is the mirror's OnHistory function: it forgets the keys of the
// copies in the rooms whose history moved, floors, that retention let go
// of.
func (f *Federation) retained(_ context.Context, floors map[string]apron.LogID) error {
	f.mu.Lock()
	var mirrors []*mirror
	for room := range floors {
		if s, ok := f.rooms[room]; ok && s.m != nil && !slices.Contains(mirrors, s.m) {
			mirrors = append(mirrors, s.m)
		}
	}
	f.mu.Unlock()
	for _, m := range mirrors {
		if err := m.forgetDiscarded(); err != nil {
			return err
		}
	}
	return nil
}

// forgetDiscarded deletes the keys of each copy of the mirror's that the
// link's index no longer finds: one history retention let go of.
func (m *mirror) forgetDiscarded() error {
	kv := m.f.host.Store()
	prefix := m.prefix(kindCopy)
	for _, key := range kv.Keys(prefix) {
		id, err := apron.ParseLogID(strings.TrimPrefix(key, prefix))
		if err != nil {
			continue
		}
		var c copied
		if found, err := kv.Get(key, &c); err != nil || !found {
			continue
		}
		if _, ok := m.p.link.Find(c.Room, id.String()); ok {
			continue
		}
		for _, k := range []string{key, m.seenKey(id), m.reactionsKey(id), hideKey(c.Copy)} {
			if err := kv.Delete(k); err != nil {
				return err
			}
		}
	}
	return nil
}
