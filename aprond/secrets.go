package aprond

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Secrets. An extension keeps what it must not leak, such as a bridge's
// tokens of the people who signed in to its network, in Host.Secrets: the
// extension's store (Host.Store), sealed with a key the operator gives
// the server (Config.SecretKeys), with AES-256-GCM, each value bound to
// its extension and its key, so that the store, and each copy or backup
// of it, holds them sealed, and a value cannot be moved to another key or
// extension. The key lives outside the store, in the server's
// configuration (aprond --secret-key, or its config file's secret-key),
// and is the operator's to keep, as the store's other secrets, such as
// the VAPID key, are kept in the store: Secrets protects what leaves the
// server with the store, not what the server's own process reads.
//
// Rotation: the first key seals, and each opens, so that a new key goes
// first, and the old one after it; each extension reseals its secrets
// under the first key the first time it uses Secrets after a start, and
// once each has started, the old key may go. A secret sealed with a key
// the server no longer has is an error to read, and may be set again or
// deleted.

// secretPrefix starts the store keys of an extension's secrets, which
// are the server's (reservedKeyPrefix), so that the extension's KV
// neither lists nor writes them: + the secret's key (secretKey).
const secretPrefix = reservedKeyPrefix + "secret/"

// secretKey is the store key of the extension's secret key, or, of a
// prefix of keys, the prefix of theirs.
func secretKey(key string) string { return secretPrefix + key }

// ErrNoSecretKey is the error of Secrets on a server without a key to
// seal them with (Config.SecretKeys).
var ErrNoSecretKey = errors.New("apron: the server has no key to seal secrets with (Config.SecretKeys, aprond --secret-key)")

// sealer seals and opens secrets with one key: id names the key, in each
// value it sealed, without telling anything of it.
type sealer struct {
	id   [4]byte
	aead cipher.AEAD
}

// newSealers makes the sealers of keys, each 32 bytes in base64, with or
// without padding, standard or URL-safe.
func newSealers(keys []string) ([]sealer, error) {
	var sealers []sealer
	for i, encoded := range keys {
		encoded = strings.TrimRight(strings.TrimSpace(encoded), "=")
		key, err := base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			key, err = base64.RawURLEncoding.DecodeString(encoded)
		}
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("Config.SecretKeys[%d] is not 32 bytes in base64, such as openssl rand -base64 32 prints", i)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(append([]byte("apron secret key id\x00"), key...))
		sealers = append(sealers, sealer{id: [4]byte(sum[:4]), aead: aead})
	}
	return sealers, nil
}

// Secrets keep an extension's secrets across restarts, by key, sealed
// (Host.Secrets). Keys are as KV's.
type Secrets struct{ h *Host }

// Secrets is the extension's secrets: values kept in its store sealed
// with the server's key (Config.SecretKeys), such as a person's token on
// a bridge's network, which the bridge sets once they sign in there, and
// deletes once they revoke the link's grant (Link.OnRevoke). Each method
// is ErrNoSecretKey on a server without a key.
func (h *Host) Secrets() Secrets { return Secrets{h} }

// aad binds a sealed value to its extension and key.
func (sec Secrets) aad(key string) []byte {
	return []byte("apron secret\x00" + sec.h.name + "\x00" + key)
}

// ready returns the server's sealers, the first of which seals, once
// the extension's secrets are sealed with it (reseal).
func (sec Secrets) ready() ([]sealer, error) {
	sealers := sec.h.s.sealers
	if len(sealers) == 0 {
		return nil, ErrNoSecretKey
	}
	sec.h.resealed.Do(sec.reseal)
	return sealers, nil
}

// reseal seals each of the extension's secrets that an older key sealed
// with the first, so that the older key may go.
func (sec Secrets) reseal() {
	first := sec.h.s.sealers[0]
	for _, key := range sec.Keys("") {
		sealed, ok := sec.sealed(key)
		if !ok || len(sealed) < 4 || [4]byte(sealed[:4]) == first.id {
			continue
		}
		value, _, err := sec.open(key, sealed)
		if err == nil {
			err = sec.put(key, value)
		}
		if err != nil {
			sec.h.logger.Warn("resealing a secret with the first key", "key", key, "error", err)
		}
	}
}

// sealed is the value kept under key, sealed.
func (sec Secrets) sealed(key string) ([]byte, bool) {
	var encoded string
	if ok, err := sec.h.Store().Get(secretKey(key), &encoded); !ok || err != nil {
		return nil, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	return sealed, err == nil
}

// open opens a value sealed under key.
func (sec Secrets) open(key string, sealed []byte) (string, bool, error) {
	for _, s := range sec.h.s.sealers {
		size := s.aead.NonceSize()
		if len(sealed) < 4+size || [4]byte(sealed[:4]) != s.id {
			continue
		}
		plain, err := s.aead.Open(nil, sealed[4:4+size], sealed[4+size:], sec.aad(key))
		if err != nil {
			return "", false, fmt.Errorf("apron: the secret %q does not open: %w", key, err)
		}
		return string(plain), true, nil
	}
	return "", false, fmt.Errorf("apron: the secret %q is sealed with a key the server no longer has (Config.SecretKeys)", key)
}

// put seals value with the first key, under key.
func (sec Secrets) put(key, value string) error {
	s := sec.h.s.sealers[0]
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	sealed := append(s.id[:], nonce...)
	sealed = s.aead.Seal(sealed, nonce, []byte(value), sec.aad(key))
	return sec.h.Store().put(secretKey(key), base64.RawURLEncoding.EncodeToString(sealed))
}

// Get returns the secret kept under key, and reports whether there is
// one.
func (sec Secrets) Get(key string) (value string, ok bool, err error) {
	if _, err := sec.ready(); err != nil {
		return "", false, err
	}
	sealed, found := sec.sealed(key)
	if !found {
		return "", false, nil
	}
	return sec.open(key, sealed)
}

// Set keeps value under key, sealed. Once the server's store is closed,
// it is ErrServerClosed.
func (sec Secrets) Set(key, value string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if _, err := sec.ready(); err != nil {
		return err
	}
	return sec.put(key, value)
}

// Delete forgets the secret under key.
func (sec Secrets) Delete(key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if _, err := sec.ready(); err != nil {
		return err
	}
	return sec.h.Store().deleteKey(secretKey(key))
}

// Keys lists the keys of the extension's secrets that start with prefix,
// sorted, such as to check at start that the person each is of still
// grants the link (Link.Delegated).
func (sec Secrets) Keys(prefix string) []string {
	s := sec.h.s
	s.mu.RLock()
	keys := s.extData.Keys(sec.h.Store().kind(), secretKey(prefix))
	s.mu.RUnlock()
	for i, key := range keys {
		keys[i] = strings.TrimPrefix(key, secretPrefix)
	}
	return keys
}
