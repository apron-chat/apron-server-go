package aprond

import (
	"errors"
	"testing"
	"time"
)

// mayActAsLocked is the one decision of who an extension may act as: the
// users it owns, by ownership, its bot as itself; a person's account by
// their grant, which the operator allows too; and nobody else.
func TestMayActAs(t *testing.T) {
	app := openServer(t, Config{DoublePuppet: []string{"irc"}, Extensions: []Extension{
		testExtension{"irc", func(*Registrar) error { return nil }},
		testExtension{"other", func(*Registrar) error { return nil }},
	}}, 10*time.Second)
	user := func(id string, setup func(u *userState)) *userState {
		u := newUserState(id, id)
		u.Identities = map[string]string{"webauthn": id}
		if setup != nil {
			setup(u)
		}
		return u
	}
	allowed := func(names ...string) func(u *userState) {
		return func(u *userState) {
			u.DoublePuppets = map[string]int64{}
			for _, name := range names {
				u.DoublePuppets[name] = 1
			}
		}
	}
	bot := func(owner string) func(u *userState) {
		return func(u *userState) { u.Identities, u.Owner, u.Bot = nil, owner, true }
	}
	ghost := func(owner string) func(u *userState) {
		return func(u *userState) { u.Identities, u.Owner = nil, owner }
	}
	guest := user("guest_1", func(u *userState) { u.Identities = nil; allowed("irc")(u) })
	retired := user("ghost", ghost("irc"))
	retired.retired = true
	for _, step := range []struct {
		name, ext string
		u         *userState
		want      delegation
		err       error
	}{
		{"its bot, as itself", "irc", user("relay", bot("irc")), delegation{"irc", grantSelf}, nil},
		{"its ghost, by ownership", "irc", user("irc:alice", ghost("irc")), delegation{"irc", grantOwner}, nil},
		{"its ghost, though the operator lets it double puppet no one", "other", user("other:alice", ghost("other")), delegation{"other", grantOwner}, nil},
		{"another's bot", "irc", user("helper", bot("other")), delegation{}, ErrMayNotAct},
		{"another's ghost, though allowed", "irc", user("other:bob", func(u *userState) { ghost("other")(u); allowed("irc")(u) }), delegation{}, ErrMayNotAct},
		{"a person who allowed it", "irc", user("ada", allowed("irc")), delegation{"irc", grantDoublePuppet}, nil},
		{"a person who allowed another", "irc", user("ada", allowed("other")), delegation{}, ErrDoublePuppetNotAllowed},
		{"a person who allowed none, or revoked it", "irc", user("ada", nil), delegation{}, ErrDoublePuppetNotAllowed},
		{"a person, when the operator does not let it", "other", user("ada", allowed("other")), delegation{}, ErrDoublePuppetDisabled},
		{"a guest", "irc", guest, delegation{}, ErrMayNotAct},
		{"no user", "irc", nil, delegation{}, ErrMayNotAct},
		{"a user gone", "irc", retired, delegation{}, ErrMayNotAct},
	} {
		app.mu.RLock()
		got, err := app.mayActAsLocked(step.ext, step.u)
		app.mu.RUnlock()
		if got != step.want || !errors.Is(err, step.err) || (step.err == nil) != (err == nil) {
			t.Errorf("%s: %+v, %v; want %+v, %v", step.name, got, err, step.want, step.err)
		}
		if err != nil && !errors.Is(err, ErrMayNotAct) {
			t.Errorf("%s: %v is no ErrMayNotAct", step.name, err)
		}
	}

	// A person the operator does not admit, though they allowed it.
	app.mu.Lock()
	app.allowlist = &allowlist{principals: map[Principal]bool{}}
	_, err := app.mayActAsLocked("irc", user("ada", allowed("irc")))
	app.allowlist = nil
	app.mu.Unlock()
	if !errors.Is(err, ErrMayNotAct) {
		t.Errorf("a person not admitted: %v", err)
	}
}

// What an act may do follows from its delegation alone: by delegation, it
// is marked, may not manage the account, has a deduplication scope of its
// own, and does not show the user present; by a person's grant, it does
// not change their profile either.
func TestDelegationRules(t *testing.T) {
	type rules struct {
		via                       string
		manages, present, profile bool
		scope                     string
	}
	for _, step := range []struct {
		name string
		d    delegation
		want rules
	}{
		{"a person's own", delegation{}, rules{"", true, true, true, ""}},
		{"an extension as its bot", delegation{"irc", grantSelf}, rules{"", true, true, true, ""}},
		{"an extension as its ghost", delegation{"irc", grantOwner}, rules{"irc", false, false, true, "via irc"}},
		{"a double puppet", delegation{"irc", grantDoublePuppet}, rules{"irc", false, false, false, "via irc"}},
	} {
		d := step.d
		if got := (rules{d.via(), d.manages(), d.present(), d.changesProfile(), d.dedupScope()}); got != step.want {
			t.Errorf("%s: %+v, want %+v", step.name, got, step.want)
		}
	}
}
