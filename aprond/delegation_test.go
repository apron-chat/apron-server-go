package aprond

import (
	"errors"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/aprond/internal/users"
)

// mayActAsLocked is the one decision of who a principal may act as: an
// extension as its bots, a link as its remote users, by ownership, and as
// a person's account by their grant to the link, which the operator
// allows too; and nobody else.
func TestMayActAs(t *testing.T) {
	app := openServer(t, Config{Delegation: []string{"irc"}, Extensions: []Extension{
		testExtension{"irc", func(*Registrar) error { return nil }},
		testExtension{"other", func(*Registrar) error { return nil }},
	}}, 10*time.Second)
	irc, other := extensionPrincipal("irc"), extensionPrincipal("other")
	ircLink, otherLink, hooksLink := irc, other, irc
	ircLink.server, otherLink.server, hooksLink.server = ircAddress, ircAddress, hooksAddress
	user := func(id string, setup func(u *userState)) *userState {
		u := newUserState(id, id)
		u.Identities = map[string]string{"webauthn": id}
		if setup != nil {
			setup(u)
		}
		return u
	}
	granted := func(p principal) func(u *userState) {
		return func(u *userState) {
			u.Delegations = map[string]users.Delegation{p.server: {Principal: p.id(), At: 1}}
		}
	}
	bot := func(owner principal) func(u *userState) {
		return func(u *userState) { u.Identities, u.Owner, u.Bot = nil, owner.id(), true }
	}
	remote := func(owner principal, id string) func(u *userState) {
		return func(u *userState) {
			u.Identities, u.Owner, u.Remote = nil, owner.id(), users.Remote{Server: owner.server, UserID: id}
		}
	}
	guest := user("guest_1", func(u *userState) { u.Identities = nil; granted(ircLink)(u) })
	retired := user("gone@irc.example:6697", remote(ircLink, "gone"))
	retired.retired = true
	forgotten := user("old@irc.example:6697", remote(ircLink, "old"))
	forgotten.Forgotten = true
	for _, step := range []struct {
		name string
		p    principal
		u    *userState
		want delegation
		err  error
	}{
		{"its bot, as itself", irc, user("relay", bot(irc)), delegation{irc, grantSelf}, nil},
		{"its bot, through a link", ircLink, user("relay", bot(irc)), delegation{}, ErrMayNotAct},
		{"its remote user, by ownership", ircLink, user("alice@irc.example:6697", remote(ircLink, "alice")), delegation{ircLink, grantOwner}, nil},
		{"its remote user, though the operator lets it act as no one", otherLink, user("alice@irc.example:6697", remote(otherLink, "alice")), delegation{otherLink, grantOwner}, nil},
		{"its remote user, through another of its links", hooksLink, user("alice@irc.example:6697", remote(ircLink, "alice")), delegation{}, ErrMayNotAct},
		{"its remote user, not through a link", irc, user("alice@irc.example:6697", remote(ircLink, "alice")), delegation{}, ErrMayNotAct},
		{"another's bot", irc, user("helper", bot(other)), delegation{}, ErrMayNotAct},
		{"another's remote user, though granted", ircLink, user("bob@irc.example:6697", func(u *userState) { remote(otherLink, "bob")(u); granted(ircLink)(u) }), delegation{}, ErrMayNotAct},
		{"a person who granted the link", ircLink, user("ada", granted(ircLink)), delegation{ircLink, grantDelegated}, nil},
		{"a person who granted the link, to the extension itself", irc, user("ada", granted(ircLink)), delegation{}, ErrMayNotAct},
		{"a person who granted another link", ircLink, user("ada", granted(hooksLink)), delegation{}, ErrNotDelegated},
		{"a person who granted another principal the address", ircLink, user("ada", granted(otherLink)), delegation{}, ErrNotDelegated},
		{"a person who granted none, or revoked it", ircLink, user("ada", nil), delegation{}, ErrNotDelegated},
		{"a person, when the operator does not let it", otherLink, user("ada", granted(otherLink)), delegation{}, ErrDelegationDisabled},
		{"a guest", ircLink, guest, delegation{}, ErrMayNotAct},
		{"no user", ircLink, nil, delegation{}, ErrMayNotAct},
		{"a user gone", ircLink, retired, delegation{}, ErrMayNotAct},
		{"a remote user forgotten", ircLink, forgotten, delegation{}, ErrMayNotAct},
		{"no principal", principal{}, user("ada", nil), delegation{}, ErrMayNotAct},
	} {
		app.mu.RLock()
		got, err := app.mayActAsLocked(step.p, step.u)
		app.mu.RUnlock()
		if got != step.want || !errors.Is(err, step.err) || (step.err == nil) != (err == nil) {
			t.Errorf("%s: %+v, %v; want %+v, %v", step.name, got, err, step.want, step.err)
		}
		if err != nil && !errors.Is(err, ErrMayNotAct) {
			t.Errorf("%s: %v is no ErrMayNotAct", step.name, err)
		}
	}

	// A person the operator does not admit, though they granted it.
	app.mu.Lock()
	app.allowlist = &allowlist{principals: map[Principal]bool{}}
	_, err := app.mayActAsLocked(ircLink, user("ada", granted(ircLink)))
	app.allowlist = nil
	app.mu.Unlock()
	if !errors.Is(err, ErrMayNotAct) {
		t.Errorf("a person not admitted: %v", err)
	}
}

// What an act may do follows from its delegation alone: by delegation, it
// may not manage the account, has a deduplication scope of its own, does
// not show the user present, and is marked with its link's server; by a
// person's grant, it does not change their profile either.
func TestDelegationRules(t *testing.T) {
	type rules struct {
		link                      string
		manages, present, profile bool
		scope                     string
	}
	irc := extensionPrincipal("irc")
	ircLink := irc
	ircLink.server = ircAddress
	for _, step := range []struct {
		name string
		d    delegation
		want rules
	}{
		{"a person's own", delegation{}, rules{"", true, true, true, ""}},
		{"an extension as its bot", delegation{irc, grantSelf}, rules{"", true, true, true, ""}},
		{"a link as its remote user", delegation{ircLink, grantOwner}, rules{ircAddress, false, false, true, "via ~ext:irc"}},
		{"a link as a person", delegation{ircLink, grantDelegated}, rules{ircAddress, false, false, false, "via ~ext:irc"}},
	} {
		d := step.d
		if got := (rules{d.link(), d.manages(), d.present(), d.changesProfile(), d.dedupScope()}); got != step.want {
			t.Errorf("%s: %+v, want %+v", step.name, got, step.want)
		}
	}
}
