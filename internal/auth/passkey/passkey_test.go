package passkey

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/apron-chat/apron-server-go/internal/auth/oauth"
	"github.com/apron-chat/apron-server-go/internal/authn"
)

const origin = "http://localhost:5173"

// authenticator is a software authenticator with real ES256 credentials.
type authenticator struct {
	key    *ecdsa.PrivateKey
	id     []byte
	handle string
}

func b64(value []byte) string { return base64.RawURLEncoding.EncodeToString(value) }

func clientData(kind, challenge string) []byte {
	data, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return data
}

// publicKey reads the public_key of a begin's reply.
func publicKey(t *testing.T, result authn.Result) (string, map[string]any) {
	t.Helper()
	reply, ok := result.(*authn.Reply)
	if !ok {
		t.Fatalf("begin = %#v", result)
	}
	encoded, err := json.Marshal(reply.Result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.ChallengeID, decoded.PublicKey
}

func (a *authenticator) registration(t *testing.T, key map[string]any) map[string]any {
	t.Helper()
	a.handle = key["user"].(map[string]any)["id"].(string)
	point, err := a.key.PublicKey.Bytes() // 0x04, x, y
	if err != nil {
		t.Fatal(err)
	}
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: point[1:33], -3: point[33:]})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("localhost"))
	data := append(hash[:], 0x45, 0, 0, 0, 0)
	data = append(data, make([]byte, 16)...)
	data = binary.BigEndian.AppendUint16(data, uint16(len(a.id)))
	data = append(data, a.id...)
	data = append(data, cose...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": "none", "authData": data, "attStmt": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(clientData("webauthn.create", key["challenge"].(string))), "attestationObject": b64(attestation)},
	}
}

