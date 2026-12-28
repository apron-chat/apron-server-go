package server

import (
	"context"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

type linkBackend struct{ stallBackend }

func newTestLink(t *testing.T) (*Server, *link) {
	s := New(linkBackend{}, Config{Links: func(context.Context, string) (string, bool) { return "wss://mirror.example", true }})
	return s, &link{s: s, mirror: "wss://mirror.example", users: map[string]*remoteUser{}}
}

func local(t *testing.T, s *Server, id string) *Local {
	l, err := s.Local(LocalOptions{User: apron.User{UserID: id}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// A link whose member ended, before the member's goroutine ended the
// link, ends with the next sign-in's open: its connections are not left
// open, still served as the link's.
func TestLinkOpenAfterEnd(t *testing.T) {
	s, l := newTestLink(t)
	old, ended := local(t, s, "old"), local(t, s, "member")
	ended.Close()
	l.member, l.conns = ended, []*Conn{old.Conn()}
	if _, err := l.open(local(t, s, "new").Conn()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.Done():
	case <-time.After(5 * time.Second):
		t.Error("the ended link's connection is open")
	}
}
