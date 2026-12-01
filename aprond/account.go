package aprond

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/internal/authn"
)

// Account management (capability ext:account): an account lists its
// credentials, such as passkeys, names them, removes one it lost, signs
// out its other sessions, and grants, lists, and revokes the links it
// lets act as it (link.go). Removing a credential and signing out others need
// a recent reauthentication on the asking connection (reauthWindow): a
// passkey login as the same account, which a stolen session token cannot
// make. An account always keeps one identity to sign in with. The changes
// that revoke are stored before their result (fenceLocked).

const (
	// accountExt is the capability, and the prefix of the methods.
	accountExt = "account"
	// reauthWindow is how recent a connection's reauthentication must be
	// for the changes that need one.
	reauthWindow = 5 * time.Minute
)

// verification is a connection's latest proof of its account with a
// credential, such as a passkey login, which counts as a reauthentication
// for reauthWindow.
type verification struct {
	user       string
	credential string
	at         time.Time
}

// credentialKey names a credential across schemes: scheme:id.
func credentialKey(scheme, id string) string {
	if id == "" {
		return ""
	}
	return scheme + ":" + id
}

// provedLocked notes the credential a proof that signed the connection in,
// or added to its account, was made with: the connection's session token
// remembers it, so removing the credential ends that session. With reauth,
// the proof counts as a reauthentication of the connection's account: a
// sign-in with a credential the account already had, or the account's
// first credential of its scheme, as when an account is made. A credential
// added beside others never counts, or a stolen session token could add
// its own passkey and pass as the owner.
func (s *Server) provedLocked(c *client, scheme authn.Scheme, proof authn.Proof, now time.Time, reauth bool) {
	key := credentialKey(scheme.Name(), proof.Credential)
	if key == "" || c.user == nil {
		return
	}
	c.credential = key
	if reauth {
		c.verified = verification{user: c.user.id, credential: key, at: now}
	}
	if session, ok := s.sessions.Get(c.token); ok && session.User == c.user {
		session.Credential = key
		s.sessions.Put(c.token, session)
	}
}

// sessionKeyLocked is the key of the session token the connection signed
// in or resumed with, zero when it signed in otherwise, as with a device or
// service token.
func (c *client) sessionKeyLocked() [32]byte {
	if session, ok := c.server.sessions.Get(c.token); ok && session.User == c.user {
		return c.token
	}
	return [32]byte{}
}

// reauthenticatedLocked refuses a change that needs the connection to have
// proven its account with a credential recently.
func (s *Server) reauthenticatedLocked(c *client) *Error {
	v := c.verified
	if v.user == c.user.id && time.Since(v.at) < reauthWindow {
		return nil
	}
	return &Error{
		Code:    CodeDenied,
		Message: "Sign in again with a passkey on this connection, then try again",
		Data:    map[string]any{"reauthenticate": true},
	}
}

// Credential is one of an account's credentials, such as a passkey.
type Credential struct {
	// Scheme is the sign-in scheme it proves, such as "webauthn", and ID
	// names it within the account's identity of that scheme.
	Scheme, ID string
	// Name is what its owner calls it, if anything.
	Name              string
	Created, LastUsed time.Time
}

// credentialsLocked lists u's credentials, by scheme then creation.
func (s *Server) credentialsLocked(u *userState) []Credential {
	var list []Credential
	for _, scheme := range slices.Sorted(maps.Keys(u.Identities)) {
		manager, ok := s.schemeLocked(scheme).(authn.Credentials)
		if !ok {
			continue
		}
		for _, c := range manager.Credentials(u.Identities[scheme]) {
			list = append(list, Credential{Scheme: scheme, ID: c.ID, Name: c.Name, Created: c.Created, LastUsed: c.LastUsed})
		}
	}
	slices.SortStableFunc(list, func(a, b Credential) int {
		return cmp.Or(cmp.Compare(a.Scheme, b.Scheme), a.Created.Compare(b.Created))
	})
	return list
}

