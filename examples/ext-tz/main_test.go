package main

import (
	"context"
	"testing"
	"time"
	// tz.Of loads zones, which a machine without zoneinfo has only so.
	_ "time/tzdata"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/examples/ext-tz/tz"
)

func TestTZ(t *testing.T) {
	server := aprondtest.Serve(t, aprond.DefaultConfig(), &TZ{})
	ada, bob := server.Guest("Ada"), server.Guest("Bob")
	if !bob.ServerInfo().Has("ext:" + tz.Key) {
		t.Fatalf("capabilities = %v, without ext:tz", bob.ServerInfo().Capabilities)
	}

	// Bob keeps Ada's ext as a client does: each user update is a patch,
	// which merges into what it keeps (§3.3.3, apron.MergeExt).
	var adaExt apron.Ext
	// setZone has Ada set her time zone with me, and waits for Bob, who
	// shares a room with her, to be told.
	setZone := func(z tz.Ext) {
		t.Helper()
		if err := ada.Call("me", apron.MeParams{Ext: apron.Ext{}.With(tz.Key, z)}, nil); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		update, err := aprontest.Expect(ctx, bob.Conn, func(u apron.UserUpdate) bool {
			return u.New.UserID == ada.UserID && u.New.Ext[tz.Key] != nil
		})
		if err != nil {
			t.Fatal(err)
		}
		adaExt = apron.MergeExt(adaExt, update.New.Ext)
	}

	setZone("Europe/Oslo")
	z, ok := tz.Of(adaExt)
	if !ok || z != "Europe/Oslo" {
		t.Fatalf("Bob reads Ada's time zone as %q, %v", z, ok)
	}
	loc, err := z.Location()
	if err != nil {
		t.Fatal(err)
	}
	// Midsummer noon in UTC is 14:00 in Oslo, on summer time.
	if local := time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC).In(loc); local.Hour() != 14 {
		t.Fatalf("noon UTC in Oslo is %v", local)
	}
	// A name that is no zone is kept by aprond, and read as none.
	for _, name := range []tz.Ext{"Europe/Atlantis", "Local"} {
		setZone(name)
		if z, ok := tz.Of(adaExt); ok {
			t.Fatalf("Bob reads %q as a time zone: %q", name, z)
		}
	}
	// "", the empty value, clears it.
	setZone("")
	if _, ok := adaExt[tz.Key]; ok {
		t.Fatalf("a cleared time zone is %s", adaExt[tz.Key])
	}
}
