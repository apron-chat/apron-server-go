// Package sharecheck catches, in tests, a change to a value that is
// shared, and read only, with whoever handed it over: a frame given to
// OnFrame, which every recipient of a broadcast shares, and the FrameHead
// values read from it; a request's params and Fields; a connection's
// identity. Copying each where it is handed over would cost what sharing
// it saves (PROFILING.md, "Sharing or copying"), so it is shared, and
// checked instead: in a test binary, what hands a value over takes its
// Print first, and Checks it after, and again where a reference to it
// could outlive the call, such as when the connection ends. A change
// panics, naming the value, and saying to copy it first.
//
// Outside a test binary, Enabled is false, and a caller that tests it
// before taking a print pays one load of a bool. This package does not
// import package testing, which a server's binary is built without: a
// binary is a test binary once package testing has registered its flags,
// and checks are off in one running benchmarks (-test.bench), whose
// numbers are those of the code without them.
package sharecheck

import (
	"encoding/json/jsontext"
	"flag"
	"hash/maphash"
	"sync"
	"sync/atomic"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/testhook"
)

// state is whether checks run, once that is decided.
var state atomic.Uint32

const (
	undecided uint32 = iota
	off
	on
)

// Enabled reports whether values are checked: in a test binary, once its
// flags are parsed, but not while it runs benchmarks.
func Enabled() bool {
	switch state.Load() {
	case on:
		return !testhook.SharecheckPaused.Load()
	case off:
		return false
	}
	return decide()
}

// decide decides whether checks run, once the flags are parsed: before,
// as in a package's initialization, nothing is checked, and nothing
// decided.
func decide() bool {
	if !flag.Parsed() {
		return false
	}
	enabled := flag.Lookup("test.v") != nil
	if bench := flag.Lookup("test.bench"); bench != nil && bench.Value.String() != "" {
		enabled = false
	}
	if enabled {
		state.Store(on)
	} else {
		state.Store(off)
	}
	return enabled
}

// A Print is a fingerprint of a value's contents, which changes when they
// do. That of an empty value, which has no contents to change, is 0, the
// zero Print.
type Print uint64

var seed = maphash.MakeSeed()

// Bytes is the print of a byte slice, such as a frame or a raw JSON
// value.
func Bytes[B ~[]byte](b B) Print {
	if len(b) == 0 {
		return 0
	}
	return Print(maphash.Bytes(seed, b))
}

// Strings is the print of a slice of strings: of which strings it holds,
// in order.
func Strings(s []string) Print {
	p := Print(len(s))
	for _, v := range s {
		p = p.and(Print(maphash.String(seed, v)))
	}
	return p
}

// Map is the print of an object of raw values, such as an apron.Ext: of
// its keys and their values, in any order.
func Map[M ~map[string]V, V ~[]byte](m M) Print {
	p := Print(len(m))
	for key, value := range m {
		// Added, so that the order of the keys does not count.
		p += Print(maphash.String(seed, key)).and(Bytes(value))
	}
	return p
}

// User is the print of what a copy of u shares with it: its Roles, Ext,
// and Unknown.
func User(u apron.User) Print {
	return Strings(u.Roles).and(Map(u.Ext)).and(Bytes(u.Unknown))
}

// And is the print of two values together, in order.
func (p Print) And(q Print) Print { return p.and(q) }

func (p Print) and(q Print) Print {
	const k = 0x9e3779b97f4a7c15
	x := (uint64(p) ^ uint64(q)>>29) * k
	return Print(x ^ (x >> 32) ^ uint64(q))
}

// Check panics, unless now is was, the print of what was handed over
// before: what names the value, such as "the frame given to OnFrame", and
// how tells how to copy it, such as "slices.Clone". It reports whether
// now is was, for a test that has Fail report rather than panic.
func Check(was, now Print, what, how string) bool {
	if was != now {
		Fail(what, how)
		return false
	}
	return true
}

// Fail panics, or, in this module's own tests, reports, that what was
// changed: it is shared, and read only, and how copies it.
func Fail(what, how string) {
	msg := "apron: " + what + " was changed by code it was handed to, but it is shared, and read only: copy it first (" + how + "), and change the copy"
	if report := testhook.SharedChanged; report != nil {
		report(msg)
		return
	}
	panic(msg)
}

// A Log keeps the values handed over, the latest logSize of them, to check
// them all again later, such as when the connection they were handed over
// on ends: one kept past the call it was handed to, and changed after it,
// is caught then. The zero Log is empty.
type Log struct {
	mu      sync.Mutex
	entries [logSize]logEntry
	next    int
}

const logSize = 64

type logEntry struct {
	what, how string
	value     jsontext.Value
	print     Print
}

// Add keeps value, handed over as what, with its print, which it had
// when it was.
func (l *Log) Add(value []byte, print Print, what, how string) {
	l.mu.Lock()
	l.entries[l.next%logSize] = logEntry{what, how, value, print}
	l.next++
	l.mu.Unlock()
}

// Check checks each value kept again, and forgets them.
func (l *Log) Check() {
	l.mu.Lock()
	entries := l.entries
	l.entries, l.next = [logSize]logEntry{}, 0
	l.mu.Unlock()
	for _, e := range entries {
		if e.value != nil {
			Check(e.print, Bytes(e.value), e.what, e.how)
		}
	}
}
