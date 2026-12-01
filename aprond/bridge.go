package aprond

import "fmt"

// actsAsLocked refuses a Session of a that may not sign in as u, the user
// a acts as: the extension's own bot.
func (s *Server) actsAsLocked(a *Actor, u *userState) error {
	switch a.kind {
	case actorBot:
		if u == nil || u.Bot != a.host.name {
			return fmt.Errorf("apron: %s is not extension %s's bot", a.userID, a.host.name)
		}
		return nil
	}
	return fmt.Errorf("apron: extension %s may not act as %s", a.host.name, a.userID)
}