// removeCredentialLocked removes one of u's credentials. It refuses to
// remove the last way u signs in: the identity a last credential proves
// goes with it, and an account keeps at least one identity. The sessions
// made with the credential end, and the connections signed in with it
// close, except except, which closes after its result.
func (s *Server) removeCredentialLocked(u *userState, scheme, id string, except *client) *Error {
	manager, ok := s.schemeLocked(scheme).(authn.Credentials)
	subject := u.Identities[scheme]
	if !ok || subject == "" {
		return invalidParams("This account has no %s credentials", scheme)
	}
	credentials := manager.Credentials(subject)
	if !slices.ContainsFunc(credentials, func(c authn.Credential) bool { return c.ID == id }) {
		return invalidParams("Unknown credential %q", id)
	}
	if len(credentials) == 1 && len(u.Identities) == 1 {
		return lastCredential
	}
	record, err := manager.RemoveCredential(subject, id)
	if err != nil {
		return s.authError(err)
	}
	if record == nil {
		// The identity proves nothing more, and leaves the account.
		s.users.DeleteIdentity(u, scheme)
		s.setGrantLocked(u, scheme, nil)
		// Roles that Config.Roles granted the identity go with it.
		if before := u.views(); s.grantRolesLocked(u) {
			s.rolesChangedLocked(u, nil, before)
		}
	} else {
		s.users.SetRecord(u, scheme, record)
	}
	key := credentialKey(scheme, id)
	ended := make(map[[32]byte]bool)
	for token, session := range s.sessions.All() {
		if session.User == u && session.Credential == key {
			s.sessions.Delete(token)
			ended[token] = true
		}
	}
	for _, registration := range s.pushes.Of(u.id) {
		if ended[registration.Session] {
			s.removePushLocked(registration)
		}
	}
	for c := range u.clients {
		if c.credential != key {
			continue
		}
		if c == except {
			// Its result goes first.
			continue
		}
		c.closeWithError(&Error{Code: CodeDenied, Message: "The passkey this connection signed in with was removed"})
	}
	if s.allowlist != nil && !s.admittedLocked(u) {
		// The identity was what the allowlist named.
		s.signOutLocked(u)
	}
	return nil
}

// signOutOthersLocked ends every session, device token, and service token
// of u's but the one keep signed in with, removes the push registrations
// they made, closes u's other connections, and forgets the apps u allowed,
// which then ask again (consents.go).
func (s *Server) signOutOthersLocked(u *userState, keep *client) {
	s.forgetConsentsLocked(u)
	var session, device, service [32]byte
	if keep != nil {
		session, device, service = keep.sessionKeyLocked(), keep.device, keep.service
	}
	for c := range u.clients {
		if c != keep {
			c.closeWithError(&Error{Code: CodeDenied, Message: "This account signed out its other sessions"})
		}
	}
	for key, s2 := range s.sessions.All() {
		if s2.User == u && (session == [32]byte{} || key != session) {
			s.sessions.Delete(key)
		}
	}
	for key, d := range s.devices.All() {
		if d.User == u && (device == [32]byte{} || key != device) {
			s.devices.Delete(key)
		}
	}
	for _, registration := range s.pushes.Of(u.id) {
		kept := (session != [32]byte{} && registration.Session == session) ||
			(device != [32]byte{} && registration.Device == device && registration.Session == [32]byte{}) ||
			(service != [32]byte{} && registration.Service == service)
		if !kept {
			s.removePushLocked(registration)
		}
	}
	for key, t := range s.services.All() {
		if t.User == u && (service == [32]byte{} || key != service) {
			s.revokeServiceLocked(key, "This account signed out its other sessions")
		}
	}
}

// accountOps are the account's methods (ext:account), which read their
// params and reply as the server.Server's methods do.
func accountOps(ops map[string]operation) {
	ops[accountExt+".credentials"] = (*Server).listCredentials
	ops[accountExt+".credential_rename"] = (*Server).renameCredential
	ops[accountExt+".credential_remove"] = (*Server).removeCredential
	ops[accountExt+".sign_out"] = (*Server).signOut
	ops[accountExt+".delegate"] = (*Server).delegate
	ops[accountExt+".delegations"] = (*Server).listDelegations
	ops[accountExt+".delegation_revoke"] = (*Server).revokeDelegation
}

