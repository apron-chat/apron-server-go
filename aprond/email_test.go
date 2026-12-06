package aprond

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/apron-chat/apron-server-go/apron"
	apronclient "github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond/internal/proposals"
	"github.com/apron-chat/apron-server-go/internal/auth/email"
	"github.com/apron-chat/apron-server-go/internal/authn"
	"github.com/apron-chat/apron-server-go/store"
	"github.com/coder/websocket"
)

// testMailbox is an EmailSender that keeps what it is asked to send.
type testMailbox chan SignInEmail

func (m testMailbox) SendSignInCode(_ context.Context, message SignInEmail) error {
	select {
	case m <- message:
	default: // A test that does not read its mail drops it.
	}
	return nil
}

// receive returns the next message sent to the mailbox.
func (m testMailbox) receive(t *testing.T) SignInEmail {
	t.Helper()
	select {
	case message := <-m:
		return message
	case <-time.After(time.Second):
		t.Fatal("no email was sent")
		return SignInEmail{}
	}
}

func emailTestServer(t *testing.T, configure func(*Config)) (*Server, testMailbox, *httptest.Server) {
	t.Helper()
	mailbox := make(testMailbox, 16)
	config := DefaultConfig()
	config.EmailSender = mailbox
	config.EmailLinkURL = "https://chat.example/login#ignored"
	if configure != nil {
		configure(&config)
	}
	app, httpServer := newTestServer(t, config)
	return app, mailbox, httpServer
}

// propose proposes an email sign-in or addition on c, which must be answered
// with {} (§4.11).
func propose(t *testing.T, c *testClient, email string) {
	t.Helper()
	if result := c.result(t, "auth", c.nextID("propose"), map[string]any{"scheme": "email", "email": email}); len(result) != 0 {
		t.Fatalf("proposal result: %#v", result)
	}
}

// approve approves a proposal on c with token and returns the notifications
// before the result, then the result.
func approve(t *testing.T, c *testClient, token string, extra map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	params := map[string]any{"scheme": "email", "token": token}
	maps.Copy(params, extra)
	return c.request(t, "auth", c.nextID("approve"), params)
}

// signInByEmail approves a sign-in and returns the notifications before the
// result, then the result, which must carry you and a token.
func signInByEmail(t *testing.T, c *testClient, token string, extra map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	before, result := approve(t, c, token, extra)
	if _, ok := result["token"].(string); !ok {
		t.Fatalf("sign-in result without a token: %#v", result)
	}
	c.userID = result["you"].(map[string]any)["user_id"].(string)
	return before, result
}

// linkFragment is the form-encoded fragment of an email's link.
func linkFragment(t *testing.T, message SignInEmail) url.Values {
	t.Helper()
	_, fragment, _ := strings.Cut(message.Link, "#")
	values, err := url.ParseQuery(fragment)
	if err != nil {
		t.Fatalf("link fragment %q: %v", message.Link, err)
	}
	return values
}

// linkToken is the token in an email's link.
func linkToken(t *testing.T, message SignInEmail) string {
	t.Helper()
	token := linkFragment(t, message).Get("token")
	if token == "" {
		t.Fatalf("no link token in %q", message.Link)
	}
	return token
}

// pendingCode is the code of the proposal pending on a connection of
// userID, which may not have been sent.
func pendingCode(t *testing.T, app *Server, userID string) string {
	t.Helper()
	app.mu.Lock()
	defer app.mu.Unlock()
	for c := range app.clients {
		if c.user != nil && c.user.id == userID && c.proposal != nil {
			return c.proposal.Code
		}
	}
	t.Fatalf("no proposal pending for %s", userID)
	return ""
}

// ageSends moves an address's sends back by d, as if time had passed.
func ageSends(app *Server, address string, d time.Duration) {
	emailSchemeOf(app).AgeSends(address, d)
}

// emailSchemeOf is the server's email sign-in.
func emailSchemeOf(app *Server) *email.Scheme {
	app.mu.RLock()
	defer app.mu.RUnlock()
	return app.schemeLocked(email.Name).(*email.Scheme)
}

// accountWithEmail is the account an address proves, if any.
func accountWithEmail(app *Server, address string) *userState {
	return app.users.ByIdentity(authn.Identity{Scheme: email.Name, Subject: address})
}

// dialFrom connects as a client at ip, for a server that reads
// X-Forwarded-For, and returns the connection.
func dialFrom(t *testing.T, httpServer *httptest.Server, ip string) *testClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL(httpServer), &websocket.DialOptions{HTTPHeader: http.Header{"X-Forwarded-For": {"203.0.113.9, " + ip}}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c := &testClient{ws: ws}
	t.Cleanup(func() { _ = ws.Close(websocket.StatusNormalClosure, "test finished") })
	c.read(t)
	return c
}