func (a *authenticator) assertion(t *testing.T, key map[string]any, counter uint32) map[string]any {
	t.Helper()
	client := clientData("webauthn.get", key["challenge"].(string))
	hash := sha256.Sum256([]byte("localhost"))
	data := append(hash[:], 0x05)
	data = binary.BigEndian.AppendUint32(data, counter)
	clientHash := sha256.Sum256(client)
	signed := sha256.Sum256(append(append([]byte{}, data...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, a.key, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"id": b64(a.id), "rawId": b64(a.id), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(client), "authenticatorData": b64(data), "signature": b64(signature), "userHandle": a.handle},
	}
}

func request(t *testing.T, state *authn.State, account *authn.Account, params map[string]any) *authn.Request {
	t.Helper()
	encoded := make(map[string]jsontext.Value, len(params))
	for name, value := range params {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		encoded[name] = raw
	}
	return &authn.Request{Params: encoded, Account: account, Origin: origin, Now: time.Now(), State: state}
}

// verifiedLogin runs a login up to the proof, which it does not commit.
func verifiedLogin(t *testing.T, s *Scheme, a *authenticator, counter uint32) *authn.SignIn {
	t.Helper()
	state := new(authn.State)
	begun, err := s.Auth(context.Background(), request(t, state, nil, map[string]any{"action": "login", "step": "begin"}))
	if err != nil {
		t.Fatal(err)
	}
	challenge, key := publicKey(t, begun)
	finished, err := s.Auth(context.Background(), request(t, state, nil, map[string]any{
		"action": "login", "step": "finish", "challenge_id": challenge, "credential": a.assertion(t, key, counter),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return finished.(*authn.SignIn)
}

// Logins are verified outside any lock, so two may be verified against the
// same counter: of those, only the first to commit signs in, and the
// counter kept never goes back.
func TestCommitKeepsTheSignCounterAdvancing(t *testing.T) {
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "Apron", RPOrigins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	s := New(w)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := &authenticator{key: key, id: []byte(rand.Text())}
	account := &authn.Account{UserID: "ada", Name: "Ada", Guest: true}
	state := new(authn.State)
	begun, err := s.Auth(context.Background(), request(t, state, account, map[string]any{"action": "register", "step": "begin"}))
	if err != nil {
		t.Fatal(err)
	}
	challenge, options := publicKey(t, begun)
	registered, err := s.Auth(context.Background(), request(t, state, account, map[string]any{
		"action": "register", "step": "finish", "challenge_id": challenge, "credential": a.registration(t, options),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registered.(*authn.Add).Commit(); err != nil {
		t.Fatal(err)
	}

	// A clone: two logins with the same counter.
	first, second := verifiedLogin(t, s, a, 1), verifiedLogin(t, s, a, 1)
	if _, err := first.Commit(); err != nil {
		t.Fatalf("first login: %v", err)
	}
	if _, err := second.Commit(); err == nil {
		t.Fatal("a second login with the same counter committed")
	}

	// Two logins committed out of order: the later counter stays.
	earlier, later := verifiedLogin(t, s, a, 2), verifiedLogin(t, s, a, 3)
	if _, err := later.Commit(); err != nil {
		t.Fatalf("later login: %v", err)
	}
	if _, err := earlier.Commit(); err == nil {
		t.Fatal("an earlier counter committed after a later one")
	}
	record, err := verifiedLogin(t, s, a, 4).Commit()
	if err != nil {
		t.Fatal(err)
	}
	var kept holder
	if err := json.Unmarshal(record, &kept); err != nil {
		t.Fatal(err)
	}
	if count := kept.Credentials[0].Authenticator.SignCount; count != 4 {
		t.Fatalf("kept counter %d, want 4", count)
	}
}

// A registration on a connection that is not signed in, without an
// invitation, makes a new account only where the server's sign-up is open,
// and not with GuestFirst; elsewhere it is refused in the words of the
// server's policy, if it has any (authn.SignUp).
func TestSignUpPolicy(t *testing.T) {
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "Apron", RPOrigins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	s := New(w)
	begin := func(policy authn.SignUp) error {
		r := request(t, new(authn.State), nil, map[string]any{"action": "register", "step": "begin"})
		r.SignUp = policy
		_, err := s.Auth(context.Background(), r)
		return err
	}
	if err := begin(authn.SignUp{Open: true}); err != nil {
		t.Fatalf("open sign-up: %v", err)
	}
	invitesOnly := func() string { return "This server is invite-only" }
	for _, test := range []struct {
		policy authn.SignUp
		want   string
	}{
		{authn.SignUp{}, "Sign in as a guest, or present an invitation, before adding a passkey"},
		{authn.SignUp{Refusal: func() string { return "" }}, "Sign in as a guest, or present an invitation, before adding a passkey"},
		{authn.SignUp{Refusal: invitesOnly}, "This server is invite-only"},
	} {
		policy, want := test.policy, test.want
		if e, ok := errors.AsType[*authn.Error](begin(policy)); !ok || e.Code != authn.CodeDenied || e.Message != want {
			t.Errorf("sign-up %+v: %v, want denied %q", policy, e, want)
		}
	}
	s.GuestFirst = true
	if err := begin(authn.SignUp{Open: true}); err == nil {
		t.Error("with GuestFirst, a registration began a new account")
	}
}

// A verified registration's credential is pending until the server commits
// it, or until it expires if the server never does: until then, a login
// with it is not of an unknown credential (registering).
func TestRegisteringUntilCommitted(t *testing.T) {
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "Apron", RPOrigins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	s := New(w)
	committed, abandoned := &webauthn.Credential{ID: []byte("committed")}, &webauthn.Credential{ID: []byte("abandoned")}
	if s.registering(committed.ID) {
		t.Fatal("a credential nobody registered is registering")
	}
	commit := s.commitCredential([]byte("handle"), committed)
	s.commitCredential([]byte("other"), abandoned)
	if !s.registering(committed.ID) || !s.registering(abandoned.ID) {
		t.Fatal("a verified registration is not registering before its commit")
	}
	if _, err := commit(); err != nil {
		t.Fatal(err)
	}
	if !s.registering(committed.ID) {
		t.Fatal("a committed credential is not known")
	}
	s.mu.Lock()
	_, stillPending := s.pending[string(committed.ID)]
	s.pending[string(abandoned.ID)] = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if stillPending || s.registering(abandoned.ID) {
		t.Fatal("a credential stays pending after its commit, or after it expired")
	}

	// One verified on the page is pending from before its code is issued,
	// and a redemption's shorter mark does not cut that short.
	paged := &webauthn.Credential{ID: []byte("paged")}
	s.markPending(paged.ID, oauth.CodeLifetime+ceremonyLifetime)
	s.commitCredential([]byte("paged"), paged)
	s.mu.Lock()
	until := s.pending[string(paged.ID)]
	s.mu.Unlock()
	if !until.After(time.Now().Add(oauth.CodeLifetime)) {
		t.Fatalf("a code's credential is pending until %v", until)
	}
}

// An addition's request is sealed: it opens the page while it lasts, as
// the account it names, and nobody can read, alter, or make one, nor use
// one another process sealed.
func TestSealedAdditions(t *testing.T) {
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "Apron", RPOrigins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	s, other := New(w), New(w)
	now := time.Now()
	a := &addition{UserID: "ada", Name: "Ada Lovelace", Requested: "Ada", Guest: true, Handle: []byte("handle"), Expires: now.Add(oauth.FlowLifetime).Unix()}
	request, err := s.sealAddition(a)
	if err != nil {
		t.Fatal(err)
	}
	if opened, ok := s.openAddition(request, now); !ok || opened.UserID != "ada" || opened.Name != "Ada Lovelace" || opened.Requested != "Ada" || !opened.Guest || string(opened.Handle) != "handle" {
		t.Fatalf("opened = %#v, %v", opened, ok)
	}
	for _, plain := range []string{"ada", "Lovelace", b64([]byte("handle"))} {
		if bytes.Contains([]byte(request), []byte(plain)) {
			t.Fatalf("request %q shows %q", request, plain)
		}
	}
	altered := []byte(request)
	altered[len(altered)/2] ^= 1
	for name, request := range map[string]string{
		"altered":   string(altered),
		"truncated": request[:len(request)-4],
		"empty":     "",
		"oversized": request + string(make([]byte, maxRequestBytes)),
	} {
		if _, ok := s.openAddition(request, now); ok {
			t.Errorf("%s request opened", name)
		}
	}
	if _, ok := s.openAddition(request, now.Add(oauth.FlowLifetime)); ok {
		t.Error("expired request opened")
	}
	if _, ok := other.openAddition(request, now); ok {
		t.Error("another process's request opened")
	}
}
