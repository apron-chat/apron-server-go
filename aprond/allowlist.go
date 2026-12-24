package aprond

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/internal/auth/email"
	"github.com/apron-chat/apron-server-go/internal/auth/external"
	"github.com/apron-chat/apron-server-go/internal/auth/passkey"
	"github.com/apron-chat/apron-server-go/internal/authn"
)

// A server whose sign-in an extension restricts (Registrar.RestrictSignIn)
// admits only accounts on the extension's Allowlist, and no guests. The
// server checks the list itself, under its lock, wherever a connection
// signs in or an account is made, so no extension code runs there: an
// email sign-in, an external sign-in, a passkey, a session token's resume,
// and a device token. Taking an entry off the list signs its accounts out
// everywhere.

// Principal names an account, or who may make one: by an identity of a
// scheme, such as an email address, or by an existing account's user_id.
// The allowlist and Config.Roles name accounts by principals.
type Principal struct {
	// kind is a scheme's name, or principalUser.
	kind  string
	value string
}

// principalUser is the kind of a Principal that names a user_id.
const principalUser = "user"

// principalKinds are the kinds a Principal may have: the schemes the
// server knows, and user_ids.
var principalKinds = []string{email.Name, external.Name, passkey.Name, principalUser}

// Email names whoever proves they hold an email address (§4.11.4), and the
// account with that address.
func Email(address string) Principal {
	return Principal{email.Name, strings.ToLower(strings.TrimSpace(address))}
}

// ExternalID names the identity an external sign-in proves, as
// Identity.Subject, and the account with it.
func ExternalID(subject string) Principal { return Principal{external.Name, subject} }

// UserID names an existing account by its user_id, ignoring case, as
// user_ids are unique. It never admits a new account: anyone may request a
// user_id.
func UserID(id string) Principal { return Principal{principalUser, strings.ToLower(id)} }

// principalOf names an identity, as the allowlist and Config.Roles match
// it.
func principalOf(id authn.Identity) Principal { return Principal{id.Scheme, id.Subject} }

// String writes the principal as ParsePrincipal reads it: email:<address>,
// external:<subject>, webauthn:<user handle>, or user:<user_id>.
func (p Principal) String() string { return p.kind + ":" + p.value }

// ParsePrincipal reads email:<address>, external:<subject>,
// webauthn:<user handle>, or user:<user_id>; text with an @ and no such
// prefix is an address.
func ParsePrincipal(text string) (Principal, error) {
	text = strings.TrimSpace(text)
	if kind, value, found := strings.Cut(text, ":"); found && slices.Contains(principalKinds, kind) {
		p := newPrincipal(kind, value)
		return p, p.check()
	}
	if strings.Contains(text, "@") {
		p := Email(text)
		return p, p.check()
	}
	return Principal{}, fmt.Errorf("apron: %q is not email:<address>, external:<subject>, webauthn:<user handle>, or user:<user_id>", text)
}

// newPrincipal names value of a kind, normalized as that kind's are.
func newPrincipal(kind, value string) Principal {
	switch kind {
	case email.Name:
		return Email(value)
	case principalUser:
		return UserID(value)
	}
	return Principal{kind, value}
}

// roleHolder reads a holder of a role in Config.Roles: a principal as
// ParsePrincipal reads it, or a bare user_id or email address, which names
// an account by its user_id, and by its address too when it is one.
func roleHolder(text string) ([]Principal, error) {
	text = strings.TrimSpace(text)
	if kind, _, found := strings.Cut(text, ":"); found {
		// No user_id has a colon, so a holder with one names a kind.
		if !slices.Contains(principalKinds, kind) {
			return nil, fmt.Errorf("apron: role holder %q names no kind of %s", text, strings.Join(principalKinds, ", "))
		}
		p, err := ParsePrincipal(text)
		return []Principal{p}, err
	}
	var holders []Principal
	if address := Email(text); address.check() == nil {
		holders = append(holders, address)
	}
	if id := UserID(text); id.check() == nil {
		holders = append(holders, id)
	}
	if holders == nil {
		return nil, fmt.Errorf("apron: role holder %q is not a user_id, an email address, or kind:subject", text)
	}
	return holders, nil
}

func (p Principal) check() error {
	switch {
	case p.kind == email.Name && email.Normalize(p.value) == "":
		return fmt.Errorf("apron: %q is not an email address", p.value)
	case p.kind == principalUser && !validID(p.value):
		return fmt.Errorf("apron: %q is not a user_id", p.value)
	case p.kind == "":
		return errors.New("apron: the zero Principal names nobody")
	case p.value == "":
		return fmt.Errorf("apron: a %s principal is not empty", p.kind)
	}
	return nil
}