// accountLocked refuses the account methods to a guest, and to a
// connection that may not manage its account: a restricted service
// token's, or a principal's acting as it by delegation, as a remote user
// or a person who granted a link (delegation.manages).
func accountLocked(c *client) *Error {
	if c.restrictedService() {
		return serviceRefusal()
	}
	if !c.delegation.manages() {
		return delegateRefusal()
	}
	if !c.user.Account() {
		return &Error{Code: CodeDenied, Message: "Sign in with an account to manage it"}
	}
	return nil
}

// credentialsResult is the result of account.credentials: the account's
// credentials, and until when, in Unix milliseconds, the connection's
// latest reauthentication counts, if it still does.
type credentialsResult struct {
	Credentials          []credentialEntry `json:"credentials"`
	ReauthenticatedUntil int64             `json:"reauthenticated_until,omitzero"`
}

// credentialEntry is one credential in a credentialsResult: its times in
// Unix milliseconds, and current when the connection signed in with it.
type credentialEntry struct {
	Created  int64  `json:"created,omitzero"`
	Current  bool   `json:"current,omitzero"`
	ID       string `json:"id"`
	LastUsed int64  `json:"last_used,omitzero"`
	Name     string `json:"name,omitzero"`
	Scheme   string `json:"scheme"`
}

func (s *Server) listCredentials(c *client, r *server.Request, reply server.Reply[any]) *Error {
	s.mu.Lock()
	defer s.unlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	result := credentialsResult{Credentials: []credentialEntry{}}
	for _, credential := range s.credentialsLocked(c.user) {
		entry := credentialEntry{Scheme: credential.Scheme, ID: credential.ID, Name: credential.Name}
		if !credential.Created.IsZero() {
			entry.Created = credential.Created.UnixMilli()
		}
		if !credential.LastUsed.IsZero() {
			entry.LastUsed = credential.LastUsed.UnixMilli()
		}
		entry.Current = c.credential == credentialKey(credential.Scheme, credential.ID)
		result.Credentials = append(result.Credentials, entry)
	}
	if v := c.verified; v.user == c.user.id && time.Since(v.at) < reauthWindow {
		result.ReauthenticatedUntil = v.at.Add(reauthWindow).UnixMilli()
	}
	_ = reply.Send(result)
	return nil
}

// credentialParams parses a credential's scheme, webauthn by default, and
// id.
func credentialParams(r *server.Request) (string, string, *Error) {
	d := r.Decoder()
	scheme := d.String("scheme", optional)
	id := d.String("id", required)
	if d.Err() == nil && id == "" {
		d.Fail(invalidParams("id must be a non-empty string"))
	}
	return cmp.Or(scheme, "webauthn"), id, paramError(d.Err())
}

// renameCredential names one of the account's credentials, and answers {}
// once it has.
func (s *Server) renameCredential(c *client, r *server.Request, reply server.Reply[any]) *Error {
	scheme, id, err := credentialParams(r)
	if err != nil {
		return err
	}
	name, err := parseString(r.Fields(), "name", required)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	s.mu.Lock()
	defer s.unlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	u := c.user
	manager, ok := s.schemeLocked(scheme).(authn.Credentials)
	if !ok || u.Identities[scheme] == "" {
		return invalidParams("This account has no %s credentials", scheme)
	}
	record, schemeErr := manager.RenameCredential(u.Identities[scheme], id, name)
	if schemeErr != nil {
		return s.authError(schemeErr)
	}
	s.users.SetRecord(u, scheme, record)
	return nil
}

