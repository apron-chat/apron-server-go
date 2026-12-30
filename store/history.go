package store

import (
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
)

// bounds are a query's inclusive log_id bounds, the whole log where it
// leaves one out.
func bounds(p HistoryParams) (lower, upper apron.LogID) {
	return max(p.After.Or(0), p.Floor), p.Before.Or(apron.LogID(1<<63 - 1))
}

// forward reports whether a query's slice starts at its oldest record and
// runs forward (§4.3.2).
func forward(p HistoryParams) bool { return p.After.Set }

// mergeIDs merges ascending lists of log_ids, each within a query's bounds,
// into the slice the query selects: from the oldest forward, or from the
// newest back, at most limit of them (none for 0 or less), those keep
// reports true for when keep is set, a log_id in two lists once. It returns
// the slice in ascending order, and whether more matched beyond it.
func mergeIDs(lists [][]apron.LogID, forward bool, limit int, keep func(apron.LogID) bool) ([]apron.LogID, bool) {
	var picked []apron.LogID
	if limit > 0 {
		picked = make([]apron.LogID, 0, min(limit+1, 1024))
	}
	for limit <= 0 || len(picked) <= limit {
		next, found := apron.LogID(0), false
		for _, list := range lists {
			if len(list) == 0 {
				continue
			}
			head := list[0]
			if !forward {
				head = list[len(list)-1]
			}
			if !found || forward && head < next || !forward && head > next {
				next, found = head, true
			}
		}
		if !found {
			break
		}
		for i, list := range lists {
			switch {
			case len(list) == 0:
			case forward && list[0] == next:
				lists[i] = list[1:]
			case !forward && list[len(list)-1] == next:
				lists[i] = list[:len(list)-1]
			}
		}
		if keep == nil || keep(next) {
			picked = append(picked, next)
		}
	}
	more := limit > 0 && len(picked) > limit
	if more {
		picked = picked[:limit]
	}
	if !forward {
		slices.Reverse(picked)
	}
	return picked, more
}

// trimBytes ends a slice of records, in ascending order, once their Raw
// reach maxBytes, from the end it starts at, keeping at least one, and
// reports whether it did.
func trimBytes(records []Record, forward bool, maxBytes int) ([]Record, bool) {
	if maxBytes <= 0 {
		return records, false
	}
	size := 0
	for i := range records {
		k := i
		if !forward {
			k = len(records) - 1 - i
		}
		if size += len(records[k].Raw); size > maxBytes && i > 0 {
			if forward {
				return records[:k], true
			}
			return records[k+1:], true
		}
	}
	return records, false
}

// result is the HistoryResult of a slice.
func result(records []Record, more bool) HistoryResult {
	r := HistoryResult{Records: records, More: more}
	if len(records) > 0 {
		r.FirstLogID, r.LastLogID = records[0].LogID, records[len(records)-1].LogID
	}
	return r
}