func TestEmailSignIn(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) { config.PublicURL = "https://chat.example/app/" })
	proposer, frame := dialRaw(t, httpServer)
	params := frame["params"].(map[string]any)
	if !reflect.DeepEqual(params["auth"], []any{"email", "token", "guest"}) || !reflect.DeepEqual(params["signup"], []any{"email", "guest"}) {
		t.Fatalf("auth schemes: %#v, signup %#v", params["auth"], params["signup"])
	}

	// A proposal authenticates nothing, so on a connection not signed in the
	// requests behind it are still denied; the address is normalized.
	state := "q8Rz/+&=é"
	proposer.write(t, map[string]any{"method": "auth", "id": "propose", "params": map[string]any{"scheme": "email", "email": " Ada@Example.com ", "state": state}})
	proposer.write(t, map[string]any{"method": "room_list", "id": "list", "params": map[string]any{}})
	if reply := proposer.read(t); reply["id"] != "propose" || len(reply["result"].(map[string]any)) != 0 {
		t.Fatalf("proposal reply: %#v", reply)
	}
	if reply := proposer.read(t); reply["id"] != "list" || reply["error"].(map[string]any)["code"] != float64(CodeDenied) {
		t.Fatalf("request behind a proposal: %#v", reply)
	}
	message := mailbox.receive(t)
	if message.To != "ada@example.com" || message.Add || len(message.Code) != 6 || strings.Trim(message.Code, "0123456789") != "" {
		t.Fatalf("sent: %#v", message)
	}
	// The link is built from the configured page, with an unguessable token,
	// the proposal's state unchanged, and this server's WebSocket URL in its
	// fragment, and no address (§4.11.2).
	link := linkToken(t, message)
	want := "https://chat.example/login#token=" + link + "&state=" + url.QueryEscape(state) + "&server=wss://chat.example/app/ws"
	if message.Link != want || len(link) < 26 || strings.Contains(message.Link, "ada") || linkFragment(t, message).Get("state") != state {
		t.Fatalf("link %q, want %q", message.Link, want)
	}
	if !strings.Contains(message.Text(), message.Code) || !strings.Contains(message.Text(), message.Link) {
		t.Fatalf("text: %q", message.Text())
	}
	// The email gives the server's address, the link's server, with the
	// code, and says to type it only in an app connected there (§4.11.2).
	if message.Server != "wss://chat.example/app/ws" || linkFragment(t, message).Get("server") != message.Server {
		t.Fatalf("server %q, link %q", message.Server, message.Link)
	}
	if text := message.Text(); !strings.Contains(text, "Your sign-in code for wss://chat.example/app/ws is "+message.Code+".") ||
		!strings.Contains(text, "Type it only in an app that is connected to wss://chat.example/app/ws.") {
		t.Fatalf("text: %q", text)
	}
	// Another proposal for the address so soon is retry_after.
	proposer.expectError(t, "auth", "again", map[string]any{"scheme": "email", "email": "ada@example.com"}, CodeRetryAfter)
	proposer.expectError(t, "auth", "invalid", map[string]any{"scheme": "email", "email": "Ada <ada@example.com>"}, CodeInvalidParams)
	proposer.expectError(t, "auth", "missing", map[string]any{"scheme": "email"}, CodeInvalidParams)
	// state is a string of at most 256 bytes.
	proposer.expectError(t, "auth", "long-state", map[string]any{"scheme": "email", "email": "bob@example.com", "state": strings.Repeat("s", 256+1)}, CodeTooLarge)
	proposer.expectError(t, "auth", "state-type", map[string]any{"scheme": "email", "email": "bob@example.com", "state": 7}, CodeInvalidParams)

	// The code works only on the proposing connection; the link token on
	// any connection not signed in, which it signs in: a new account, which
	// joins general, after the result (§3.2).
	reader, _ := dialRaw(t, httpServer)
	reader.expectError(t, "auth", "code-elsewhere", map[string]any{"scheme": "email", "token": message.Code}, CodeDenied)
	reader.expectError(t, "auth", "wrong", map[string]any{"scheme": "email", "token": "wrong"}, CodeDenied)
	before, result := signInByEmail(t, reader, link, map[string]any{"name": "Ada", "user_id": "ada"})
	if you := result["you"].(map[string]any); you["user_id"] != "ada" || you["name"] != "Ada" {
		t.Fatalf("new account: %#v", result)
	}
	if len(before) != 0 {
		t.Fatalf("frames before the sign-in result: %#v", before)
	}
	expectJoinedDefault(t, reader, "ada")
	// The proposal is consumed: neither token works again.
	third, _ := dialRaw(t, httpServer)
	third.expectError(t, "auth", "reuse", map[string]any{"scheme": "email", "token": link}, CodeDenied)
	proposer.expectError(t, "auth", "code-after", map[string]any{"scheme": "email", "token": message.Code}, CodeDenied)
	// The bearer token resumes the account on later connections.
	resumed := third.result(t, "auth", "resume", map[string]any{"scheme": "token", "token": result["token"]})
	if resumed["you"].(map[string]any)["user_id"] != "ada" || resumed["token"] != result["token"] {
		t.Fatalf("token resume: %#v", resumed)
	}
	// Signing in again with the code, on the proposing connection, finds
	// the same account.
	ageSends(app, "ada@example.com", time.Minute)
	fourth, _ := dialRaw(t, httpServer)
	propose(t, fourth, "ada@example.com")
	if _, again := signInByEmail(t, fourth, mailbox.receive(t).Code, map[string]any{"user_id": "other"}); again["you"].(map[string]any)["user_id"] != "ada" {
		t.Fatalf("second sign-in: %#v", again)
	}
}

// A proposal is answered with the same {} and nothing else whether or not
// the address has an account.
func TestEmailProposalsDoNotRevealAccounts(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, nil)
	c, _ := dialRaw(t, httpServer)
	propose(t, c, "ada@example.com")
	signInByEmail(t, c, mailbox.receive(t).Code, nil)
	ageSends(app, "ada@example.com", time.Minute)
	var replies [][]map[string]any
	for _, email := range []string{"ada@example.com", "nobody@example.com"} {
		asker, _ := dialRaw(t, httpServer)
		before, result := asker.request(t, "auth", "propose", map[string]any{"scheme": "email", "email": email})
		asker.expectQuiet(t)
		replies = append(replies, append(before, result))
		mailbox.receive(t)
	}
	if !reflect.DeepEqual(replies[0], replies[1]) || len(replies[0]) != 1 || len(replies[0][0]) != 0 {
		t.Fatalf("replies differ: %#v", replies)
	}
}

// A proposal, or a denied approval, changes no authentication, so on a
// connection signed in the requests behind it run as before (§3.2).
func TestEmailRequestsLeaveAuthenticationAlone(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, nil)
	c := dialTestClient(t, httpServer)
	for _, params := range []map[string]any{
		{"scheme": "email", "email": "ada@example.com"},
		{"scheme": "email", "token": "000000"},
	} {
		auth, list := c.nextID("auth"), c.nextID("list")
		c.write(t, map[string]any{"method": "auth", "id": auth, "params": params})
		c.write(t, map[string]any{"method": "room_list", "id": list, "params": map[string]any{"filter": "joined"}})
		c.read(t) // the auth reply
		reply := c.read(t)
		if reply["id"] != list || reply["result"] == nil {
			t.Fatalf("request behind %#v: %#v", params, reply)
		}
	}
	mailbox.receive(t)
	if you := c.result(t, "me", "me", map[string]any{})["you"].(map[string]any); you["user_id"] != c.userID {
		t.Fatalf("identity changed: %#v", you)
	}
}

