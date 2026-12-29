package main

import (
	"context"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/examples/ext-pronouns/pronouns"
)

func TestPronouns(t *testing.T) {
	server := aprondtest.Serve(t, aprond.DefaultConfig(), &Pronouns{})
	ada, bob := server.Guest("Ada"), server.Guest("Bob")
	if !bob.ServerInfo().Has("ext:" + pronouns.Key) {
		t.Fatalf("capabilities = %v, without ext:pronouns", bob.ServerInfo().Capabilities)
	}

	// Bob keeps Ada's ext as a client does: each user update is a patch,
	// which merges into what it keeps (§3.3.3, apron.MergeExt).
	var adaExt apron.Ext
	// setPronouns has Ada set her pronouns with me, and waits for Bob,
	// who shares a room with her, to be told.
	setPronouns := func(p pronouns.Ext) {
		t.Helper()
		if err := ada.Call("me", apron.MeParams{Ext: apron.Ext{}.With(pronouns.Key, p)}, nil); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		update, err := aprontest.Expect(ctx, bob.Conn, func(u apron.UserUpdate) bool {
			return u.New.UserID == ada.UserID && u.New.Ext[pronouns.Key] != nil
		})
		if err != nil {
			t.Fatal(err)
		}
		adaExt = apron.MergeExt(adaExt, update.New.Ext)
	}

	setPronouns(pronouns.Ext{Text: "she/her"})
	if p, ok := pronouns.Of(adaExt); !ok || p.Text != "she/her" {
		t.Fatalf("Bob reads Ada's pronouns as %+v, %v", p, ok)
	}
	// Text over the limit is kept by aprond, and read as none.
	setPronouns(pronouns.Ext{Text: "she/her, and a great deal more than forty characters"})
	if p, ok := pronouns.Of(adaExt); ok {
		t.Fatalf("Bob reads pronouns over the limit: %+v", p)
	}
	// The zero Ext clears them.
	setPronouns(pronouns.Ext{})
	if _, ok := adaExt[pronouns.Key]; ok {
		t.Fatalf("cleared pronouns are %s", adaExt[pronouns.Key])
	}
}
