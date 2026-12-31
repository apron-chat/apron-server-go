package aprond

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/invitations"
	"github.com/apron-chat/apron-server-go/store"
)

// invitedServer is a passkey server whose sign-in an extension restricts to
// an empty allowlist, on backing, with the extension's Host and Allowlist.
func invitedServer(t *testing.T, backing store.Store) (*Server, *httptest.Server, *Host, *Allowlist) {
	t.Helper()
	var host *Host
	var allowlist *Allowlist
	config := extensionConfig(testExtension{"closed", func(r *Registrar) error {
		host, allowlist = r.Host, r.RestrictSignIn()
		return nil
	}})
	config.WebAuthn = testWebAuthn(t)
	config.Store = backing
	app, httpServer := newTestServer(t, config)
	return app, httpServer, host, allowlist
}

// registerInvited registers a passkey on a connection that is not signed
// in, with an invitation, and returns the finish frame.
func registerInvited(t *testing.T, c *testClient, a *testAuthenticator, token string, extra map[string]any) map[string]any {
	t.Helper()
	begin := map[string]any{"invitation": token}
	maps.Copy(begin, extra)
	options := passkeyResult(t, passkeyCall(t, c, c.nextID("begin"), "register", "begin", begin))
	return passkeyCall(t, c, c.nextID("finish"), "register", "finish", map[string]any{
		"invitation": token, "credential": a.registration(t, options, testPasskeyOrigin),
	})
}