// On a signed-in connection a proposal is to add the address to that
// account, by a code only that connection can present, or a link only a
// connection signed in to that account can present. A sign-in link
// presented by someone signed in is denied, so an attacker's link cannot
// join the attacker's address to their account, nor can an attacker's
// addition link join a victim's address to the attacker's, and an address
// is never taken from another account.
func TestEmailAdditions(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.WebAuthn = testWebAuthn(t)
		config.Roles = map[string][]string{"admin": {"victim@example.com"}}
	})
	victim, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	guestAuth(t, victim)
	victim.drain(t)
	diary, _ := saveRoom(t, victim, "diary", map[string]any{"title": "Diary", "private": true})
	secret, _ := save(t, victim, "secret", map[string]any{"room_id": diary, "body": map[string]any{"text": "my secret"}})

	// The attacker's sign-in link, presented by the signed-in victim, is
	// denied and changes nothing; it still signs its own proposer in, to an
	// account of its own.
	attacker, _ := dialRaw(t, httpServer)
	propose(t, attacker, "mallory@evil.example")
	link := linkToken(t, mailbox.receive(t))
	victim.expectError(t, "auth", "link", map[string]any{"scheme": "email", "token": link}, CodeDenied)
	later, _ := dialRaw(t, httpServer)
	_, result := signInByEmail(t, later, link, nil)
	if result["you"].(map[string]any)["user_id"] == victim.userID {
		t.Fatalf("the attacker became the victim: %#v", result)
	}
	expectJoinedDefault(t, later, result["you"].(map[string]any)["user_id"].(string))
	later.expectError(t, "history", "diary", map[string]any{"room_id": diary}, CodeInvalidParams)
	victim.drain(t)

	// Nor can an account take another account's address: nothing is sent,
	// and the pending code is denied.
	ageSends(app, "mallory@evil.example", time.Hour)
	propose(t, victim, "mallory@evil.example")
	approveOwned := pendingCode(t, app, victim.userID)
	victim.expectError(t, "auth", "owned", map[string]any{"scheme": "email", "token": approveOwned}, CodeDenied)
	app.mu.RLock()
	owner := app.users.ByIdentity(authn.Identity{Scheme: "email", Subject: "mallory@evil.example"})
	identities := slices.Collect(maps.Keys(owner.Identities))
	app.mu.RUnlock()
	if owner.id != result["you"].(map[string]any)["user_id"] || !slices.Equal(identities, []string{"email"}) {
		t.Fatalf("owner %s with %v, want %v with its address alone", owner.id, identities, result["you"])
	}

	// The victim proposes adding their own address.
	propose(t, victim, "victim@example.com")
	message := mailbox.receive(t)
	if !message.Add || message.Link == "" || !strings.Contains(message.Text(), "add this address") || !strings.Contains(message.Text(), message.Link) {
		t.Fatalf("addition email: %#v", message)
	}
	if text := message.Text(); message.Server != wsURL(httpServer) || !strings.Contains(text, "account on "+message.Server+" is "+message.Code+".") ||
		!strings.Contains(text, "Type it only in an app that is connected to "+message.Server+".") {
		t.Fatalf("addition email without the server's address: %q", text)
	}
	// Someone else's proposal for the address does not touch it, the code
	// works on no other connection, and the link on no connection of
	// another account or none (§4.11.3), which leaves the proposal.
	ageSends(app, "victim@example.com", time.Minute)
	other, _ := dialRaw(t, httpServer)
	propose(t, other, "victim@example.com")
	mailbox.receive(t)
	other.expectError(t, "auth", "elsewhere", map[string]any{"scheme": "email", "token": message.Code}, CodeDenied)
	other.expectError(t, "auth", "link-not-signed-in", map[string]any{"scheme": "email", "token": linkToken(t, message)}, CodeDenied)
	stranger := dialTestClient(t, httpServer)
	stranger.expectError(t, "auth", "link-other-account", map[string]any{"scheme": "email", "token": linkToken(t, message)}, CodeDenied)
	victim.drain(t)
	// Approving adds the address to the guest, which becomes an account
	// keeping its messages, with the roles its address was granted: it
	// replies with the account as you (§4.11.3), with its new roles.
	before, result := approve(t, victim, message.Code, nil)
	if len(before) != 0 || result["you"] == nil || result["token"] != nil {
		t.Fatalf("approving an addition: %#v after %#v", result, before)
	}
	if you := result["you"].(map[string]any); !reflect.DeepEqual(you["roles"], []any{"admin"}) {
		t.Fatalf("profile after the addition: %#v", you)
	}
	save(t, victim, "edit", map[string]any{"message_id": secret, "room_id": diary, "body": map[string]any{"text": "still mine"}})
	// An account holds one address.
	propose(t, victim, "second@example.com")
	victim.expectError(t, "auth", "second", map[string]any{"scheme": "email", "token": pendingCode(t, app, victim.userID)}, CodeDenied)

	// A passkey registration on the signed-in account adds the passkey to
	// it (§4.10), and signs in to it later.
	authenticator := newTestAuthenticator(t)
	options := passkeyResult(t, passkeyCall(t, victim, "register-begin", "register", "begin", nil))
	registered := passkeyResult(t, passkeyCall(t, victim, "register-finish", "register", "finish", map[string]any{"credential": authenticator.registration(t, options, testPasskeyOrigin)}))
	if registered["you"].(map[string]any)["user_id"] != victim.userID {
		t.Fatalf("passkey registration: %#v", registered)
	}
	login, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	begin := passkeyResult(t, passkeyCall(t, login, "login-begin", "login", "begin", nil))
	loggedIn := passkeyResult(t, passkeyCall(t, login, "login-finish", "login", "finish", map[string]any{"credential": authenticator.assertion(t, begin, testPasskeyOrigin, "localhost", 0x05)}))
	if loggedIn["you"].(map[string]any)["user_id"] != victim.userID {
		t.Fatalf("passkey login: %#v", loggedIn)
	}
	// The address signs in on a connection not signed in.
	ageSends(app, "victim@example.com", time.Hour)
	fresh, _ := dialRaw(t, httpServer)
	propose(t, fresh, "victim@example.com")
	if _, again := signInByEmail(t, fresh, mailbox.receive(t).Code, nil); again["you"].(map[string]any)["user_id"] != victim.userID {
		t.Fatalf("sign-in with the account's address: %#v", again)
	}
}

// A guest's sign-up becomes the account in place, keeping the guest's
// user_id, whichever user_id its proposal or its approval asks for, which
// the server reads, never the scheme (newAccountLocked).
func TestGuestSignUpKeepsItsUserID(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, nil)
	guest, _ := dialRaw(t, httpServer)
	guestAuth(t, guest)
	guest.drain(t)
	if result := guest.result(t, "auth", guest.nextID("propose"), map[string]any{"scheme": "email", "email": "ada@example.com", "user_id": "ada"}); len(result) != 0 {
		t.Fatalf("proposal result: %#v", result)
	}
	_, result := approve(t, guest, mailbox.receive(t).Code, map[string]any{"user_id": "lovelace"})
	if you := result["you"].(map[string]any); you["user_id"] != guest.userID {
		t.Fatalf("a guest's sign-up made %#v, want the guest %s", you, guest.userID)
	}
}

