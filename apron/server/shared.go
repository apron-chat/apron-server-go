package server

import (
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/sharecheck"
)

// In a test binary, the values the Server shares with a backend's code,
// which it reads and does not change, are checked to be unchanged after
// each hand-over (package sharecheck): a request's params across its
// handler, and as a request answered later, or one a test made
// (aprontest.NewRequest), is answered; a connection's
// identity after each frame it sends, as it changes, and as the
// connection ends; and a frame given to a Local connection's OnFrame after
// OnFrame returns, and again as the connection ends.

// What each check names, and how to copy it.
const (
	paramsShared   = "a request's params (Request.Params, Request.Fields, and the values read from them), parts of its frame,"
	paramsCopy     = "slices.Clone, or Fields.Map"
	identityShared = "a connection's identity (Conn.Identity, and Local's, client.Conn's, and bot.Bot's), its Roles, Ext, or Unknown,"
	identityCopy   = "apron.User.Clone"
	frameShared    = "a frame given to OnFrame, which every connection it was sent to shares, or a FrameHead value read from it,"
	frameCopy      = "slices.Clone"
)

// identities are the prints of the connections' users as they were set, by
// the users, in a test binary.
var identities sync.Map // *apron.User → sharecheck.Print

// answering are the frames of requests whose params are checked as they
// are answered, with their prints, by the requests, in a test binary:
// those whose handlers returned before they were answered (Reply.Later),
// and those a test made (aprontest.NewRequest).
var answering sync.Map // *Request → printed

type printed struct {
	frame []byte
	print sharecheck.Print
}

// setUser makes u, the connection's own copy, its identity, and checks the
// one it replaces, in a test binary; nil signs it out.
func (c *Conn) setUser(u *apron.User) {
	if !sharecheck.Enabled() {
		c.user.Store(u)
		return
	}
	if u != nil {
		identities.Store(u, sharecheck.User(*u))
	}
	checkIdentity(c.user.Swap(u), true)
}

// checkIdentity checks that u, a connection's identity, is as it was set,
// and with forget forgets it, in a test binary.
func checkIdentity(u *apron.User, forget bool) {
	if u == nil || !sharecheck.Enabled() {
		return
	}
	var was any
	var ok bool
	if forget {
		was, ok = identities.LoadAndDelete(u)
	} else {
		was, ok = identities.Load(u)
	}
	if ok {
		sharecheck.Check(was.(sharecheck.Print), sharecheck.User(*u), identityShared, identityCopy)
	}
}

// checkShared checks, in a test binary, once the handling of a request
// whose frame is frame, and was is the print of, has returned, that it
// left the params and the connection's identity as they were. The params
// of a request still to be answered are checked again as it is
// (checkAnsweredLocked).
func (r *Request) checkShared(frame []byte, was sharecheck.Print) {
	r.mu.Lock()
	if r.later != nil && !r.replied {
		answering.Store(r, printed{frame, was})
	}
	r.mu.Unlock()
	sharecheck.Check(was, sharecheck.Bytes(frame), paramsShared, paramsCopy)
	if r.c != nil {
		checkIdentity(r.c.user.Load(), false)
	}
}

// checkAnsweredLocked checks, in a test binary, as a request is answered,
// with r.mu held, that its params are as they were, if they are to be
// checked then.
func (r *Request) checkAnsweredLocked() {
	if !sharecheck.Enabled() {
		return
	}
	if p, ok := answering.LoadAndDelete(r); ok {
		p := p.(printed)
		sharecheck.Check(p.print, sharecheck.Bytes(p.frame), paramsShared, paramsCopy)
	}
}

// checkedOnFrame returns onFrame, which checks, in a test binary, that
// each frame is as it was given, and the connection's identity as it was
// set, when onFrame returns; the frames are kept in log to be checked
// again as the connection ends.
func (l *Local) checkedOnFrame(onFrame func(apron.Frame), log *sharecheck.Log) func(apron.Frame) {
	return func(frame apron.Frame) {
		was := sharecheck.Bytes(frame)
		onFrame(frame)
		if sharecheck.Check(was, sharecheck.Bytes(frame), frameShared, frameCopy) {
			log.Add(frame, was, frameShared, frameCopy)
		}
		checkIdentity(l.c.user.Load(), false)
	}
}