func TestAnInvitationMakesOneAccount(t *testing.T) {
	backing := store.NewMemory()
	app, httpServer, host, allowlist := invitedServer(t, backing)
	ctx := context.Background()
	invitation, err := host.Invite(ctx, InvitationOptions{
		Name: "Owner", UserID: "owner", Roles: []string{RoleAdmin}, Rooms: []string{defaultRoomID},
		Data: map[string]any{"grant": "owner"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if invitation.Token == "" || invitation.ID == "" || invitation.By != "closed" {
		t.Fatalf("invitation: %#v", invitation)
	}
	if listed := app.Invitations(); len(listed) != 1 || listed[0].Token != "" || listed[0].ID != invitation.ID {
		t.Fatalf("listed: %#v", listed)
	}

	// Without an invitation, a connection that is not signed in cannot
	// register, and a wrong token is refused.
	c, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	passkeyDenied(t, passkeyCall(t, c, "bare", "register", "begin", nil))
	passkeyDenied(t, passkeyCall(t, c, "wrong", "register", "begin", map[string]any{"invitation": "apron_invite_wrong"}))

	// A registration that fails, or is abandoned, leaves the invitation.
	abandoned, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	passkeyResult(t, passkeyCall(t, abandoned, "begin", "register", "begin", map[string]any{"invitation": invitation.Token}))
	options := passkeyResult(t, passkeyCall(t, c, "begin", "register", "begin", map[string]any{"invitation": invitation.Token}))
	bad := newTestAuthenticator(t).registration(t, options, "http://evil.example")
	passkeyDenied(t, passkeyCall(t, c, "bad", "register", "finish", map[string]any{"invitation": invitation.Token, "credential": bad}))
	if len(app.Invitations()) != 1 {
		t.Fatal("a failed registration used the invitation")
	}

	a := newTestAuthenticator(t)
	result := passkeyResult(t, registerInvited(t, c, a, invitation.Token, map[string]any{"name": "Ada"}))
	you := result["you"].(map[string]any)
	if you["user_id"] != "owner" || you["name"] != "Ada" || result["token"] == nil || !slices.Contains(asList(you["roles"]), any(RoleAdmin)) {
		t.Fatalf("invited account: %#v", result)
	}
	// The reply came after the account and the used invitation were stored.
	var storedUser, storedInvitation bool
	_ = backing.Load(context.Background(), func(e store.Entry) error {
		storedUser = storedUser || (e.Kind == entryUser && e.ID == "owner")
		storedInvitation = storedInvitation || e.Kind == invitations.EntryKind
		return nil
	})
	if !storedUser || storedInvitation {
		t.Fatalf("stored user %v, invitation %v", storedUser, storedInvitation)
	}
	enrollment, ok := host.Enrollment("owner")
	var data map[string]any
	_ = json.Unmarshal(enrollment.Data, &data)
	if !ok || !enrollment.Admitted || enrollment.Invitation != invitation.ID || enrollment.By != "closed" || data["grant"] != "owner" {
		t.Fatalf("enrollment: %#v", enrollment)
	}
	if len(app.Invitations()) != 0 {
		t.Fatal("the invitation outlived its use")
	}

	// It is used up: the abandoned registration, finished now, fails.
	passkeyDenied(t, passkeyCall(t, abandoned, "finish", "register", "finish", map[string]any{
		"invitation": invitation.Token, "credential": newTestAuthenticator(t).registration(t, map[string]any{"public_key": map[string]any{"challenge": "x", "user": map[string]any{"id": "x"}}}, testPasskeyOrigin),
	}))
	again, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	passkeyDenied(t, passkeyCall(t, again, "reuse", "register", "begin", map[string]any{"invitation": invitation.Token}))

	// The account signs in again, the allowlist naming nobody.
	login := passkeyResult(t, passkeyCall(t, again, "login", "login", "begin", nil))
	passkeyResult(t, passkeyCall(t, again, "login-end", "login", "finish", map[string]any{"credential": a.assertion(t, login, testPasskeyOrigin, "localhost", 0x05)}))

	// Disallowing it ends the invitation's admission, and signs it out.
	allowlist.Disallow(UserID("owner"))
	if enrollment, _ := host.Enrollment("owner"); enrollment.Admitted {
		t.Fatal("still admitted")
	}
	fresh, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	login = passkeyResult(t, passkeyCall(t, fresh, "login", "login", "begin", nil))
	passkeyDenied(t, passkeyCall(t, fresh, "login-end", "login", "finish", map[string]any{"credential": a.assertion(t, login, testPasskeyOrigin, "localhost", 0x05)}))
}

// inviteTokenSignUp presents an invitation's token with the token scheme
// on a new connection that is not signed in, with params, and returns the
// connection and the result, which carries the new account's own token.
// The account joins general after the result (§3.2.2), and gets the whole
// server frame first where one that is not signed in gets less (§3.1).
func inviteTokenSignUp(t *testing.T, httpServer *httptest.Server, token string, params map[string]any) (*testClient, map[string]any) {
	t.Helper()
	c, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	auth := map[string]any{"scheme": "token", "token": token}
	maps.Copy(auth, params)
	before, result := c.request(t, "auth", c.nextID("invite"), auth)
	own, _ := result["token"].(string)
	if len(before) != 0 || !strings.HasPrefix(own, "apron_device_") {
		t.Fatalf("an invite token's sign-up: %#v after %#v", result, before)
	}
	c.userID = result["you"].(map[string]any)["user_id"].(string)
	frame := c.read(t)
	if frame["method"] == "server" {
		frame = c.read(t)
	}
	checkJoinedDefault(t, frame, c.userID)
	return c, result
}

// An invitation presented with the token scheme alone makes an account on
// each use, up to its uses (PROTOCOL.md Appendix B.3), named as the sign-in
// asks, else as the invitation says. Each signs in again with the token its
// result carries, from any origin, the allowlist naming nobody; a used-up
// invitation is denied, and so is one presented on a signed-in connection.
func TestAnInviteTokenMakesAccounts(t *testing.T) {
	backing := store.NewMemory()
	app, httpServer, host, _ := invitedServer(t, backing)
	ctx := context.Background()
	if _, err := host.Invite(ctx, InvitationOptions{Uses: MaxInvitationUses + 1}); err == nil {
		t.Fatal("an invitation of too many uses")
	}
	invitation, err := host.Invite(ctx, InvitationOptions{Uses: 2, Name: "Member"})
	if err != nil {
		t.Fatal(err)
	}

	bob, result := inviteTokenSignUp(t, httpServer, invitation.Token, map[string]any{"name": "Bob", "user_id": "bob"})
	if you := result["you"].(map[string]any); you["user_id"] != "bob" || you["name"] != "Bob" || len(asList(you["roles"])) != 0 {
		t.Fatalf("the first account: %#v", you)
	}
	bobToken := result["token"].(string)
	// The reply came after the account, its token, and the use were stored.
	var storedUser bool
	var storedInvitation []byte
	_ = backing.Load(context.Background(), func(e store.Entry) error {
		storedUser = storedUser || (e.Kind == entryUser && e.ID == "bob")
		if e.Kind == invitations.EntryKind {
			storedInvitation = e.Value
		}
		return nil
	})
	if !storedUser || !strings.Contains(string(storedInvitation), `"uses":1`) {
		t.Fatalf("stored user %v, invitation %s", storedUser, storedInvitation)
	}
	if listed := app.Invitations(); len(listed) != 1 || listed[0].Uses != 1 {
		t.Fatalf("listed after a use: %#v", listed)
	}
	if enrollment, ok := host.Enrollment("bob"); !ok || !enrollment.Admitted || enrollment.Invitation != invitation.ID {
		t.Fatalf("enrollment: %#v", enrollment)
	}
	bob.expectError(t, "auth", "again", map[string]any{"scheme": "token", "token": invitation.Token}, CodeDenied)

	_, result = inviteTokenSignUp(t, httpServer, invitation.Token, nil)
	if you := result["you"].(map[string]any); !strings.HasPrefix(you["user_id"].(string), accountIDPrefix) || you["name"] != "Member" {
		t.Fatalf("the second account: %#v", you)
	}
	if len(app.Invitations()) != 0 {
		t.Fatal("the invitation outlived its last use")
	}
	used, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	expectFailure(t, used.call(t, "auth", "used", map[string]any{"scheme": "token", "token": invitation.Token})["error"].(map[string]any),
		CodeDenied, "This invite is used up, expired, or revoked; ask for a new one")

	// Its own token signs bob in again, from anywhere.
	_, again := deviceSignIn(t, httpServer, otherOrigin, bobToken)
	if again["you"].(map[string]any)["user_id"] != "bob" {
		t.Fatalf("bob again: %#v", again)
	}
}

// Invitations, with the uses they have left, the accounts they made, and
// those accounts' tokens, last across a restart, but for those that expired
// or were revoked.
func TestInvitationsLastAndExpire(t *testing.T) {
	backing := store.NewMemory()
	app, httpServer, host, _ := invitedServer(t, backing)
	ctx := context.Background()
	kept, err := app.Invite(ctx, InvitationOptions{Uses: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, made := inviteTokenSignUp(t, httpServer, kept.Token, nil)
	short, err := host.Invite(ctx, InvitationOptions{Lifetime: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	revoked, _ := host.Invite(ctx, InvitationOptions{})
	if ok, err := host.RevokeInvitation(ctx, revoked.ID); !ok || err != nil {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	restarted, httpServer, _, _ := invitedServer(t, backing)
	listed := restarted.Invitations()
	if len(listed) != 1 || listed[0].ID != kept.ID || listed[0].By != "" || listed[0].Uses != 1 {
		t.Fatalf("after a restart: %#v (short %s)", listed, short.ID)
	}
	if _, again := deviceSignIn(t, httpServer, "", made["token"].(string)); again["you"].(map[string]any)["user_id"] != made["you"].(map[string]any)["user_id"] {
		t.Fatalf("the invited account after a restart: %#v", again)
	}
	c, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	passkeyDenied(t, passkeyCall(t, c, "expired", "register", "begin", map[string]any{"invitation": short.Token}))
	passkeyResult(t, registerInvited(t, c, newTestAuthenticator(t), kept.Token, nil))
	if len(restarted.Invitations()) != 0 {
		t.Fatal("the invitation outlived its last use")
	}
}

// A reply that makes an account waits for the store: if the store fails,
// the connection closes with no result.
func TestAnInvitedAccountIsStoredBeforeItsReply(t *testing.T) {
	backing := &failingStore{Memory: store.NewMemory()}
	_, httpServer, host, _ := invitedServer(t, backing)
	invitation, err := host.Invite(context.Background(), InvitationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	options := passkeyResult(t, passkeyCall(t, c, "begin", "register", "begin", map[string]any{"invitation": invitation.Token}))
	backing.failing.Store(true)
	c.write(t, map[string]any{"method": "auth", "id": "finish", "params": map[string]any{
		"scheme": "webauthn", "action": "register", "step": "finish", "challenge_id": c.passkeyChallenge,
		"invitation": invitation.Token, "credential": newTestAuthenticator(t).registration(t, options, testPasskeyOrigin),
	}})
	frame := c.read(t)
	if frame["id"] != nil || frame["error"] == nil {
		t.Fatalf("frame after a failed store: %#v", frame)
	}
}

// /invite-code, as on apron-server-cloudflare, gives an admin or a
// moderator the server's invite code (PROTOCOL.md Appendix B.3): a token,
// and a link that any Apron app opens, that sign up to its uses, each a
// member. The next replaces it, 0 revokes it, and a replaced or revoked one
// is denied. Whoever holds either role may use it, as /welcome, a bot or a
// link's remote user the operator makes one too, on any of its connections,
// but a link acting for a person, which a code would outlast; a refusal
// says why.
func TestInviteCode(t *testing.T) {
	const remoteAdmin = "ops@hooks.example"
	var bot *Bot
	var link *Link
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Extensions = config.Extensions.Add(testExtension{"ops", func(r *Registrar) (err error) {
			if bot, err = r.Bot("opsbot", BotOptions{Name: "Ops"}); err != nil {
				return err
			}
			link, err = r.Remote(hooksAddress, generalLink)
			return err
		}})
		config.Delegation = []string{"ops"}
		config.Roles = map[string][]string{RoleAdmin: {"ada@example.com", "opsbot", remoteAdmin}, RoleModerator: {"mo@example.com"}}
	})
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	usage := "Usage: /invite-code <uses>, 0 to 50"
	for _, line := range []string{"/invite-code", "/invite-code two", "/invite-code 1 2", "/invite-code -1", "/invite-code 0050"} {
		expectFailure(t, commandError(t, admin, line), CodeInvalidParams, usage)
	}
	expectFailure(t, commandError(t, admin, "/invite-code 51"), CodeDenied, "Invites sign up at most 50 users")

	// inviteCode runs /invite-code uses on c, checks the whole notice, and
	// returns its token.
	inviteCode := func(c *testClient, uses int, users string) string {
		t.Helper()
		c.drain(t)
		text := privateReply(t, c, fmt.Sprintf("/invite-code %d", uses))
		_, block, _ := strings.Cut(text, "```\n")
		token, _, _ := strings.Cut(block, "\n```")
		listed := app.Invitations()
		if !strings.HasPrefix(token, invitations.TokenPrefix) || len(listed) != 1 || listed[0].Uses != uses {
			t.Fatalf("token %q in %q, listed %#v", token, text, listed)
		}
		want := fmt.Sprintf("This invite signs up %d new %s until %s UTC, and replaces any earlier one. Each gets their own token to sign in again with, and can add another way to sign in after.\n\n```\n%s\n```\n\n"+
			"Or send this link, which signs each of them up with any Apron app: `https://link.apron.chat/#server=%s&token=%s`\n\n"+
			"To sign up, authenticate with the token scheme and a name: `{\"method\": \"auth\", \"params\": {\"scheme\": \"token\", \"token\": \"%s\", \"name\": \"Ada\"}}`",
			uses, users, listed[0].Expires.UTC().Format("2006-01-02 15:04"), token, wsURL(httpServer), token, token)
		if text != want || listed[0].Expires.Sub(listed[0].Created) != DefaultInvitationLifetime {
			t.Fatalf("notice:\n%s\nwant:\n%s", text, want)
		}
		return token
	}
	replaced := inviteCode(admin, 2, "users")

	guest := dialTestClient(t, httpServer)
	expectFailure(t, commandError(t, guest, "/invite-code 1"), CodeDenied, "/invite-code needs one of the roles admin, moderator")
	moderator, _ := dialRaw(t, httpServer)
	propose(t, moderator, "mo@example.com")
	signInByEmail(t, moderator, mailbox.receive(t).Code, nil)
	moderator.drain(t)
	code := inviteCode(moderator, 1, "user")

	refused := func(token string) {
		t.Helper()
		c, _ := dialRaw(t, httpServer)
		expectFailure(t, c.call(t, "auth", "refused", map[string]any{"scheme": "token", "token": token})["error"].(map[string]any),
			CodeDenied, "This invite is used up, expired, or revoked; ask for a new one")
	}
	refused(replaced)
	ivy, result := inviteTokenSignUp(t, httpServer, code, map[string]any{"name": "Ivy"})
	if you := result["you"].(map[string]any); you["name"] != "Ivy" || len(asList(you["roles"])) != 0 {
		t.Fatalf("the invited account: %#v", you)
	}
	// It is an account, which may mint its own device tokens, but no
	// invite code.
	if offered := commandNames(commandList(t, ivy)); !slices.Contains(offered, "invite-device") || slices.Contains(offered, "invite-code") {
		t.Fatalf("an invited account is offered %q", offered)
	}
	refused(code)

	revoked := inviteCode(admin, 3, "users")
	admin.drain(t)
	if text := privateReply(t, admin, "/invite-code 0"); text != "The sign-up invite is revoked." || len(app.Invitations()) != 0 {
		t.Fatalf("/invite-code 0: %q, leaving %#v", text, app.Invitations())
	}
	refused(revoked)

	// A bot the operator makes an admin makes one too, on a token that may
	// manage its account or one that may not, and so does a link's remote
	// user it makes one.
	for _, manage := range []bool{true, false} {
		issued, err := bot.IssueToken(t.Context(), ServiceTokenOptions{Lifetime: time.Hour, ManageAccount: manage})
		if err != nil {
			t.Fatal(err)
		}
		agent, _ := dialRaw(t, httpServer)
		agent.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": issued.Token})
		agent.drain(t)
		if text := privateReply(t, agent, "/invite-code 1"); !strings.Contains(text, invitations.TokenPrefix) || len(app.Invitations()) != 1 {
			t.Fatalf("a bot admin's /invite-code on a token that may manage its account (%v): %q", manage, text)
		}
	}
	remote, err := link.User(t.Context(), RemoteUserKey{ID: "ops"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	revokeAll := func() {
		t.Helper()
		for _, invitation := range app.Invitations() {
			if _, err := app.RevokeInvitation(t.Context(), invitation.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	revokeAll()
	if _, err := remote.Call(t.Context(), "command", apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-code 1"}}); err != nil || remote.UserID() != remoteAdmin || len(app.Invitations()) != 1 {
		t.Fatalf("a remote admin's /invite-code: %v, listing %#v", err, app.Invitations())
	}
	// A link acting for an admin who let it makes none: the code would go
	// on signing people up once she no longer lets it.
	revokeAll()
	admin.drain(t)
	privateReply(t, admin, "/delegate "+hooksAddress)
	puppet, err := link.Actor(t.Context(), admin.userID)
	if err != nil {
		t.Fatal(err)
	}
	var e *Error
	if _, err := puppet.Call(t.Context(), "command", apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-code 1"}}); !errors.As(err, &e) ||
		e.Code != CodeDenied || e.Message != "An extension acting as this account makes no invite codes" || len(app.Invitations()) != 0 {
		t.Fatalf("a link's /invite-code as an admin: %v", err)
	}
}