// A proposal's name and user_id apply only when its own connection
// approves it: a link opened on another connection is the address's owner
// reading the email, whose new account the proposer must not name.
func TestEmailProposalsNameOnlyTheirOwnApprovals(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, nil)
	squatter, _ := dialRaw(t, httpServer)
	if result := squatter.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "victim@example.com", "user_id": "squatted", "name": "Squatter"}); len(result) != 0 {
		t.Fatalf("proposal result: %#v", result)
	}
	victim, _ := dialRaw(t, httpServer)
	_, result := signInByEmail(t, victim, linkToken(t, mailbox.receive(t)), nil)
	if you := result["you"].(map[string]any); you["user_id"] == "squatted" || you["name"] == "Squatter" || !strings.HasPrefix(you["user_id"].(string), accountIDPrefix) {
		t.Fatalf("the proposer named the victim's account: %#v", you)
	}

	// On the proposing connection, the proposal's own values apply.
	proposer, _ := dialRaw(t, httpServer)
	if result := proposer.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "carol@example.com", "user_id": "carol", "name": "Carol"}); len(result) != 0 {
		t.Fatalf("proposal result: %#v", result)
	}
	_, result = signInByEmail(t, proposer, mailbox.receive(t).Code, nil)
	if you := result["you"].(map[string]any); you["user_id"] != "carol" || you["name"] != "Carol" {
		t.Fatalf("the proposal's own values: %#v", you)
	}
}

// A connection's pending proposal is dropped when its identity changes, so
// an addition proposed by one account cannot be approved by another, nor a
// sign-in link used once its connection signed in some other way.
func TestEmailProposalsEndWithTheirIdentity(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) { config.WebAuthn = testWebAuthn(t) })
	other, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	token, _ := registerTestPasskey(t, other, newTestAuthenticator(t))["token"].(string)
	if token == "" {
		t.Fatal("no token for the second account")
	}
	c, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	registerTestPasskey(t, c, newTestAuthenticator(t))
	c.drain(t)
	propose(t, c, "first@example.com")
	code := mailbox.receive(t).Code
	resumed := c.result(t, "auth", "switch", map[string]any{"scheme": "token", "token": token})
	if resumed["you"].(map[string]any)["user_id"] != other.userID {
		t.Fatalf("switching accounts: %#v", resumed)
	}
	c.expectError(t, "auth", "after-switch", map[string]any{"scheme": "email", "token": code}, CodeDenied)
	app.mu.RLock()
	added := accountWithEmail(app, "first@example.com")
	app.mu.RUnlock()
	if added != nil {
		t.Fatalf("the address was added to %s", added.id)
	}

	// A sign-in proposal ends when its connection signs in as a guest.
	fresh, _ := dialRaw(t, httpServer)
	propose(t, fresh, "fresh@example.com")
	link := linkToken(t, mailbox.receive(t))
	guestAuth(t, fresh)
	reader, _ := dialRaw(t, httpServer)
	reader.expectError(t, "auth", "stale-link", map[string]any{"scheme": "email", "token": link}, CodeDenied)
}

// A passkey account adds an address by its link on another connection
// signed in to it.
func TestEmailAddsToAPasskeyAccount(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) { config.WebAuthn = testWebAuthn(t) })
	owner, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	registered := registerTestPasskey(t, owner, newTestAuthenticator(t))
	ownerID := registered["you"].(map[string]any)["user_id"]
	owner.drain(t)
	propose(t, owner, "owner@example.com")
	tab, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	tab.result(t, "auth", "resume", map[string]any{"scheme": "token", "token": registered["token"]})
	tab.drain(t)
	if _, result := approve(t, tab, linkToken(t, mailbox.receive(t)), nil); result["you"].(map[string]any)["user_id"] != ownerID || len(result) != 1 {
		t.Fatalf("adding an address to a passkey account: %#v", result)
	}
	app.mu.RLock()
	defer app.mu.RUnlock()
	if owner := accountWithEmail(app, "owner@example.com"); owner == nil || owner.id != ownerID {
		t.Fatal("the address was not added")
	}
}

func TestEmailProposalsExpireAndAreInvalidated(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, nil)
	c, _ := dialRaw(t, httpServer)
	propose(t, c, "ada@example.com")
	first := mailbox.receive(t)
	// A newer proposal replaces the older one, its link included.
	propose(t, c, "bob@example.com")
	second := mailbox.receive(t)
	if first.Code != second.Code {
		c.expectError(t, "auth", "old", map[string]any{"scheme": "email", "token": first.Code}, CodeDenied)
	}
	c.expectError(t, "auth", "old-link", map[string]any{"scheme": "email", "token": linkToken(t, first)}, CodeDenied)
	// A few wrong tokens invalidate it.
	for range proposals.MaxAttempts - 2 {
		c.expectError(t, "auth", c.nextID("wrong"), map[string]any{"scheme": "email", "token": "wrong"}, CodeDenied)
	}
	c.expectError(t, "auth", "last-wrong", map[string]any{"scheme": "email", "token": "nope"}, CodeDenied)
	c.expectError(t, "auth", "invalidated", map[string]any{"scheme": "email", "token": second.Code}, CodeDenied)
	// An expired proposal is denied.
	propose(t, c, "carol@example.com")
	expired := mailbox.receive(t)
	app.mu.Lock()
	for client := range app.clients {
		if client.proposal != nil {
			client.proposal.Expires = time.Now().Add(-time.Second)
		}
	}
	app.mu.Unlock()
	c.expectError(t, "auth", "expired", map[string]any{"scheme": "email", "token": expired.Code}, CodeDenied)
	// A connection may propose only a few times.
	for i := range proposalsPerConnection - 3 {
		propose(t, c, fmt.Sprintf("user%d@example.com", i))
		mailbox.receive(t)
	}
	c.expectError(t, "auth", "flood", map[string]any{"scheme": "email", "email": "flood@example.com"}, CodeRetryAfter)
	// A valid token is kept when the rest of the request is invalid.
	other, _ := dialRaw(t, httpServer)
	propose(t, other, "dave@example.com")
	code := mailbox.receive(t).Code
	other.expectError(t, "auth", "bad-name", map[string]any{"scheme": "email", "token": code, "name": 7}, CodeInvalidParams)
	signInByEmail(t, other, code, nil)
	// A sign-in code on a connection signed in is denied.
	signedIn := dialTestClient(t, httpServer)
	fresh, _ := dialRaw(t, httpServer)
	propose(t, fresh, "erin@example.com")
	signedIn.expectError(t, "auth", "signed-in", map[string]any{"scheme": "email", "token": linkToken(t, mailbox.receive(t))}, CodeDenied)
	// Email sign-in is not offered without a sender, and external sign-in
	// not at all, neither to begin nor to redeem.
	fresh.expectError(t, "auth", "external", map[string]any{"scheme": "external", "token": linkToken(t, second)}, CodeUnsupported)
	_, plain := newTestServer(t, DefaultConfig())
	guest, _ := dialRaw(t, plain)
	guest.expectError(t, "auth", "email", map[string]any{"scheme": "email", "email": "ada@example.com"}, CodeUnsupported)
	guest.expectError(t, "auth", "token", map[string]any{"scheme": "token", "token": "x"}, CodeUnsupported)
	guest.expectError(t, "auth", "external", map[string]any{"scheme": "external"}, CodeUnsupported)
	// A scheme not offered is unsupported before its user_id is read.
	for _, scheme := range []string{"email", "token", "webauthn", "external"} {
		guest.expectError(t, "auth", "bad-id-"+scheme, map[string]any{"scheme": scheme, "user_id": ""}, CodeUnsupported)
	}
	fresh.expectError(t, "auth", "bad-id-offered", map[string]any{"scheme": "email", "email": "frank@example.com", "user_id": ""}, CodeInvalidParams)
	fresh.expectError(t, "auth", "bad-id-token", map[string]any{"scheme": "token", "token": "x", "user_id": ""}, CodeInvalidParams)
}

