package aprond

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"

	"github.com/apron-chat/apron-server-go/apron/server"
)

// The requests a link's account sent, kept past a restart. A remote
// server, such as a trusted federation mirror, sends its users' writes on
// its link's account (ext:remote), and resends one whose result it did
// not get, after either end restarts too, with the same request id
// (recipes/trusted_federation.md, Writing). The server keeps the outcomes
// of each user's latest requests in memory (§1.2), which a restart here
// forgets; so it keeps, in the store, the results of each link account's
// latest writes as its remote users (sentMethods): maxSent of them, for
// each link, of at most maxSentResult bytes each, the oldest forgotten
// first. A request of the account's with the id of one kept, and the same
// method and params, is answered with the result kept, and changes
// nothing; one with the id of one kept, and other params, is
// invalid_params, as it is within §1.2. A result is kept as its request's
// changes are, in the same store batch, when the request is answered
// within the server's lock (lockAs), as message, reactions, room_set,
// room_join and room_leave are; so a restart that keeps the change keeps
// its result.

// sentPrefix starts the KV keys of the results kept of a link's account's
// requests, in its extension's store (reservedKeyPrefix): + a hash of the
// link and the request id.
const sentPrefix = reservedKeyPrefix + "sent/"

// maxSent bounds the requests kept of each link's account, and
// maxSentResult the bytes of a result kept: a request with a larger one
// is kept in memory alone (§1.2).
const (
	maxSent       = 1024
	maxSentResult = 16 << 10
)

// sentMethods are the requests of a link's account, as a remote user,
// whose results are kept: those that write.
var sentMethods = map[string]bool{"message": true, "reactions": true, "room_set": true, "room_join": true, "room_leave": true}

// sentRequest is a request a link's account sent as a remote user, and
// its result.
type sentRequest struct {
	key         string         `json:"-"`
	Link        string         `json:"link"`
	ID          string         `json:"id"`
	Method      string         `json:"method"`
	Fingerprint []byte         `json:"fingerprint"`
	Result      jsontext.Value `json:"result"`
	Seq         uint64         `json:"seq"`
}

// sentRing is a link's requests kept, by id, and in the order they were
// kept, oldest first.
type sentRing struct {
	byID  map[string]*sentRequest
	order []*sentRequest
	seq   uint64
}

// sending is a request of a link's account served as a remote user,
// whose result is to be kept: once it is answered, as the server's lock
// the request's handler takes is released (unlock), or else once the
// handler returns (serveIn).
type sending struct {
	link string
	r    *server.Request
}

// sentKey is the KV key of a request id of a link's account.
func sentKey(link, id string) string {
	sum := sha256.Sum256([]byte(link + "\x00" + id))
	return sentPrefix + base64.RawURLEncoding.EncodeToString(sum[:18])
}

// loadSentLocked reads the requests kept of the link l's account from its
// extension's store, as it is bound first at a start.
func (s *Server) loadSentLocked(l *Link) {
	kind := extEntryPrefix + l.host.name
	ring := &sentRing{byID: make(map[string]*sentRequest)}
	for _, key := range s.extData.Keys(kind, sentPrefix) {
		raw, _ := s.extData.Get(kind, key)
		var sent sentRequest
		if json.Unmarshal(raw, &sent) != nil {
			s.extData.Delete(kind, key)
			continue
		}
		if sent.Link != l.address {
			continue
		}
		sent.key = key
		ring.byID[sent.ID] = &sent
		ring.order = append(ring.order, &sent)
		ring.seq = max(ring.seq, sent.Seq)
	}
	slices.SortFunc(ring.order, func(a, b *sentRequest) int { return cmp.Compare(a.Seq, b.Seq) })
	if s.sent == nil {
		s.sent = make(map[string]*sentRing)
	}
	s.sent[l.address] = ring
	s.trimSentLocked(l, ring)
}

// trimSentLocked forgets the oldest requests kept of l past maxSent.
func (s *Server) trimSentLocked(l *Link, ring *sentRing) {
	for len(ring.order) > maxSent {
		oldest := ring.order[0]
		ring.order = ring.order[1:]
		delete(ring.byID, oldest.ID)
		s.extData.Delete(extEntryPrefix+l.host.name, oldest.key)
	}
}

// replaySent answers r, a request of the account of the link at address
// as a remote user, with the result kept of the request it resends, and
// reports whether it did so; it refuses one that reuses a kept request's
// id for another operation.
func (s *Server) replaySent(address string, r *server.Request) (bool, *Error) {
	if !sentMethods[r.Method] {
		return false, nil
	}
	s.mu.RLock()
	var sent *sentRequest
	if ring := s.sent[address]; ring != nil {
		sent = ring.byID[r.ID]
	}
	s.mu.RUnlock()
	if sent == nil {
		return false, nil
	}
	fingerprint := r.Fingerprint()
	if sent.Method != r.Method || !bytes.Equal(sent.Fingerprint, fingerprint[:]) {
		return false, invalidParams("Request id %q was already used for another operation", r.ID)
	}
	if err := r.Replay(sent.Result); err != nil {
		return false, internalError()
	}
	return true, nil
}

// keepSentLocked keeps the result of the request p, once it has one, and
// it is not kept already.
func (s *Server) keepSentLocked(p *sending) {
	l := s.links[p.link]
	ring := s.sent[p.link]
	if l == nil || ring == nil || ring.byID[p.r.ID] != nil {
		return
	}
	result, ok := p.r.Result()
	if !ok || len(result) > maxSentResult {
		return
	}
	fingerprint := p.r.Fingerprint()
	ring.seq++
	sent := &sentRequest{key: sentKey(p.link, p.r.ID), Link: p.link, ID: p.r.ID, Method: p.r.Method, Fingerprint: fingerprint[:], Result: result, Seq: ring.seq}
	raw, err := json.Marshal(sent)
	if err != nil {
		s.logger.Error("cannot keep a link's request", "link", p.link, "error", fmt.Sprint(err))
		return
	}
	ring.byID[sent.ID] = sent
	ring.order = append(ring.order, sent)
	s.extData.Put(extEntryPrefix+l.host.name, sent.key, raw)
	s.trimSentLocked(l, ring)
}
