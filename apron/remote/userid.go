package remote

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// idSuffix is the shape of what follows the @ of a remote user's user_id,
// the host of its server and the port, if any: what Appendix A.3 lets a
// mention hold, ending with a letter or a digit, so that a mention of the
// user ends where its user_id does.
var idSuffix = regexp.MustCompile(`^[a-z0-9_.+:-]*[a-z0-9]$`)

// idLocal is the shape of a remote user's ID on its server, as its user_id
// here takes it: what a mention holds (Appendix A.3), but `@`, starting
// with a letter, a digit, or _.
var idLocal = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+:-]*$`)

// UserID is the user_id of the remote user userID of the server at address
// (ext:remote): userID, @, and the host of the normalized address with its
// port, if any, such as carol@a.example, or alice@irc.example:6697 for
// ircs://irc.example:6697. It is refused for a userID with an @, which the
// recipe never makes a remote user for, or with a character a mention does
// not hold (Appendix A.3), and for a host a mention does not hold, such as
// an IPv6 literal.
func UserID(userID, address string) (string, error) {
	normalized, err := NormalizeAddress(address)
	if err != nil {
		return "", err
	}
	if !idLocal.MatchString(userID) {
		return "", fmt.Errorf("apron: %q is no remote user's ID: letters, digits, _, ., +, :, and -, without @, starting with a letter, a digit, or _", userID)
	}
	u, _ := url.Parse(normalized)
	host := strings.ToLower(u.Host)
	if !idSuffix.MatchString(host) {
		return "", errors.New("apron: the host of " + normalized + " cannot end a user_id that a mention holds")
	}
	return userID + "@" + host, nil
}

// maxIDBytes bounds a remote user's exact ID on its server
// (ext.remote.user_id), and the part of its user_id before the @.
const maxIDBytes = 256

// CheckID refuses what is no remote user's exact ID on its server: it is
// 1 to 256 bytes of UTF-8, without control characters, the network's own,
// opaque, compared exactly, case and all; and it does not start with ~, as
// a system identity's user_id does, such as ~room.
func CheckID(id string) error {
	if id == "" || len(id) > maxIDBytes || !utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) || id[0] == '~' {
		return fmt.Errorf("apron: a remote user's ID is 1 to %d bytes of UTF-8, without control characters, not starting with ~", maxIDBytes)
	}
	return nil
}

// DeriveUserID is the user_id of the remote user whose exact ID is id on
// the server at address, as ext:remote has every server derive it, the
// same each time: UserID of id, when a user_id holds id as it is before
// its @; and otherwise SuffixedUserID, such as
// foo_bar-aahtrx@irc.libera.chat for IRC's foo[bar. It is refused for an
// id CheckID refuses, and an address UserID refuses. A server that tells
// user_ids apart ignoring case, as aprond does, may give the second of two
// ids that differ only in case the suffixed form.
func DeriveUserID(id, address string) (string, error) {
	if err := CheckID(id); err != nil {
		return "", err
	}
	if local(id) == id {
		return UserID(id, address)
	}
	return SuffixedUserID(id, address)
}

// SuffixedUserID is the user_id, with a hash of id, of the remote user
// whose exact ID is id on the server at address (DeriveUserID): id with
// each character Appendix A.3 does not let an ID hold as _, cut to leave
// room for the suffix, then -, and the first 6 characters of the lowercase
// base32 (RFC 4648, without padding) of the SHA-256 of id's UTF-8 bytes;
// @, and the host of address, as UserID has it.
func SuffixedUserID(id, address string) (string, error) {
	if err := CheckID(id); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))[:6]
	l := local(id)
	return UserID(l[:min(len(l), maxIDBytes-len(suffix))]+suffix, address)
}

// local is the part before the @ of the user_id of a remote user whose
// exact ID is id, before any suffix: id, case and all, with each character
// Appendix A.3 does not let an ID hold as _, a first character that may
// not start one too, such as IRC's [ ] \ ` ^ { | }, or a letter beyond
// ASCII. It is ASCII, so any cut of it is whole characters.
func local(id string) string {
	var b strings.Builder
	for _, r := range id {
		ok := 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_'
		if !ok && b.Len() > 0 {
			ok = r == '.' || r == '+' || r == ':' || r == '-'
		}
		if ok {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
