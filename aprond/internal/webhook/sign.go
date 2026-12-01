// Package webhook is the wire side of the push kind webhook (PROTOCOL.md
// §4.9.4): Standard Webhooks' asymmetric signatures (scheme v2a, Ed25519
// over the SHA-256 of "endpoint_id.msg_id.timestamp.payload"), its endpoint
// verification (a challenge answered with an HMAC keyed by the public key
// and endpoint ID), the HTTP requests that carry both, and the short-lived
// call tokens a call hands its account.
//
// It knows nothing of users or registrations: the server decides whom to
// call with what, and keeps their state.
package webhook

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// SecretPrefix and PublicPrefix mark a serialized Ed25519 private key
	// (its 32-byte seed) and public key, as Standard Webhooks serializes
	// them: the prefix and standard, padded base64.
	SecretPrefix = "whsk_"
	PublicPrefix = "whpk_"
	// Scheme is the signature identifier of v2a signatures.
	Scheme = "v2a"
	// verificationLabel separates the endpoint verification's keys from
	// any signed content (Standard Webhooks' endpoint verification).
	verificationLabel = "wev-v1"
)

// Key is a signing key: an Ed25519 key pair.
type Key struct {
	private ed25519.PrivateKey
}

// NewKey makes a key.
func NewKey() (*Key, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Key{private: private}, nil
}

// ParseKey reads a key serialized as String does: "whsk_" and the base64
// of its 32-byte seed.
func ParseKey(text string) (*Key, error) {
	encoded, ok := strings.CutPrefix(strings.TrimSpace(text), SecretPrefix)
	if !ok {
		return nil, fmt.Errorf("a webhook signing key starts with %s", SecretPrefix)
	}
	seed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("a webhook signing key is %s and the base64 of a %d-byte Ed25519 seed", SecretPrefix, ed25519.SeedSize)
	}
	return &Key{private: ed25519.NewKeyFromSeed(seed)}, nil
}

// String is the key serialized: "whsk_" and the base64 of its seed. It is
// a secret.
func (k *Key) String() string {
	return SecretPrefix + base64.StdEncoding.EncodeToString(k.private.Seed())
}

// Public is the key's public half serialized, as server.push.webhook's
// signature_keys list it: "whpk_" and the base64 of its 32 bytes.
func (k *Key) Public() string {
	return PublicPrefix + base64.StdEncoding.EncodeToString(k.private.Public().(ed25519.PublicKey))
}

// ParsePublic reads a public key serialized as Key.Public does.
func ParsePublic(text string) (ed25519.PublicKey, error) {
	encoded, ok := strings.CutPrefix(text, PublicPrefix)
	if !ok {
		return nil, fmt.Errorf("a webhook public key starts with %s", PublicPrefix)
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("a webhook public key is %s and the base64 of %d bytes", PublicPrefix, ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(key), nil
}

// signedContent is what a v2a signature covers: the endpoint ID, the
// message ID, the timestamp, and the body, joined by dots, hashed with
// SHA-256.
func signedContent(endpointID, msgID string, timestamp int64, body []byte) []byte {
	h := sha256.New()
	h.Write([]byte(endpointID))
	h.Write([]byte{'.'})
	h.Write([]byte(msgID))
	h.Write([]byte{'.'})
	h.Write([]byte(strconv.FormatInt(timestamp, 10)))
	h.Write([]byte{'.'})
	h.Write(body)
	return h.Sum(nil)
}

// Sign is the webhook-signature header of a request: a v2a signature with
// each key, separated by spaces, so that a consumer that trusts any of
// them verifies it while the keys change.
func Sign(keys []*Key, endpointID, msgID string, timestamp int64, body []byte) string {
	content := signedContent(endpointID, msgID, timestamp, body)
	signatures := make([]string, len(keys))
	for i, k := range keys {
		signatures[i] = Scheme + "," + base64.StdEncoding.EncodeToString(ed25519.Sign(k.private, content))
	}
	return strings.Join(signatures, " ")
}

// ErrSignature is why Verify refuses a request.
var ErrSignature = errors.New("webhook: no signature verifies")

// Verify checks a webhook-signature header as a consumer does: it accepts
// the request when any v2a signature in it verifies with any of the
// trusted public keys, for the endpoint ID the consumer was given. Other
// schemes in the header are skipped.
func Verify(header string, trusted []ed25519.PublicKey, endpointID, msgID string, timestamp int64, body []byte) error {
	content := signedContent(endpointID, msgID, timestamp, body)
	for signature := range strings.FieldsSeq(header) {
		scheme, encoded, ok := strings.Cut(signature, ",")
		if !ok || scheme != Scheme {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			continue
		}
		for _, key := range trusted {
			if ed25519.Verify(key, content, raw) {
				return nil
			}
		}
	}
	return ErrSignature
}

// NewChallenge is a webhook-challenge header: 32 random bytes in base64,
// new for each verification.
func NewChallenge() string {
	challenge := make([]byte, 32)
	_, _ = rand.Read(challenge)
	return base64.StdEncoding.EncodeToString(challenge)
}

// ChallengeResponse is the webhook-challenge-response header that answers
// a challenge for the endpoint: the v2a identifier and the HMAC-SHA256 of
// the challenge, as received, with a key that is the HMAC-SHA256 of
// "wev-v1" keyed by the public key's bytes, a dot, and the endpoint ID.
func ChallengeResponse(public ed25519.PublicKey, endpointID, challenge string) string {
	endpointKey := append(append([]byte(nil), public...), '.')
	endpointKey = append(endpointKey, endpointID...)
	derive := hmac.New(sha256.New, endpointKey)
	derive.Write([]byte(verificationLabel))
	answer := hmac.New(sha256.New, derive.Sum(nil))
	answer.Write([]byte(challenge))
	return Scheme + "," + base64.StdEncoding.EncodeToString(answer.Sum(nil))
}

// CheckChallengeResponse reports whether a webhook-challenge-response
// header answers the challenge for the endpoint with one of the keys: the
// whole header, identifier included, compared in constant time. A list of
// signatures, or another identifier, is no answer.
func CheckChallengeResponse(header string, keys []*Key, endpointID, challenge string) bool {
	matched := 0
	for _, k := range keys {
		expected := ChallengeResponse(k.private.Public().(ed25519.PublicKey), endpointID, challenge)
		matched |= subtle.ConstantTimeCompare([]byte(header), []byte(expected))
	}
	return matched == 1
}
