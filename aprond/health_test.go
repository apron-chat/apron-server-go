package aprond

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apron-chat/apron-server-go/store"
)

// A fault is listed, and logged, once it lasted its grace, and logged
// again as it is resolved; one resolved within its grace never is.
func TestFaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logged lockedBuffer
		p := faults{logger: slog.New(slog.NewTextHandler(&logged, nil))}
		p.set("push:a.example", "no answer", time.Minute)
		p.set("push:b.example", "no answer", time.Minute)
		p.clear("push:b.example")
		if got := p.list(); len(got) != 0 {
			t.Fatalf("listed %v within the grace", got)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		p.set("push:a.example", "answers 503", time.Minute)
		got := p.list()
		if len(got) != 1 || got[0].Code != "push:a.example" || got[0].Text != "answers 503" {
			t.Fatalf("listed %v", got)
		}
		p.clear("push:a.example")
		if len(p.list()) != 0 || strings.Count(logged.String(), "msg=fault ") != 1 || !strings.Contains(logged.String(), "fault resolved") || strings.Contains(logged.String(), "b.example") {
			t.Fatalf("logged %q", logged.String())
		}
		// expvar encodes with encoding/json, which encodes a nil slice as null.
		if encoded, err := json.Marshal(Health{Faults: p.list()}); err != nil || string(encoded) != `{"faults":[]}` {
			t.Fatalf("healthy encodes as %s, %v", encoded, err)
		}
	})
}

// A store that fails is a fault at once; a follower that retries an
// event for a minute is one, until it gets past it.
func TestServerHealth(t *testing.T) {
	backing := &failingStore{Memory: store.NewMemory()}
	failed := make(chan error, 1)
	bs := newBenchServer(t, Config{Store: backing, OnStoreError: func(err error) { failed <- err }})
	backing.failing.Store(true)
	bs.guest().call(t, "message", map[string]any{"body": map[string]any{"text": "lost"}})
	<-failed
	if got := bs.s.Health(); got.OK() || len(got.Faults) != 1 || got.Faults[0].Code != "store" || !strings.Contains(got.Faults[0].Text, "disk full") {
		t.Fatalf("health %+v", got)
	}

	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		fail.Store(true)
		ext := testExtension{"stuck", func(r *Registrar) error {
			r.OnEventFrom(0, func(context.Context, Event) error {
				if fail.Load() {
					return errors.New("not yet")
				}
				return nil
			})
			return nil
		}}
		bs := newBenchServer(t, Config{Extensions: defaults().Add(ext)})
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if got := bs.s.Health(); len(got.Faults) != 1 || got.Faults[0].Code != "follower:stuck.OnEventFrom" {
			t.Fatalf("health %+v", got)
		}
		fail.Store(false)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if got := bs.s.Health(); !got.OK() {
			t.Fatalf("health %+v once it got past the event", got)
		}
	})
}

// The push endpoints of a host that answer 5xx for a minute are a fault,
// until one is accepted.
func TestPushFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := DefaultConfig()
		config.AllowInsecurePush = true
		app, httpServer := newMemoryServer(t, config)
		relay := newMemoryRelay(t, app)
		relay.failing.Store(true)
		a := dialTestClient(t, httpServer)
		carol := addAccount(t, app, "carol", a)
		addPush(app, carol, pushRegistration{URL: relay.URL + "/flaky", Triggers: triggerJoined})
		save(t, a, "first", map[string]any{"body": map[string]any{"text": "one"}})
		if got := relay.pushes(t, app, a); len(got) != 1 {
			t.Fatalf("pushes %v", got)
		}
		time.Sleep(pushGrace)
		synctest.Wait()
		if got := app.Health(); len(got.Faults) != 1 || got.Faults[0].Code != "push:aprond.test" || !strings.Contains(got.Faults[0].Text, "500") {
			t.Fatalf("health %+v", got)
		}
		relay.failing.Store(false)
		// A connection that read nothing for a minute was closed as gone.
		b := dialTestClient(t, httpServer)
		save(t, b, "second", map[string]any{"body": map[string]any{"text": "two"}})
		relay.pushes(t, app, b)
		if got := app.Health(); !got.OK() {
			t.Fatalf("health %+v once a push was accepted", got)
		}
	})
}