// A disconnect does not cancel a proposal: its link still signs in
// elsewhere, until the proposal expires (§4.11.1).
func TestEmailProposalsOutliveTheirConnection(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, nil)
	c, _ := dialRaw(t, httpServer)
	propose(t, c, "ada@example.com")
	ada := mailbox.receive(t)
	propose(t, dialTestClient(t, httpServer), "bob@example.com")
	bob := mailbox.receive(t)
	_ = c.ws.Close(websocket.StatusNormalClosure, "gone")
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		app.mu.RLock()
		open := len(app.clients)
		app.mu.RUnlock()
		if open == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections still open", open)
		}
	}
	reader, _ := dialRaw(t, httpServer)
	if _, result := signInByEmail(t, reader, linkToken(t, ada), nil); result["you"] == nil {
		t.Fatalf("sign-in after the proposer left: %#v", result)
	}
	// An expired link is denied.
	app.mu.Lock()
	for _, p := range app.proposals.Links() {
		p.Expires = time.Now().Add(-time.Second)
	}
	app.mu.Unlock()
	late := dialTestClient(t, httpServer)
	late.expectError(t, "auth", "expired-link", map[string]any{"scheme": "email", "token": linkToken(t, bob)}, CodeDenied)
}

// A proposal kept after its connection closes keeps neither the closed
// connection nor, for an addition, the retired guest that proposed it.
func TestEmailProposalsKeepNoClosedConnection(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, nil)
	signIn, _ := dialRaw(t, httpServer)
	propose(t, signIn, "ada@example.com")
	mailbox.receive(t)
	guest := dialTestClient(t, httpServer)
	propose(t, guest, "bob@example.com")
	mailbox.receive(t)
	var clients []weak.Pointer[client]
	var user weak.Pointer[userState]
	app.mu.RLock()
	for c := range app.clients {
		clients = append(clients, weak.Make(c))
		if c.user != nil {
			user = weak.Make(c.user)
		}
	}
	app.mu.RUnlock()
	_ = signIn.ws.Close(websocket.StatusNormalClosure, "gone")
	_ = guest.ws.Close(websocket.StatusNormalClosure, "gone")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		runtime.GC()
		kept := user.Value() != nil
		for _, c := range clients {
			kept = kept || c.Value() != nil
		}
		if !kept {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a closed connection or its retired guest is still kept")
		}
	}
	app.mu.RLock()
	links := len(app.proposals.Links())
	app.mu.RUnlock()
	if links != 2 {
		t.Fatalf("%d proposals kept, want 2", links)
	}
}

// Failed attempts count against the proposal a link token names, whichever
// connection makes them, and a few cancel it (§4.11.1).
func TestEmailFailedAttemptsCountFromAnyConnection(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, nil)
	c, _ := dialRaw(t, httpServer)
	propose(t, c, "ada@example.com")
	message := mailbox.receive(t)
	link := linkToken(t, message)
	wrong := link[:proposals.HandleBytes] + strings.Repeat("A", len(link)-proposals.HandleBytes)
	for i := range proposals.MaxAttempts - 1 {
		guesser, _ := dialRaw(t, httpServer)
		guesser.expectError(t, "auth", fmt.Sprintf("guess-%d", i), map[string]any{"scheme": "email", "token": wrong}, CodeDenied)
	}
	// One more attempt, a wrong code on its own connection, cancels it.
	c.expectError(t, "auth", "last", map[string]any{"scheme": "email", "token": "wrong"}, CodeDenied)
	reader, _ := dialRaw(t, httpServer)
	reader.expectError(t, "auth", "cancelled", map[string]any{"scheme": "email", "token": link}, CodeDenied)
	c.expectError(t, "auth", "cancelled-code", map[string]any{"scheme": "email", "token": message.Code}, CodeDenied)
}

