package lobby

import (
	"context"

	"github.com/apron-chat/apron-server-go/aprond"
)

// User is the user id as the policy reads it.
func (a *Access) User(id string) (aprond.User, bool) { return a.host.Load().User(id) }

// WelcomeAs welcomes u on by's word as /welcome does, deciding from u as
// the caller read it, which may be stale by now.
func (a *Access) WelcomeAs(ctx context.Context, u aprond.User, by string) (string, error) {
	return a.welcome(ctx, u, by)
}