// Allowlist is who may sign in to a server whose sign-in an extension
// restricted. Only that extension holds it.
type Allowlist struct{ s *Server }

// allowlist is the server's: the principals that may sign in.
type allowlist struct {
	host       *Host
	principals map[Principal]bool
}

// RestrictSignIn makes the server admit only the accounts on the returned
// Allowlist, which starts empty, and no guests; one extension may. Before a
// connection signs in, its server frame then holds only what signing in
// needs, and the full one follows the sign-in (§3.1). Bots are the
// extensions' own, and not restricted.
//
// The list lives in memory: the extension fills it during Init, from its
// settings or its Store, and keeps it as it changes. Once every extension's
// Init has returned, the accounts the list does not admit are signed out,
// as when an entry was taken off it while the server was down.
func (r *Registrar) RestrictSignIn() *Allowlist {
	r.register("restricted sign-in", func() error {
		if r.s.allowlist != nil {
			return fmt.Errorf("extension %s restricts sign-in already", r.s.allowlist.host.name)
		}
		r.s.allowlist = &allowlist{host: r.Host, principals: make(map[Principal]bool)}
		return nil
	})
	return &Allowlist{s: r.s}
}

// Allow lets the principals sign in.
func (a *Allowlist) Allow(principals ...Principal) error {
	for _, p := range principals {
		if err := p.check(); err != nil {
			return err
		}
	}
	s := a.s
	s.mu.Lock()
	defer s.unlock()
	for _, p := range principals {
		s.allowlist.principals[p] = true
	}
	return nil
}

// Disallow takes the principals off the list, ends the admission of the
// accounts they name that an invitation made (Enrollment.Admitted), and
// signs out the accounts they let in that nothing else on it does: their connections close, and
// their session tokens, device tokens, and push registrations are
// forgotten.
func (a *Allowlist) Disallow(principals ...Principal) {
	s := a.s
	s.mu.Lock()
	defer s.unlock()
	for _, p := range principals {
		delete(s.allowlist.principals, p)
		s.enrolledNamedLocked(p)
	}
	for _, u := range s.users.All() {
		if u.Account() && !s.admittedLocked(u) {
			s.signOutLocked(u)
		}
	}
}

// Principals lists who is on the list, sorted.
func (a *Allowlist) Principals() []Principal {
	s := a.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.SortedFunc(maps.Keys(s.allowlist.principals), func(x, y Principal) int {
		return cmp.Or(cmp.Compare(x.kind, y.kind), cmp.Compare(x.value, y.value))
	})
}

// guestsOfferedLocked reports whether the server's own checks let guests
// sign in: it offers them (Config.DisableGuests), and no extension
// restricts sign-in.
func (s *Server) guestsOfferedLocked() bool {
	return !s.config.DisableGuests && s.allowlist == nil
}

// guestsAllowedLocked reports whether guests may sign in: the server
// offers them, and the access policy lists them (Access.SignUpSchemes).
func (s *Server) guestsAllowedLocked() bool {
	return s.guestsOfferedLocked() && s.listsLocked(SchemeGuest)
}

// guestRefusalLocked is the tier of someone who signs in as a guest
// (Access.SignUp), or why they may not: unsupported where the server frame
// offers no guests (§3.2), in the words of the policy's refusal, if any.
func (s *Server) guestRefusalLocked() (*tierState, *Error) {
	none := &Error{Code: CodeUnsupported, Message: "This server has no guests; sign in with an account"}
	if !s.guestsOfferedLocked() {
		return nil, none
	}
	tier, err := s.admitNewLocked(Newcomer{Scheme: SchemeGuest}, CodeUnsupported)
	switch {
	case !s.listsLocked(SchemeGuest):
		return nil, cmp.Or(err, none)
	case err == nil && tier != s.access.guest:
		s.logger.Error("apron: refused a guest the access policy gave another tier than its guest tier", "tier", tier.Tier.Name())
		return nil, &Error{Code: CodeUnsupported, Message: "You may not sign in to this server"}
	}
	return tier, err
}

// admittedLocked reports whether the account may sign in: always, unless
// sign-in is restricted, and then when the list names it. A user an
// principal owns, an extension's bot or a link's remote user, always may,
// as the operator added the extension, and a remote user is acted as only
// by its link; a guest
// never may on a restricted server. An account the list admits the access
// policy may still refuse (Access.SignIn).
func (s *Server) admittedLocked(u *userState) bool {
	if !s.listAdmitsLocked(u) {
		return false
	}
	_, err := s.signInTierLocked(u)
	return err == nil
}

