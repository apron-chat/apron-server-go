package aprond

// Helpers for tests of pushes to webpush subscriptions, as in
// internal/webpush's tests.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
)

// The aes128gcm framing of a push (internal/webpush).
const (
	p256PointBytes  = webpush.P256PointBytes
	authSecretBytes = 16
	pushRecordSize  = 4096
	pushHeaderBytes = 16 + 4 + 1 + p256PointBytes
)

func mustDecode(t *testing.T, text string) []byte {
	t.Helper()
	data, err := webpush.DecodeBase64URL(text)
	if err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	return data
}

// decryptPush is the user agent's side of RFC 8291: it recovers the
// payload of one aes128gcm record with the subscription's private key.
func decryptPush(t *testing.T, body []byte, private *ecdh.PrivateKey, auth []byte) []byte {
	t.Helper()
	payload, problem := openPush(body, private, auth)
	if problem != "" {
		t.Fatal(problem)
	}
	return payload
}

// openPush is decryptPush that says what is wrong rather than failing.
func openPush(body []byte, private *ecdh.PrivateKey, auth []byte) ([]byte, string) {
	if len(body) < pushHeaderBytes || body[20] != p256PointBytes {
		return nil, fmt.Sprintf("aes128gcm header: %x", body[:min(len(body), pushHeaderBytes)])
	}
	salt, serverKey := body[:16], body[21:pushHeaderBytes]
	if rs := binary.BigEndian.Uint32(body[16:]); rs != pushRecordSize {
		return nil, fmt.Sprintf("record size %d", rs)
	}
	server, err := ecdh.P256().NewPublicKey(serverKey)
	if err != nil {
		return nil, err.Error()
	}
	secret, err := private.ECDH(server)
	if err != nil {
		return nil, err.Error()
	}
	info := "WebPush: info\x00" + string(private.PublicKey().Bytes()) + string(serverKey)
	ikm, _ := hkdf.Key(sha256.New, secret, auth, info, 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	record, err := gcm.Open(nil, nonce, body[pushHeaderBytes:], nil)
	if err != nil {
		return nil, fmt.Sprintf("decrypt: %v", err)
	}
	if len(record) == 0 || record[len(record)-1] != 2 {
		return nil, fmt.Sprintf("record does not end with the last-record delimiter: %x", record)
	}
	return record[:len(record)-1], ""
}

// testSubscription is a browser's push subscription: its private key and
// the keys it registers.
func testSubscription(t testing.TB) (*ecdh.PrivateKey, map[string]any) {
	t.Helper()
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, authSecretBytes)
	_, _ = rand.Read(auth)
	subscriptions.Lock()
	subscriptions.all = append(subscriptions.all, testSubscriber{private: private, auth: auth})
	subscriptions.Unlock()
	return private, map[string]any{"p256dh": webpush.EncodeBase64URL(private.PublicKey().Bytes()), "auth": webpush.EncodeBase64URL(auth)}
}

// testSubscriber is a subscription testSubscription made, whose pushes a
// test's push service can read (readPush).
type testSubscriber struct {
	private *ecdh.PrivateKey
	auth    []byte
}

// subscriptions are every subscription the tests made.
var subscriptions struct {
	sync.Mutex
	all []testSubscriber
}

// readPush decrypts a push for any subscription the tests made, and
// reports false when none can.
func readPush(body []byte) ([]byte, bool) {
	subscriptions.Lock()
	all := slices.Clone(subscriptions.all)
	subscriptions.Unlock()
	for _, sub := range slices.Backward(all) {
		if payload, problem := openPush(body, sub.private, sub.auth); problem == "" {
			return payload, true
		}
	}
	return nil, false
}

// webpushParams are the params of a webpush push_register for url with a
// new subscription's keys, and more params.
func webpushParams(t testing.TB, url string, more ...map[string]any) map[string]any {
	t.Helper()
	_, keys := testSubscription(t)
	params := map[string]any{"kind": "webpush", "url": url, "subscription_keys": keys}
	for _, m := range more {
		maps.Copy(params, m)
	}
	return params
}

// newTestKeys is testKeys without a test to fail: keys never fail to
// parse.
func newTestKeys() *webpush.Keys {
	private, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, authSecretBytes)
	_, _ = rand.Read(auth)
	subscriptions.Lock()
	subscriptions.all = append(subscriptions.all, testSubscriber{private: private, auth: auth})
	subscriptions.Unlock()
	return &webpush.Keys{P256DH: private.PublicKey().Bytes(), Auth: auth}
}
