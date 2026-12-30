// Package aprondtest tests an extension of package aprond as people use it:
// it serves a server with the extension in a test, and connects to it as
// clients do, as a guest, with an account, with roles, or not signed in
// yet, so that a test reads as what people do:
//
//	func TestWeather(t *testing.T) {
//		server := aprondtest.Serve(t, aprond.DefaultConfig(), &weather.Extension{})
//		ada := server.Guest("Ada")
//		notices, err := ada.Command("general", "/weather Lisbon")
//		if err != nil || len(notices) != 1 || !strings.Contains(notices[0], "Lisbon") {
//			t.Fatalf("/weather = %q, %v", notices, err)
//		}
//		if _, err := ada.Post("general", "@weather rain again?", aprond.Mention("weather")); err != nil {
//			t.Fatal(err)
//		}
//		reply := ada.Message(func(m apron.Message) bool { return m.From.UserID == "weather" })
//		...
//	}
//
// A Server is served over HTTP by a test server: the extensions' routes
// are at its URL, and its WebSocket endpoint at WebSocketURL, which
// aprontest.Dial and conformance.Config.URL take too. A Client is a
// WebSocket connection to it, an aprontest.Client (Client.Conn), whose
// methods wait at most ten seconds, fail the test when the connection
// fails, and return the server's error replies as *aprond.Error, such as
// error/denied for a request an extension refused. Call them from the
// test's goroutine, as t.Fatal is.
//
// The methods take and return aprond's types where package aprond has one
// for what they carry, as an extension sees it: the post options of
// aprond.Session.Post (aprond.Mention, aprond.ReplyTo, aprond.Markdown,
// aprond.WithExt), and aprond.Error. The rest are package apron's, as
// extensions see them too and a client receives them: a message snapshot
// (apron.Message, as aprond.DecodeMessage reads it), the server frame
// (apron.ServerInfo), and the result of auth (apron.AuthResult).
//
// # Members with roles
//
// Server.Member signs in an account that holds server roles, such as
// aprond.RoleModerator or an extension's own, as an invitation with those
// roles makes one (aprond.InvitationOptions), so that a test of what only
// some people may do needs no Config.Roles and no extension of its own.
//
// # Followers
//
// An extension's followers of the log (aprond.Registrar.OnEvent,
// OnEventFrom, and Follow) handle each event on a goroutine of their own,
// after the request that logged it was answered: a test that posts, then
// asks the extension about the post, such as a search index, first calls
// Server.Settle, which waits until every follower has handled every event
// logged so far, and those logged meanwhile, rather than polling or
// sleeping.
//
// # External sign-in
//
// An App is an app on the person's device signing in with the server's
// external sign-in (§4.12), which an extension offers
// (aprond.Registrar.ExternalSignIn): it opens the server's sign-in page, its
// browser follows the redirects to the extension's identity provider, such
// as a fake one the test serves, and back, presses the page's buttons, and
// redeems the code it returns with on a connection of its own.
//
// What a test does not do as a client, it does in process with the Server's
// methods, such as Invitations and Shutdown.
package aprondtest

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/internal/testhook"
)

// timeout bounds each wait of a Server's or a Client's methods.
const timeout = 10 * time.Second

// Server is a server under test, which Serve starts: an aprond.Server, and
// the test HTTP server that serves it.
type Server struct {
	*aprond.Server
	// URL is the base URL of the server's HTTP routes, the extensions'
	// included, such as http://127.0.0.1:41234.
	URL string

	t    testing.TB
	mail *Mailbox
	// extension is the name WithExt writes under for its clients.
	extension string
}

// Serve opens a server with config's extensions and then extensions, with
// its state in config.Store, or in memory when it is nil, and serves it on
// a test HTTP server at a loopback address. Both are shut down when the
// test ends, after its clients are closed. It fails the test when the
// server does not open, such as when an extension's Init fails.
//
// A config whose Extensions is the zero Set, as aprond.DefaultConfig's is,
// runs extensions alone, as ext.Minimal() would with them added (package
// aprond/ext), so that a test sees what its own extensions do: set
// config.Extensions to ext.Defaults() to run aprond's defaults too.
func Serve(t testing.TB, config aprond.Config, extensions ...aprond.Extension) *Server {
	t.Helper()
	if reflect.ValueOf(config.Extensions).IsZero() {
		config.Extensions = aprond.NewSet()
	}
	config.Extensions = config.Extensions.Add(extensions...)
	app, err := aprond.Open(config)
	if err != nil {
		t.Fatalf("aprondtest: opening the server: %v", err)
	}
	httpServer := httptest.NewServer(app.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := app.Shutdown(ctx); err != nil {
			t.Errorf("aprondtest: shutting the server down: %v", err)
		}
		httpServer.Close()
	})
	s := &Server{Server: app, URL: httpServer.URL, t: t}
	s.mail, _ = config.EmailSender.(*Mailbox)
	if all := config.Extensions.Extensions(); len(all) > 0 {
		s.extension = all[0].Name()
	}
	if len(extensions) > 0 {
		s.extension = extensions[0].Name()
	}
	return s
}

