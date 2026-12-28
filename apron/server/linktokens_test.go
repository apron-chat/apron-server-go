package server_test

import (
	"context"
	"testing"

	"github.com/apron-chat/apron-server-go/apron/server"
)

// A link token is derived from the secret and the whole value, so that it
// is the same across restarts, only with that secret, and no longer once
// the value changes; the fragment is not part of the mirror's address.
func TestLinkTokens(t *testing.T) {
	ctx := context.Background()
	links, err := server.NewLinkTokens([]byte("key"), "wss://mirror.example/ws")
	if err != nil || len(links) != 1 {
		t.Fatalf("NewLinkTokens: %v, %v", links, err)
	}
	// The token ssh-chat derived for these before, which its invites carry.
	const token = "65UJ7ShhF10WpCGp-H4puPkgKesCwPMu9VkUBjyj8go"
	if mirror, ok := links.Mirror(ctx, token); !ok || mirror != "wss://mirror.example/ws" {
		t.Errorf("Mirror(%s): %q, %v; tokens %v", token, mirror, ok, links)
	}
	other, _ := server.NewLinkTokens([]byte("other key"), "wss://mirror.example/ws")
	if _, ok := other.Mirror(ctx, token); ok {
		t.Error("another secret's token signs in")
	}
	changed, err := server.NewLinkTokens([]byte("key"), "wss://mirror.example/ws#2")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := changed.Mirror(ctx, token); ok {
		t.Error("the old token signs in after the value changed")
	}
	for token := range changed {
		if mirror, ok := changed.Mirror(ctx, token); !ok || mirror != "wss://mirror.example/ws" {
			t.Errorf("with #2: %q, %v", mirror, ok)
		}
	}
	if _, err := server.NewLinkTokens([]byte("key"), "mirror.example"); err == nil {
		t.Error("an address without a scheme was taken")
	}
}