// listAdmitsLocked reports whether the allowlist lets the account sign in
// (admittedLocked).
func (s *Server) listAdmitsLocked(u *userState) bool {
	switch {
	case s.allowlist == nil, u.Owned():
		return true
	case !u.Account():
		return false
	case u.Enrolled != nil && u.Enrolled.Admitted:
		return true
	}
	return s.listedLocked(u)
}

// admittedWithLocked reports whether an account, a guest's included, may
// sign in once it has the identity id too (listAdmitsWithLocked), and a
// guest's sign-up, which makes an account, is one the access policy admits
// (guestSignUpLocked).
func (s *Server) admittedWithLocked(u *userState, id authn.Identity) bool {
	if !s.listAdmitsWithLocked(u, id) {
		return false
	}
	if u.Account() {
		return true
	}
	_, err := s.guestSignUpLocked(u, id)
	return err == nil
}

// listAdmitsWithLocked reports whether the allowlist lets an account, a
// guest's included, sign in once it has the identity id too: the list
// names it, or the identity.
func (s *Server) listAdmitsWithLocked(u *userState, id authn.Identity) bool {
	switch {
	case s.allowlist == nil, u.Owned(), u.Enrolled != nil && u.Enrolled.Admitted:
		return true
	}
	return s.allowlist.principals[principalOf(id)] || s.listedLocked(u)
}

// guestSignUpLocked is the tier of the account that a guest's sign-up
// with the identity id makes, or the access policy's refusal of it
// (Access.SignUp).
func (s *Server) guestSignUpLocked(guest *userState, id authn.Identity) (*tierState, *Error) {
	tier, err := s.admitNewLocked(s.newcomerLocked(id, guest), CodeDenied)
	if err == nil && id.Scheme == SchemeWebAuthn && !s.listsLocked(SchemeWebAuthn) {
		// A passkey names nobody for the policy to judge: it makes an
		// account only where the policy lists passkeys.
		return nil, &Error{Code: CodeDenied, Message: "Present an invitation to make an account with this passkey"}
	}
	return tier, err
}

// listedLocked reports whether the list names an account, by its user_id or
// an identity.
func (s *Server) listedLocked(u *userState) bool {
	allowed := s.allowlist.principals
	if allowed[UserID(u.id)] {
		return true
	}
	for scheme, subject := range u.Identities {
		if allowed[principalOf(authn.Identity{Scheme: scheme, Subject: subject})] {
			return true
		}
	}
	return false
}

// admitLocked refuses a sign-in to an account the list does not name, or
// that the access policy refuses, with the policy's reason; one it admits
// signs in with the tier it gives (signInLocked).
func (s *Server) admitLocked(u *userState) *Error {
	if !s.listAdmitsLocked(u) {
		return notAdmitted()
	}
	return s.signInLocked(u)
}

// signInLocked asks the access policy whether the account u may sign in
// (Access.SignIn), and stores the tier it gives, if any (setTierLocked),
// else returns its refusal.
func (s *Server) signInLocked(u *userState) *Error {
	if s.access.policy == nil {
		return nil
	}
	tier, err := s.signInTierLocked(u)
	if err != nil {
		return err
	}
	if tier != nil {
		s.setTierLocked(u, tier)
	}
	return nil
}

// signUpLocked is the server's sign-up policy (authn.SignUp), which the
// schemes consult (authn.Request.SignUp), and the server frame's signup
// follows (serverParams): open where the server's own checks let anyone
// sign in as a guest (guestsOfferedLocked), since an account of an
// identity that names nobody, such as a passkey's, then lets in nobody a
// guest could not be, and where the access policy lists passkeys
// (Access.SignUpSchemes). Whether an identity that names someone may make
// an account is newAccountLocked's.
func (s *Server) signUpLocked() authn.SignUp {
	return authn.SignUp{Open: s.guestsOfferedLocked() && s.listsLocked(SchemeWebAuthn)}
}

// passkeyRefusal is why a passkey of someone's own makes no account where
// sign-up is not open (authn.SignUp.Refusal): the access policy's refusal
// of it, where it lists no passkeys, as a closed lobby says why; else ""
// for the scheme's own words. It takes the server's lock, so a request
// asks it only as its scheme refuses (authRequestLocked).
func (s *Server) passkeyRefusal() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.listsLocked(SchemeWebAuthn) {
		return ""
	}
	if _, err := s.admitNewLocked(Newcomer{Scheme: SchemeWebAuthn}, CodeDenied); err != nil {
		return err.Message
	}
	return ""
}

