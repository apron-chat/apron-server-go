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

// A Problem is something wrong with the server that persists, such as a
// store that fails its writes, from Since until it is resolved
// (Server.Problems).
type Problem struct {
	// Code names the problem, and what it is of, such as "store",
	// "follower:search", or "push:fcm.googleapis.com".
	Code string `json:"code"`
	// Text says what is wrong, as the latest failure said it.
	Text string `json:"text"`
	// Since is when it began.
	Since time.Time `json:"since"`
}

// Problems lists what is wrong with the server, by Code: problems that
// persisted past a moment's grace, so that a failure that passes at once,
// such as one push a relay refused, is not one. Each is logged once as it
// begins, and once as it is resolved. They are:
//
//   - store: the store failed to apply a batch, and the server writes
//     nothing more (Config.OnStoreError);
//   - follower:<extension>: an extension's follower of the log (OnEventFrom,
//     Follow) or its OnHistory retries what fails, for a minute or more;
//   - push:<host>: the push endpoints of a host answer 5xx, or nothing, for
//     a minute or more.
//
// aprond's --debug-addr shows them in expvar as aprond.problems.
func (s *Server) Problems() []Problem {
	return s.problems.list()
}

// Grace each kind of problem gets before it is one.
const (
	followerGrace = time.Minute
	pushGrace     = time.Minute
)

// problems tracks the server's problems. It has its own lock, which no
// other is taken under.
type problems struct {
	logger *slog.Logger
	mu     sync.Mutex
	open   map[string]*openProblem
}

type openProblem struct {
	Problem
	// visible is set once it persisted past its grace, and logged.
	visible bool
	timer   *time.Timer
}

// set records the problem code, with what its latest failure says, unless
// it is open already; it is listed and logged once it lasted grace.
func (p *problems) set(code, text string, grace time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open == nil {
		p.open = make(map[string]*openProblem)
	}
	if open, ok := p.open[code]; ok {
		open.Text = text
		return
	}
	open := &openProblem{Problem: Problem{Code: code, Text: text, Since: time.Now()}}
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

func (p *problems) showLocked(open *openProblem) {
	open.visible = true
	p.logger.Warn("problem", "code", open.Code, "text", open.Text, "since", open.Since)
}

// clear resolves the problem code, if it is open.
func (p *problems) clear(code string) {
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
		p.logger.Info("problem resolved", "code", code, "after", time.Since(open.Since).Round(time.Second))
	}
}

// stop stops the timers of the problems in their grace.
func (p *problems) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, open := range p.open {
		if open.timer != nil {
			open.timer.Stop()
		}
	}
}

func (p *problems) list() []Problem {
	p.mu.Lock()
	defer p.mu.Unlock()
	var list []Problem
	for _, code := range slices.Sorted(maps.Keys(p.open)) {
		if open := p.open[code]; open.visible {
			list = append(list, open.Problem)
		}
	}
	return list
}

// pushHost names the host of a push endpoint, for its problem's code.
func pushHost(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return cmp.Or(u.Host, endpoint)
	}
	return endpoint
}
