package sharecheck_test

import (
	"encoding/json/jsontext"
	"flag"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/testhook"
	"github.com/apron-chat/apron-server-go/apron/sharecheck"
)

// Checks run in a test binary, but not in one running benchmarks.
func TestEnabled(t *testing.T) {
	benchmarking := flag.Lookup("test.bench").Value.String() != ""
	if sharecheck.Enabled() == benchmarking {
		t.Fatalf("Enabled is %v with -test.bench %q", sharecheck.Enabled(), flag.Lookup("test.bench").Value)
	}
}

func TestPrints(t *testing.T) {
	frame := []byte(`{"method":"message","params":{}}`)
	was := sharecheck.Bytes(frame)
	if sharecheck.Bytes(slices.Clone(frame)) != was {
		t.Fatal("a copy prints differently")
	}
	frame[2] = 'M'
	if sharecheck.Bytes(frame) == was {
		t.Fatal("a change keeps the print")
	}
	if sharecheck.Bytes([]byte{}) != 0 || sharecheck.Bytes[[]byte](nil) != 0 || sharecheck.User(apron.User{}) != 0 {
		t.Fatal("an empty value prints other than 0")
	}

	u := apron.User{UserID: "ada", Roles: []string{"admin", "mod"}, Ext: apron.Ext{"a": jsontext.Value(`1`), "b": jsontext.Value(`2`)}, Unknown: jsontext.Value(`"x":1`)}
	was = sharecheck.User(u)
	for range 10 {
		// Map iterates in another order each time.
		if sharecheck.User(u.Clone()) != was {
			t.Fatal("a clone prints differently")
		}
	}
	changes := []func(u *apron.User){
		func(u *apron.User) { u.Roles[0] = "owner" },
		func(u *apron.User) { u.Roles[0], u.Roles[1] = u.Roles[1], u.Roles[0] },
		func(u *apron.User) { u.Ext["a"][0] = '3' },
		func(u *apron.User) { u.Ext["c"] = jsontext.Value(`3`) },
		func(u *apron.User) { delete(u.Ext, "b") },
		func(u *apron.User) { u.Ext["a"], u.Ext["b"] = u.Ext["b"], u.Ext["a"] },
		func(u *apron.User) { u.Unknown[1] = 'y' },
	}
	for i, change := range changes {
		c := u.Clone()
		change(&c)
		if sharecheck.User(c) == was {
			t.Errorf("change %d keeps the print", i)
		}
	}
}

func TestCheck(t *testing.T) {
	var caught []string
	testhook.SharedChanged = func(msg string) { caught = append(caught, msg) }
	t.Cleanup(func() { testhook.SharedChanged = nil })

	frame := []byte(`{"method":"message"}`)
	var log sharecheck.Log
	log.Add(frame, sharecheck.Bytes(frame), "a frame", "slices.Clone")
	if !sharecheck.Check(sharecheck.Bytes(frame), sharecheck.Bytes(frame), "a frame", "slices.Clone") || caught != nil {
		t.Fatalf("an unchanged frame: caught %q", caught)
	}
	log.Check()
	if caught != nil {
		t.Fatalf("an unchanged frame kept: caught %q", caught)
	}
	log.Add(frame, sharecheck.Bytes(frame), "a frame", "slices.Clone")
	frame[2] = 'M'
	log.Check()
	if len(caught) != 1 || !strings.Contains(caught[0], "apron: a frame was changed") || !strings.Contains(caught[0], "copy it first (slices.Clone)") {
		t.Fatalf("a frame changed once kept: caught %q", caught)
	}
	log.Check()
	if len(caught) != 1 {
		t.Fatalf("checked again, the Log still had the frame: caught %q", caught)
	}

	testhook.SharedChanged = nil
	defer func() {
		if v := recover(); v == nil {
			t.Fatal("Check did not panic")
		}
	}()
	sharecheck.Check(1, 2, "a frame", "slices.Clone")
}