// A code works on another connection with its proposal's state, as when the
// proposer's connection dropped before the user typed it: under either
// scheme, never without the state or with another, and wrong codes with the
// state count against the proposal (§4.11.2, §4.11.3).
func TestEmailCodesWorkElsewhereWithTheirState(t *testing.T) {
	app, mailbox, httpServer := emailTestServer(t, nil)
	proposer, _ := dialRaw(t, httpServer)
	state := "q8Rz-state-of-the-proposer"
	proposer.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "ada@example.com", "state": state, "name": "Ada"})
	code := mailbox.receive(t).Code
	_ = proposer.ws.Close(websocket.StatusNormalClosure, "dropped")

	retry, _ := dialRaw(t, httpServer)
	retry.expectError(t, "auth", "no-state", map[string]any{"scheme": "email", "token": code}, CodeDenied)
	retry.expectError(t, "auth", "other-state", map[string]any{"scheme": "email", "token": code, "state": state + "x"}, CodeDenied)
	retry.expectError(t, "auth", "token-no-state", map[string]any{"scheme": "token", "token": code}, CodeDenied)
	retry.expectError(t, "auth", "state-type", map[string]any{"scheme": "email", "token": code, "state": 7}, CodeInvalidParams)
	// A sign-in code with its state on a signed-in connection is denied, and
	// the proposal stays.
	signedIn := dialTestClient(t, httpServer)
	signedIn.expectError(t, "auth", "signed-in", map[string]any{"scheme": "email", "token": code, "state": state}, CodeDenied)
	// Wrong codes with the state count against the proposal, whichever
	// connection sends them.
	for i := range proposals.MaxAttempts - 2 {
		guesser, _ := dialRaw(t, httpServer)
		guesser.expectError(t, "auth", fmt.Sprintf("guess-%d", i), map[string]any{"scheme": "email", "token": "000000x", "state": state}, CodeDenied)
	}
	// The proposal's name applies only on its own connection.
	_, result := signInByEmail(t, retry, code, map[string]any{"state": state})
	if you := result["you"].(map[string]any); you["name"] == "Ada" {
		t.Fatalf("sign-in elsewhere took the proposal's name: %#v", you)
	}
	// Used up.
	again, _ := dialRaw(t, httpServer)
	again.expectError(t, "auth", "reuse", map[string]any{"scheme": "email", "token": code, "state": state}, CodeDenied)

	// Under scheme token too.
	second, _ := dialRaw(t, httpServer)
	second.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "bob@example.com", "state": "bob-state"})
	code = mailbox.receive(t).Code
	elsewhere, _ := dialRaw(t, httpServer)
	elsewhere.expectError(t, "auth", "token-other-state", map[string]any{"scheme": "token", "token": code, "state": "carol-state"}, CodeDenied)
	if result := elsewhere.result(t, "auth", "token", map[string]any{"scheme": "token", "token": code, "state": "bob-state"}); result["you"] == nil || result["token"] == nil {
		t.Fatalf("sign-in by code and state with scheme token: %#v", result)
	}

	// A few wrong codes with the state cancel the proposal.
	third, _ := dialRaw(t, httpServer)
	third.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "carol@example.com", "state": "carol-state"})
	code = mailbox.receive(t).Code
	wrong := "wrong"
	for i := range proposals.MaxAttempts {
		guesser, _ := dialRaw(t, httpServer)
		guesser.expectError(t, "auth", fmt.Sprintf("cancel-%d", i), map[string]any{"scheme": "email", "token": wrong, "state": "carol-state"}, CodeDenied)
	}
	late, _ := dialRaw(t, httpServer)
	late.expectError(t, "auth", "cancelled", map[string]any{"scheme": "email", "token": code, "state": "carol-state"}, CodeDenied)
	third.expectError(t, "auth", "cancelled-own", map[string]any{"scheme": "email", "token": code}, CodeDenied)

	// An expired proposal is denied with its state, and forgotten.
	fourth, _ := dialRaw(t, httpServer)
	fourth.result(t, "auth", "propose", map[string]any{"scheme": "email", "email": "dave@example.com", "state": "dave-state"})
	code = mailbox.receive(t).Code
	app.mu.Lock()
	for _, p := range app.proposals.States() {
		p.Expires = time.Now().Add(-time.Second)
	}
	app.mu.Unlock()
	late.expectError(t, "auth", "expired", map[string]any{"scheme": "email", "token": code, "state": "dave-state"}, CodeDenied)
	app.mu.RLock()
	kept := len(app.proposals.States())
	app.mu.RUnlock()
	if kept != 0 {
		t.Fatalf("%d proposals kept by state, want 0", kept)
	}
}

// Without a public URL, an email names the WebSocket URL its proposal's
// connection reached: in its link, so a page such as link.apron.chat knows
// where to sign in, and, without a link page, beside the code (§4.11.2).
func TestEmailsNameTheServerWithoutAPublicURL(t *testing.T) {
	t.Run("link page", func(t *testing.T) {
		_, mailbox, httpServer := emailTestServer(t, func(config *Config) { config.EmailLinkURL = "https://link.apron.chat/" })
		c, _ := dialRaw(t, httpServer)
		propose(t, c, "ada@example.com")
		message := mailbox.receive(t)
		if server := linkFragment(t, message).Get("server"); server != wsURL(httpServer) || !strings.HasPrefix(message.Link, "https://link.apron.chat/#token=") {
			t.Fatalf("link %q, want server %q", message.Link, wsURL(httpServer))
		}
		if message.Server != wsURL(httpServer) || !strings.Contains(message.Text(), "Your sign-in code for "+wsURL(httpServer)) {
			t.Fatalf("server %q, text %q", message.Server, message.Text())
		}
	})
	t.Run("no link page", func(t *testing.T) {
		_, mailbox, httpServer := emailTestServer(t, func(config *Config) { config.EmailLinkURL = "" })
		c, _ := dialRaw(t, httpServer)
		propose(t, c, "ada@example.com")
		message := mailbox.receive(t)
		if message.Link != "" || message.Server != wsURL(httpServer) {
			t.Fatalf("link %q, server %q", message.Link, message.Server)
		}
		if text := message.Text(); !strings.Contains(text, "Your sign-in code for "+wsURL(httpServer)+" is "+message.Code+".") ||
			!strings.Contains(text, "Type it only in an app that is connected to "+wsURL(httpServer)+".") {
			t.Fatalf("text: %q", text)
		}
	})
}

// A link leaves `:` and `/` in server as they are (PROTOCOL.md Appendix
// A.4) and percent-encodes the rest of what form decoding would misread, so
// a client decodes the server it names either way. A message without the
// server's address, from a sender that builds its own, still gives the
// code.
func TestSignInEmailText(t *testing.T) {
	link := signInLink("https://chat.example/login#old", "t", "", "wss://chat.example/a b?x=1&y+z/ws")
	if want := "https://chat.example/login#token=t&server=wss://chat.example/a%20b%3Fx%3D1%26y%2Bz/ws"; link != want {
		t.Fatalf("link %q, want %q", link, want)
	}
	_, fragment, _ := strings.Cut(link, "#")
	if values, err := url.ParseQuery(fragment); err != nil || values.Get("server") != "wss://chat.example/a b?x=1&y+z/ws" {
		t.Fatalf("fragment %q: %v, %v", fragment, values, err)
	}
	text := SignInEmail{To: "ada@example.com", Code: "418092", Expires: time.Now().Add(10 * time.Minute)}.Text()
	if !strings.HasPrefix(text, "Your sign-in code is 418092.\n") || strings.Contains(text, "Type it only") {
		t.Fatalf("text: %q", text)
	}
}