// removeCredential removes one of the account's credentials
// (removeCredentialLocked), and answers {} once that is stored, before it
// closes the connection, if it signed in with it.
func (s *Server) removeCredential(c *client, r *server.Request, reply server.Reply[any]) *Error {
	scheme, id, err := credentialParams(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	if err := s.reauthenticatedLocked(c); err != nil {
		return err
	}
	if err := s.removeCredentialLocked(c.user, scheme, id, c); err != nil {
		return err
	}
	c.fenceLocked()
	_ = reply.Send(apron.OK{})
	if c.credential == credentialKey(scheme, id) {
		c.closeWithError(&Error{Code: CodeDenied, Message: "The passkey this connection signed in with was removed"})
	}
	return nil
}

// signOut forgets the session, device, or service token the connection
// signed in with, and the push registrations it made, and closes it, or, with
// `others`, ends every other session and device token of the account and
// closes its other connections, which needs a recent reauthentication.
func (s *Server) signOut(c *client, r *server.Request, reply server.Reply[any]) *Error {
	d := r.Decoder()
	others := d.Bool("others", optional)
	if err := paramError(d.Err()); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	if others {
		if err := s.reauthenticatedLocked(c); err != nil {
			return err
		}
		s.signOutOthersLocked(c.user, c)
		c.fenceLocked()
		_ = reply.Send(apron.OK{})
		return nil
	}
	// What the connection signed in with signs in no more, nor wakes it.
	session, device, service := c.sessionKeyLocked(), c.device, c.service
	for _, registration := range s.pushes.Of(c.user.id) {
		if (session != [32]byte{} && registration.Session == session) || (device != [32]byte{} && registration.Device == device) {
			s.removePushLocked(registration)
		}
	}
	switch {
	case session != [32]byte{}:
		s.sessions.Delete(session)
	case device != [32]byte{}:
		s.devices.Delete(device)
	case service != [32]byte{}:
		s.revokeServiceLocked(service, "Signed out")
	}
	c.fenceLocked()
	_ = reply.Send(apron.OK{})
	c.closeWithError(&Error{Code: CodeDenied, Message: "Signed out"})
	return nil
}

// Credentials lists an account's credentials, such as its passkeys.
func (s *Server) Credentials(userID string) []Credential {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u := s.users.Get(userID)
	if u == nil {
		return nil
	}
	return s.credentialsLocked(u)
}

// Credentials lists an account's credentials; see Server.Credentials.
func (h *Host) Credentials(userID string) []Credential { return h.s.Credentials(userID) }

// lastCredential refuses to remove an account's last way to sign in.
var lastCredential = &Error{Code: CodeDenied, Message: "This is the account's last way to sign in; add another before removing it"}

// ErrLastCredential is returned by RemoveCredential for the credential an
// account last signs in with.
var ErrLastCredential = errors.New("apron: this is the account's last way to sign in")

// RemoveCredential removes one of an account's credentials, such as a lost
// passkey, and returns once that is stored: it signs in no more, the
// sessions it made end, and the connections signed in with it close. The
// account, its messages, and its other credentials stay. It refuses the
// account's last way to sign in (ErrLastCredential). Unlike the
// account.credential_remove method, it needs no reauthentication: the
// program or extension that calls it decides who may.
func (s *Server) RemoveCredential(ctx context.Context, userID, scheme, id string) error {
	s.mu.Lock()
	u := s.users.Get(userID)
	if u == nil {
		s.unlock()
		return errors.New("apron: no such user")
	}
	if err := s.removeCredentialLocked(u, scheme, id, nil); err != nil {
		s.unlock()
		if err == lastCredential {
			return ErrLastCredential
		}
		return err
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// RemoveCredential removes an account's credential; see
// Server.RemoveCredential.
func (h *Host) RemoveCredential(ctx context.Context, userID, scheme, id string) error {
	return h.s.RemoveCredential(ctx, userID, scheme, id)
}

// SignOut signs an account out everywhere, and returns once that is
// stored: its connections close, and its session tokens, device tokens,
// push registrations, and writes that had not finished end. It may sign in
// again.
func (s *Server) SignOut(ctx context.Context, userID string) error {
	s.mu.Lock()
	if u := s.users.Get(userID); u != nil {
		s.signOutLocked(u)
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// SignOut signs an account out everywhere; see Server.SignOut.
func (h *Host) SignOut(ctx context.Context, userID string) error { return h.s.SignOut(ctx, userID) }