// admitsNewLocked reports whether a new account may be made for an
// identity (newAccountRefusalLocked).
func (s *Server) admitsNewLocked(id authn.Identity) bool {
	_, err := s.newAccountRefusalLocked(id)
	return err == nil
}

// newAccountRefusalLocked is the tier of a new account for an identity
// that someone signs up with, or why it may not be made: the list does not
// name the identity, or the access policy refuses it (Access.SignUp).
func (s *Server) newAccountRefusalLocked(id authn.Identity) (*tierState, *Error) {
	tier, err := s.admitNewLocked(s.newcomerLocked(id, nil), CodeDenied)
	if err == nil && s.allowlist != nil && !s.allowlist.principals[principalOf(id)] {
		err = notAdmitted()
	}
	return tier, err
}

// startSignIn starts sign-in once the extensions are started, and every
// scheme is added: it checks that someone can sign in, hands the schemes
// their records, and signs out the accounts that a restricted sign-in does
// not admit, as when an entry was taken off the list while the server was
// down: the list is the one the extensions made during Init.
func (s *Server) startSignIn() error {
	s.mu.Lock()
	defer s.unlock()
	if err := s.restoreSchemesLocked(); err != nil {
		return fmt.Errorf("restoring the stored state: %w", err)
	}
	if err := s.checkDefaultRoomsLocked(); err != nil {
		return err
	}
	if err := s.readSignUpSchemesLocked(); err != nil {
		return err
	}
	s.access.offered = s.offeredLocked()
	if len(s.schemes) == 0 && !s.guestsOfferedLocked() {
		return errors.New("nobody can sign in: without guests, the server needs a sign-in scheme, such as passkeys, email sign-in, or an extension's external sign-in")
	}
	if len(s.schemes) == 0 && !s.guestsAllowedLocked() {
		// The access policy lists no guests now, as it may later
		// (AccessCore.SignUpSchemesChanged).
		s.logger.Warn("apron: nobody can sign in until the access policy lists guests: the server has no sign-in scheme, such as passkeys, email sign-in, or an extension's external sign-in")
	}
	if s.allowlist != nil || s.access.policy != nil {
		// Each account the list refuses now is signed out, and each the
		// policy refuses held out (holdOutLocked); each other takes the
		// tier the policy gives it now, as when the policy changed while
		// the server was down (admitLocked).
		for _, u := range s.users.All() {
			switch {
			case !u.Account():
			case !s.listAdmitsLocked(u):
				s.signOutLocked(u)
			case s.signInLocked(u) != nil:
				s.holdOutLocked(u)
			}
		}
	}
	if s.access.policy != nil {
		s.warnUndeclaredLocked()
	}
	// Each account starts in its default room (View), as the extensions
	// may have made it.
	s.rejoinDefaultRoomsLocked()
	return nil
}

func notAdmitted() *Error {
	return &Error{Code: CodeDenied, Message: "This account may not sign in to this server"}
}

// connectionClosing refuses a request on a connection that is being
// closed, which its account may no longer use.
func connectionClosing() *Error {
	return &Error{Code: CodeDenied, Message: "This connection is closing"}
}

// signOutLocked signs an account out everywhere: its connections close,
// and its session tokens, device tokens, and push registrations, which
// would go on delivering its messages, are forgotten, as are the apps it
// allowed (consents.go), and its writes that have not finished end
// (endWritesLocked).
func (s *Server) signOutLocked(u *userState) {
	s.holdOutLocked(u)
	for key, session := range s.sessions.All() {
		if session.User == u {
			s.sessions.Delete(key)
		}
	}
	for key, device := range s.devices.All() {
		if device.User == u {
			s.devices.Delete(key)
		}
	}
}

// holdOutLocked signs out an account the access policy refuses as the
// server starts (Access.SignIn) but for its session and device tokens:
// its connections close, its service tokens, push registrations, and the
// apps it allowed are forgotten, and its writes end, while a token it
// kept is refused in the policy's words, such as that it waits to be let
// in, and signs it in again once the policy lets it.
func (s *Server) holdOutLocked(u *userState) {
	s.mustHoldLock()
	s.endWritesLocked(u, nil)
	s.forgetConsentsLocked(u)
	s.revokeServicesOfLocked(u)
	for c := range u.clients {
		c.closeWithError(&Error{Code: CodeDenied, Message: "This account may no longer sign in to this server"})
	}
	for _, registration := range s.pushes.Of(u.id) {
		s.removePushLocked(registration)
	}
}