// A link's token approves with scheme token too, as a client presents a
// link that isn't its own (§4.11.2); wrong tokens still count against the
// proposal, and a bearer token for no session is still an expired session.
func TestEmailApprovesWithTheTokenScheme(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, nil)
	proposer, _ := dialRaw(t, httpServer)
	propose(t, proposer, "ada@example.com")
	message := mailbox.receive(t)
	link := linkToken(t, message)
	reader, _ := dialRaw(t, httpServer)
	result := reader.result(t, "auth", "link", map[string]any{"scheme": "token", "token": link})
	if result["you"].(map[string]any)["user_id"] == nil || result["token"] == nil {
		t.Fatalf("sign-in by link with scheme token: %#v", result)
	}
	// Used up, under either scheme.
	again, _ := dialRaw(t, httpServer)
	again.expectError(t, "auth", "reuse", map[string]any{"scheme": "email", "token": link}, CodeDenied)

	// A code on the proposing connection approves with scheme token as well.
	second, _ := dialRaw(t, httpServer)
	propose(t, second, "bob@example.com")
	if code := second.result(t, "auth", "code", map[string]any{"scheme": "token", "token": mailbox.receive(t).Code}); code["you"] == nil {
		t.Fatalf("sign-in by code with scheme token: %#v", code)
	}

	// Wrong tokens behind a link's handle count against its proposal under scheme token too.
	third, _ := dialRaw(t, httpServer)
	propose(t, third, "carol@example.com")
	link = linkToken(t, mailbox.receive(t))
	wrong := link[:proposals.HandleBytes] + strings.Repeat("A", len(link)-proposals.HandleBytes)
	for i := range proposals.MaxAttempts {
		guesser, _ := dialRaw(t, httpServer)
		guesser.expectError(t, "auth", fmt.Sprintf("guess-%d", i), map[string]any{"scheme": "token", "token": wrong}, CodeDenied)
	}
	late, _ := dialRaw(t, httpServer)
	late.expectError(t, "auth", "cancelled", map[string]any{"scheme": "token", "token": link}, CodeDenied)

	// Any other token is no temporary token: its resume fails as before.
	stranger, _ := dialRaw(t, httpServer)
	frame := stranger.call(t, "auth", "resume", map[string]any{"scheme": "token", "token": "st_unknown"})
	if failure := frame["error"].(map[string]any); failure["message"] != "Session expired; sign in again" {
		t.Fatalf("unknown bearer token: %#v", frame)
	}
}

// Emails are limited per address and per client, refused proposals leave
// nothing behind, and a full table forgets only entries whose limits have
// lapsed. TestEmailDeliveriesAreBounded bounds the deliveries in progress.
func TestEmailSendLimits(t *testing.T) {
	app, _, httpServer := emailTestServer(t, func(config *Config) { config.ClientIPHeader = "X-Forwarded-For" })
	// At most email.MaxSendsPerWindow emails an hour to one address.
	for i := range email.MaxSendsPerWindow {
		propose(t, dialFrom(t, httpServer, fmt.Sprintf("203.0.113.%d", i)), "carol@example.com")
		ageSends(app, "carol@example.com", email.ResendInterval)
	}
	dialFrom(t, httpServer, "203.0.113.100").expectError(t, "auth", "capped", map[string]any{"scheme": "email", "email": "carol@example.com"}, CodeRetryAfter)
	// One client proposes at most email.ClientSendBurst times, across connections.
	for i := range email.ClientSendBurst {
		propose(t, dialFrom(t, httpServer, "198.51.100.200"), fmt.Sprintf("c%d@example.com", i))
	}
	flooder := dialFrom(t, httpServer, "198.51.100.200")
	flooder.expectError(t, "auth", "client-sends", map[string]any{"scheme": "email", "email": "d@example.com"}, CodeRetryAfter)
	// Refused proposals are not tracked.
	before, _ := emailSchemeOf(app).Tracked("")
	for i := range 100 {
		flooder.call(t, "auth", fmt.Sprintf("refused-%d", i), map[string]any{"scheme": "email", "email": fmt.Sprintf("junk%d@example.com", i)})
	}
	after, _ := emailSchemeOf(app).Tracked("")
	if after != before {
		t.Fatalf("refused proposals made %d entries", after-before)
	}

	// A full table forgets an address whose emails are older than the
	// window, and refuses when every entry is within it.
	emailSchemeOf(app).Fill()
	dialFrom(t, httpServer, "192.0.2.50").expectError(t, "auth", "full", map[string]any{"scheme": "email", "email": "late@example.com"}, CodeRetryAfter)
	ageSends(app, "filler0@example.com", time.Hour)
	propose(t, dialFrom(t, httpServer, "192.0.2.51"), "late@example.com")
	_, kept := emailSchemeOf(app).Tracked("filler0@example.com")
	_, keptLive := emailSchemeOf(app).Tracked("filler1@example.com")
	if kept || !keptLive {
		t.Fatalf("eviction: lapsed kept %v, live kept %v", kept, keptLive)
	}
}

// blockingMailbox holds each delivery until released.
type blockingMailbox struct{ release chan struct{} }

func (m blockingMailbox) SendSignInCode(ctx context.Context, _ SignInEmail) error {
	select {
	case <-m.release:
	case <-ctx.Done():
	}
	return nil
}

// Deliveries in progress are bounded; past the bound a proposal waits.
func TestEmailDeliveriesAreBounded(t *testing.T) {
	mailbox := blockingMailbox{release: make(chan struct{})}
	_, _, httpServer := emailTestServer(t, func(config *Config) {
		config.EmailSender = mailbox
		config.ClientIPHeader = "X-Forwarded-For"
	})
	defer close(mailbox.release)
	for i := range email.MaxConcurrentSends {
		propose(t, dialFrom(t, httpServer, fmt.Sprintf("198.51.100.%d", i)), fmt.Sprintf("q%d@example.com", i))
	}
	dialFrom(t, httpServer, "192.0.2.1").expectError(t, "auth", "busy", map[string]any{"scheme": "email", "email": "busy@example.com"}, CodeRetryAfter)
}