// WebSocketURL is the address of the server's WebSocket endpoint, such as
// ws://127.0.0.1:41234/ws, for aprontest.Dial, or conformance.Config.URL,
// which checks the server and its extensions against the protocol's core.
func (s *Server) WebSocketURL() string {
	return "ws" + strings.TrimPrefix(s.URL, "http") + "/ws"
}

// Dial connects a client that has not signed in, which Client.ServerInfo gives
// the server frame of, and which is closed when the test ends.
func (s *Server) Dial() *Client {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), timeout)
	defer cancel()
	conn, err := aprontest.Dial(ctx, s.WebSocketURL())
	if err != nil {
		s.t.Fatalf("aprondtest: connecting: %v", err)
	}
	s.t.Cleanup(func() { _ = conn.Close() })
	return &Client{Conn: conn, Extension: s.extension, t: s.t}
}

// SignIn connects a client and signs it in with the params of an auth
// request (§3.2), such as {"scheme": "token", "token": ...}, or fails the
// test.
func (s *Server) SignIn(params any) *Client {
	s.t.Helper()
	c := s.Dial()
	if err := c.signIn(params); err != nil {
		s.t.Fatalf("aprondtest: signing in with %v: %v", params, err)
	}
	return c
}

// Guest connects a client and signs it in as a guest who asked for name,
// or fails the test, as on a server with Config.DisableGuests.
func (s *Server) Guest(name string) *Client {
	s.t.Helper()
	c := s.Dial()
	if err := c.SignInAsGuest(name); err != nil {
		s.t.Fatalf("aprondtest: signing in as the guest %s: %v", name, err)
	}
	return c
}

// Account connects a client and signs it in with email (§4.11), as the
// account of address, which it makes if there is none, with the code the
// server sends to Config.EmailSender, which is a *Mailbox; or fails the
// test, as when the server does not let address sign in.
func (s *Server) Account(address string) *Client {
	s.t.Helper()
	if s.mail == nil {
		s.t.Fatal("aprondtest: Account needs a *aprondtest.Mailbox as Config.EmailSender")
	}
	c := s.Dial()
	if err := c.AskForCode(address); err != nil {
		s.t.Fatalf("aprondtest: asking for a code for %s: %v", address, err)
	}
	code := s.mail.Code(address, timeout)
	if code == "" {
		s.t.Fatalf("aprondtest: no code was mailed to %s", address)
	}
	if err := c.SignInWithCode(code); err != nil {
		s.t.Fatalf("aprondtest: signing in as %s: %v", address, err)
	}
	return c
}

// Member makes an account with the user_id userID, also its name, that
// holds roles, and connects a client signed in to it, or fails the test,
// as when userID is taken. The account is made in process, as an
// invitation with these roles makes one (aprond.InvitationOptions): it is a
// member of the default room, holds roles until RevokeEnrollment, and the
// invitation admits it to a server whose sign-in an extension restricts.
// Its identity is the email address userID@aprondtest.invalid, with which
// Account signs it in again, on a server with a Mailbox. Its Token signs
// it in from any origin.
func (s *Server) Member(userID string, roles ...string) *Client {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), timeout)
	defer cancel()
	options := aprond.InvitationOptions{Name: userID, UserID: userID, Roles: roles}
	made, token, err := testhook.Member(s.Server, ctx, options, userID+"@aprondtest.invalid")
	if err == nil && made != userID {
		err = errors.New("the user_id is taken; the account is " + made)
	}
	if err != nil {
		s.t.Fatalf("aprondtest: making the member %s: %v", userID, err)
	}
	c := s.Dial()
	if err := c.SignInWithToken(token); err != nil {
		s.t.Fatalf("aprondtest: signing in as the member %s: %v", userID, err)
	}
	return c
}

// RetainHistory runs history retention now (aprond.Config.HistoryRecords,
// HistoryMaxAge), as the server does as it starts and once a minute, until
// nothing more is due; then Settle waits for the extensions' OnHistory
// calls it makes due.
func (s *Server) RetainHistory() {
	testhook.Retain(s.Server)
}

// Settle waits until each of the extensions' followers of the log
// (aprond.Registrar.OnEvent, OnEventFrom, Follow, and FollowBy, each of
// its partitions) has handled every event logged before Settle returns:
// those logged as it is called, and those logged meanwhile, such as a
// bot's reply that a follower posted as it handled an event, until the
// log is quiet; and for the calls due of their OnHistory
// (aprond.Registrar.OnHistory). It fails the test when they do not within
// ten seconds, as while a follower, or any partition of a FollowBy,
// retries an event that fails, or that it asked to be handed again later
// (aprond.RetryEventAfter). What a follower does on a goroutine of its own (aprond.Host.Go),
// such as a reply that it streams, Settle does not wait for: wait for its
// message with Client.Message.
func (s *Server) Settle() {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), timeout)
	defer cancel()
	if err := testhook.Settle(s.Server, ctx); err != nil {
		s.t.Fatalf("aprondtest: the followers did not settle: %v", err)
	}
}
