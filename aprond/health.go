package aprond

import (
	"cmp"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"sync"
	"time"
)

// Health is what is wrong with the server, if anything (Server.Health). It
// is about health alone: what the server measures, such as its history
// retention, it reports elsewhere (RetentionStatus).
type Health struct {
	// Faults are what persists as wrong, by Code; none when the server is
	// healthy.
	Faults []Fault `json:"faults"`
}

// OK reports whether nothing is wrong with the server.
func (h Health) OK() bool { return len(h.Faults) == 0 }

// A FaultCode names a fault, and what it is of, such as "store",
// "follower:search.OnEventFrom", or "push:fcm.googleapis.com".
type FaultCode string

// A Fault is something wrong with the server that persists, such as a
// store that fails its writes, from Since until it is resolved.
type Fault struct {
	Code FaultCode `json:"code"`
	// Text says what is wrong, as the latest failure said it.
	Text string `json:"text"`
	// Since is when it began.
	Since time.Time `json:"since"`
}

// Health reports what is wrong with the server: the faults that persisted
// past a moment's grace, so that a failure that passes at once, such as
// one delivery a push service or webhook refused, is not one. Each is
// logged once as it begins, and once as it is resolved. They are:
//
//   - store: the store failed to apply a batch, and the server writes
//     nothing more (Config.OnStoreError);
//   - follower:<extension>.<follower>: an extension's follower of the log
//     (OnEventFrom, Follow) or its OnHistory retries what fails, for a
//     minute or more;
//   - push:<host>: the push endpoints of a host answer 5xx, or nothing, for
//     a minute or more.
//
// It takes no lock but its own, for a caller to ask as often as it checks.
// aprond's --debug-addr shows it in expvar as aprond.health.
func (s *Server) Health() Health {
	return Health{Faults: s.faults.list()}
}

// Grace each kind of fault gets before it is one.
const (
	followerGrace = time.Minute
	pushGrace     = time.Minute
)

// faults tracks the server's faults. It has its own lock, which no other
// is taken under.
type faults struct {
	logger *slog.Logger
	mu     sync.Mutex
	open   map[FaultCode]*openFault
}

type openFault struct {
	Fault
	// visible is set once it persisted past its grace, and logged.
	visible bool
	timer   *time.Timer
}

// set records the fault code, with what its latest failure says, unless
// it is open already; it is listed and logged once it lasted grace.
func (p *faults) set(code FaultCode, text string, grace time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open == nil {
		p.open = make(map[FaultCode]*openFault)
	}
	if open, ok := p.open[code]; ok {
		open.Text = text
		return
	}
	open := &openFault{Fault: Fault{Code: code, Text: text, Since: time.Now()}}
	p.open[code] = open
	if grace <= 0 {
		p.showLocked(open)
		return
	}
	open.timer = time.AfterFunc(grace, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.open[code] == open {
			p.showLocked(open)
		}
	})
}

func (p *faults) showLocked(open *openFault) {
	open.visible = true
	p.logger.Warn("fault", "code", open.Code, "text", open.Text, "since", open.Since)
}

// clear resolves the fault code, if it is open.
func (p *faults) clear(code FaultCode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	open, ok := p.open[code]
	if !ok {
		return
	}
	delete(p.open, code)
	if open.timer != nil {
		open.timer.Stop()
	}
	if open.visible {
		p.logger.Info("fault resolved", "code", code, "after", time.Since(open.Since).Round(time.Second))
	}
}

// stop stops the timers of the faults in their grace.
func (p *faults) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, open := range p.open {
		if open.timer != nil {
			open.timer.Stop()
		}
	}
}

// list returns the faults past their grace, by code, never nil, so that
// a healthy server's faults encode as [] with encoding/json too, as expvar
// encodes them.
func (p *faults) list() []Fault {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := []Fault{}
	for _, code := range slices.Sorted(maps.Keys(p.open)) {
		if open := p.open[code]; open.visible {
			list = append(list, open.Fault)
		}
	}
	return list
}

// pushHost names the host of a push endpoint, for its fault's code.
func pushHost(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return cmp.Or(u.Host, endpoint)
	}
	return endpoint
}