// Email accounts, their addresses, their tokens, and the roles granted to
// their addresses survive a restart; so does a guest that added an address,
// which signs in with it afterwards.
func TestEmailAccountsPersist(t *testing.T) {
	kept := store.NewMemory()
	mailbox := make(testMailbox, 4)
	configure := func(config *Config) {
		config.EmailSender = mailbox
		config.Roles = map[string][]string{"admin": {"Ada@example.com"}}
	}
	_, httpServer, stop := startWith(t, kept, t.TempDir(), configure)
	c, _ := dialRaw(t, httpServer)
	propose(t, c, "ada@example.com")
	_, result := signInByEmail(t, c, mailbox.receive(t).Code, nil)
	you := result["you"].(map[string]any)
	if you["user_id"] != "user_1" || !reflect.DeepEqual(you["roles"], []any{"admin"}) {
		t.Fatalf("sign-in: %#v", result)
	}
	guest := dialTestClient(t, httpServer)
	id, _ := save(t, guest, "hello", map[string]any{"body": map[string]any{"text": "hello"}})
	propose(t, guest, "bob@example.com")
	approve(t, guest, mailbox.receive(t).Code, nil)
	stop()

	_, httpServer, _ = startWith(t, kept, t.TempDir(), configure)
	c, _ = dialRaw(t, httpServer)
	resumed := c.result(t, "auth", "resume", map[string]any{"scheme": "token", "token": result["token"]})
	if resumed["you"].(map[string]any)["user_id"] != "user_1" || !reflect.DeepEqual(resumed["you"].(map[string]any)["roles"], []any{"admin"}) {
		t.Fatalf("resumed after restart: %#v", resumed)
	}
	back, _ := dialRaw(t, httpServer)
	propose(t, back, "bob@example.com")
	if _, again := signInByEmail(t, back, mailbox.receive(t).Code, nil); again["you"].(map[string]any)["user_id"] != guest.userID {
		t.Fatalf("the guest's address after restart: %#v", again)
	}
	back.drain(t)
	save(t, back, "edit", map[string]any{"message_id": id, "body": map[string]any{"text": "edited"}})
}

// The client address comes from the last entry across every line of the
// configured header, without a port, else from the connection.
func TestClientIPFromAProxyHeader(t *testing.T) {
	s := &Server{config: Config{ClientIPHeader: "X-Forwarded-For"}}
	for _, test := range []struct {
		lines []string
		want  string
	}{
		{nil, "10.0.0.1"},
		{[]string{"203.0.113.7"}, "203.0.113.7"},
		{[]string{"6.6.6.6, 203.0.113.7"}, "203.0.113.7"},
		{[]string{"6.6.6.6", "203.0.113.7"}, "203.0.113.7"},
		{[]string{"6.6.6.6", "198.51.100.1, 203.0.113.7:4711"}, "203.0.113.7"},
		{[]string{"[2001:db8::1]:4711"}, "2001:db8::1"},
		{[]string{"2001:db8::2"}, "2001:db8::2"},
		{[]string{"garbage-x"}, "10.0.0.1"},
		{[]string{"203.0.113.7, "}, "10.0.0.1"},
	} {
		r := httptest.NewRequest("GET", "/ws", nil)
		r.RemoteAddr = "10.0.0.1:5555"
		for _, line := range test.lines {
			r.Header.Add("X-Forwarded-For", line)
		}
		if got := s.clientIP(r); got != test.want {
			t.Errorf("clientIP(%q) = %q, want %q", test.lines, got, test.want)
		}
	}
	plain := &Server{}
	r := httptest.NewRequest("GET", "/ws", nil)
	r.RemoteAddr = "10.0.0.1:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := plain.clientIP(r); got != "10.0.0.1" {
		t.Errorf("without a header configured: %q", got)
	}
}

// apron/client's AuthEmail signs in with a code the server emails: a new
// address makes an account, with the user_id and name asked for, whose
// token signs in again; a wrong code is denied, and on a guest's
// connection, the address is added to its account.
func TestEmailSignInWithClient(t *testing.T) {
	_, mailbox, httpServer := emailTestServer(t, nil)
	ctx := testContext(t)
	codeFor := func(address string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			message := mailbox.receive(t)
			if message.To != address || message.Add {
				return "", fmt.Errorf("mailed %+v", message)
			}
			return message.Code, nil
		}
	}
	conn, err := apronclient.Connect(ctx, wsURL(httpServer))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	result, err := conn.AuthEmail(ctx, apron.AuthParams{Email: " Ada@Example.com", Name: "Ada", UserID: "ada", State: "q8Rz-the-state"}, codeFor("ada@example.com"))
	if err != nil || result.You.UserID != "ada" || result.You.Name != "Ada" || result.Token == "" || conn.UserID() != "ada" {
		t.Fatalf("AuthEmail = %+v, %v", result, err)
	}
	again, err := apronclient.Dial(ctx, wsURL(httpServer), apron.AuthParams{Scheme: "token", Token: result.Token})
	if err != nil || again.UserID() != "ada" {
		t.Fatalf("the token signs in as %v, %v", again, err)
	}
	again.Close()

	// A wrong code, and code's own error.
	wrong, err := apronclient.Connect(ctx, wsURL(httpServer))
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Close()
	_, err = wrong.AuthEmail(ctx, apron.AuthParams{Email: "bob@example.com"}, func(context.Context) (string, error) {
		mailbox.receive(t)
		return "000000x", nil
	})
	if e, ok := errors.AsType[*apron.Error](err); !ok || e.Code != CodeDenied || wrong.UserID() != "" {
		t.Fatalf("a wrong code: %v", err)
	}
	failed := errors.New("no mail")
	if _, err := wrong.AuthEmail(ctx, apron.AuthParams{Email: "cy@example.com"}, func(context.Context) (string, error) {
		mailbox.receive(t)
		return "", failed
	}); !errors.Is(err, failed) {
		t.Fatalf("code's error: %v", err)
	}

	// A guest adds an address to its account.
	guest, err := apronclient.Dial(ctx, wsURL(httpServer), apron.AuthParams{Scheme: "guest", Name: "Dee", UserID: "dee"})
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	added, err := guest.AuthEmail(ctx, apron.AuthParams{Email: "dee@example.com"}, func(context.Context) (string, error) {
		message := mailbox.receive(t)
		if message.To != "dee@example.com" || !message.Add {
			return "", fmt.Errorf("mailed %+v", message)
		}
		return message.Code, nil
	})
	if err != nil || added.You.UserID != "dee" || guest.UserID() != "dee" {
		t.Fatalf("an addition: %+v, %v", added, err)
	}
}
