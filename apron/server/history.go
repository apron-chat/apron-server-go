package server

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"sort"

	"github.com/apron-chat/apron-server-go/apron"
)

// HistoryHandler handles history, and adds capability history (§4.3). A
// backend whose log is a slice of records answers with Page.
type HistoryHandler interface {
	History(ctx context.Context, c *Conn, p apron.HistoryParams, reply Reply[apron.HistoryResult]) error
}

// Log is a log for Page: its Records, in ascending log_id order, and its
// bounds (§4.3.3). Lower is its effective lower bound, history_log_id, and
// Latest its latest_log_id, both 0 for an empty log; records below Lower
// are not retrievable.
type Log struct {
	Records       []apron.Record
	Lower, Latest apron.LogID
}

// Page selects a window of a log as a history result (§4.3.2): the records
// between the bounds, at most limit of them, from the oldest with After and
// the newest without. A limit below 1 is 1.
//
// A backend whose log is a slice of records, such as a host's recent
// history, answers history with Page and nothing more.
func Page(log Log, p apron.HistoryParams, limit int) apron.HistoryResult {
	result := apron.HistoryResult{LatestLogID: log.Latest, HistoryLogID: log.Lower}
	limit = max(limit, 1)
	if p.Limit > 0 && p.Limit < limit {
		limit = p.Limit
	}
	records := log.Records
	after := max(p.After.Or(0), log.Lower)
	start := sort.Search(len(records), func(i int) bool { return records[i].LogID >= after })
	end := len(records)
	if p.Before.Set {
		end = sort.Search(len(records), func(i int) bool { return records[i].LogID > p.Before.ID })
	}
	if start >= end {
		return result
	}
	window := records[start:end]
	if len(window) > limit {
		result.More = true
		if p.After.Set {
			window = window[:limit]
		} else {
			window = window[len(window)-limit:]
		}
	}
	result.FirstLogID = window[0].LogID
	result.LastLogID = window[len(window)-1].LogID
	// Each array is made once, of the size it takes.
	var rooms, messages, memberships, reactions int
	for _, r := range window {
		switch {
		case r.Room != nil:
			rooms++
		case r.Message != nil:
			messages++
		case r.Membership != nil:
			memberships++
		case r.Reactions != nil:
			reactions++
		}
	}
	result.Rooms = sized[apron.Room](rooms)
	result.Messages = sized[apron.Message](messages)
	result.Memberships = sized[apron.Membership](memberships)
	result.Reactions = sized[apron.Reactions](reactions)
	for _, r := range window {
		switch {
		case r.Room != nil:
			result.Rooms = append(result.Rooms, *r.Room)
		case r.Message != nil:
			result.Messages = append(result.Messages, *r.Message)
		case r.Membership != nil:
			result.Memberships = append(result.Memberships, *r.Membership)
		case r.Reactions != nil:
			result.Reactions = append(result.Reactions, *r.Reactions)
		}
	}
	return result
}

// sized returns an empty slice with room for n, or nil for none.
func sized[T any](n int) []T {
	if n == 0 {
		return nil
	}
	return make([]T, 0, n)
}

// RawHistory is a history result whose records are encoded already, each a
// JSON object that a client decodes into the record of its type, as it
// would the one apron.Marshal encodes: such as a log's stored bytes. A
// server that keeps its log encoded sends it with SendRawHistory, rather
// than decode each record to have it encoded again. The records are in
// ascending log_id, as the arrays of an apron.HistoryResult (§4.3.2), and
// are sent as they are, checked to be valid JSON: the server shares them
// with the log it keeps them in, which must not change them.
type RawHistory struct {
	Rooms        []jsontext.Value `json:"rooms,omitempty"`
	Messages     []jsontext.Value `json:"messages,omitempty"`
	Reactions    []jsontext.Value `json:"reactions,omitempty"`
	Memberships  []jsontext.Value `json:"memberships,omitempty"`
	FirstLogID   apron.LogID      `json:"first_log_id,omitzero"`
	LastLogID    apron.LogID      `json:"last_log_id,omitzero"`
	More         bool             `json:"more"`
	LatestLogID  apron.LogID      `json:"latest_log_id,omitzero"`
	HistoryLogID apron.LogID      `json:"history_log_id"`
}

// SendRawHistory answers history with h, as reply.Send answers it with an
// apron.HistoryResult, and returns what Send would.
func SendRawHistory(reply Reply[apron.HistoryResult], h RawHistory, then ...apron.Frame) error {
	if reply.r == nil {
		return errors.New("apron: Send on a zero Reply")
	}
	return reply.r.send(func() any { return h }, func() (any, error) { return &h, nil }, nil, then)
}
