package apron

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RemoteExt is the ext key (§4.13) of the draft extension ext:remote,
// which the trusted federation recipe defines (recipes/trusted_federation.md,
// "Draft extension: ext:remote"): the origin, on another server, of a
// remote user, of a copy of a message, or of a mirror room. Only a server
// writes it: one with ext:remote ignores it in requests, except from a
// link, and one without drops it.
const RemoteExt = "remote"

// Remote is the object under RemoteExt in a user's, a message's, or a
// room's ext (the recipe's Remote class). Server is where the user, or
// the original, is from, however many servers it passed through; Via, the
// link that wrote it here, when that is not Server. The other fields say
// what the object is:
//
//   - a remote user's user objects and messages carry Server and UserID,
//     the user's exact ID on Server, and Via for a user relayed from
//     Server by another server's link;
//   - a copy of a message on the remote server carries Server, RoomID,
//     and MessageID, and no UserID: the origin of its author is in its
//     from;
//   - a link's user object carries Server alone, and a mirror room Server
//     and RoomID;
//   - a room that links share carries Links, the address of each, alone,
//     or with Server and RoomID for a mirror room that is shared on.
//
// RoomID and MessageID are those where it was copied from: on Via when
// it is set, else on Server. The IDs are the remote servers', and refer
// to nothing on this one. Clients read a user's or a message's origin
// from it, never from the form of a user_id.
//
// Remote is not comparable, as Links is a slice: Equal compares two.
type Remote struct {
	// Server is the remote server's address (§1), normalized
	// (NormalizeAddress): where the user, or the original, is from. Only a
	// room's Remote may have none, with Links alone.
	Server string `json:"server,omitempty"`
	// Via is the address of the link that wrote it here, normalized, when
	// it is not Server: such as a mirror's link to the server that bridges
	// Server's network.
	Via string `json:"via,omitempty"`
	// UserID is the user's exact ID on Server; absent on a link and on a
	// copy.
	UserID string `json:"user_id,omitempty"`
	// Name is, only in a link's request that acts as a remote user (with
	// UserID), the user's display name on the link's server now, which
	// the server applies before the request when it differs, as me would,
	// and gives a user it makes; absent leaves the name as it is. A mirror
	// sends it with each such request, and keeps no record of it. No
	// user object, record, or other Remote carries it.
	Name string `json:"name,omitzero"`
	// RoomID is, on a copy or a mirror room, its room on the server it
	// was copied from: Via when set, else Server.
	RoomID string `json:"room_id,omitempty"`
	// MessageID is, on a copy, its ID on the server it was copied from,
	// Via when set, else Server. It is a
	// string, as the remote server's IDs need not be Apron's, and opaque:
	// a client never reads a time, or an order, from it, as a network's
	// IDs need not be times, such as an IRCv3 msgid. At is the time.
	MessageID string `json:"message_id,omitempty"`
	// At is, on a copy, when the remote server says its original was
	// posted, if it says, a time in log_id form (§2.1): Unix milliseconds
	// as a decimal string. A copy written late, such as after an outage,
	// has a log_id of when it was written here, and a client shows At as
	// the message's time instead.
	At LogID `json:"at,omitzero"`
	// Links are, on a room, the addresses of the links that share it, of
	// a remote Apron server that joined it, or of a bridge that bridges
	// it to its network, either way, which clients show as "Shared with"
	// their hosts. Only the server writes them, from its links: they are
	// in no other Remote, and none a request carries is kept.
	Links []string `json:"links,omitempty"`
}

// Equal reports whether r and o are the same: each field equal, and the
// same links in the same order.
func (r Remote) Equal(o Remote) bool {
	return r.Server == o.Server && r.Via == o.Via && r.UserID == o.UserID && r.Name == o.Name && r.RoomID == o.RoomID &&
		r.MessageID == o.MessageID && r.At == o.At && slices.Equal(r.Links, o.Links)
}

// decodeRemote decodes the object under RemoteExt, and reports whether
// there is one that is a Remote.
func (e Ext) decodeRemote() (Remote, bool) {
	raw, ok := e[RemoteExt]
	if !ok {
		return Remote{}, false
	}
	var r Remote
	if err := json.Unmarshal(raw, &r); err != nil {
		return Remote{}, false
	}
	return r, true
}

// Remote reads the object under RemoteExt, and reports whether there is
// one: an origin, with Server, or a room's with links alone, whose Links
// it holds either way. A user's or a message's origin is its Server, which
// only a room's may lack. It is false for none, and for one that is no
// Remote: not an object of its fields, or one with neither a server nor
// links, such as one a server without ext:remote kept from a client.
func (e Ext) Remote() (Remote, bool) {
	r, ok := e.decodeRemote()
	if !ok || r.Server == "" && len(r.Links) == 0 {
		return Remote{}, false
	}
	return r, true
}

// RemoteLinks reads the links of the object under RemoteExt of a room's
// ext: Remote's Links, none for a room no link shares.
func (e Ext) RemoteLinks() []string {
	r, _ := e.Remote()
	return r.Links
}

// NormalizeAddress normalizes a remote server's address as ext:remote
// does: it lowercases the scheme and the host, and keeps the port and the
// path as written, so that every server compares addresses, and derives
// remote users' IDs (RemoteUserID), alike. It drops no default port, as
// §1's normalization does: an address with one, such as :443 for wss, is
// another address, so operators write addresses without one. An address
// is absolute, with a host, and without user information, a query, a
// fragment, or whitespace.
func NormalizeAddress(address string) (string, error) {
	if address == "" || strings.ContainsFunc(address, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", fmt.Errorf("apron: %q is no address: it is empty, or has whitespace or control characters", address)
	}
	u, err := url.Parse(address)
	switch {
	case err != nil:
		return "", fmt.Errorf("apron: %q is no address: %w", address, err)
	case u.Scheme == "" || u.Host == "" || u.Opaque != "":
		return "", fmt.Errorf("apron: %q is no address: it needs a scheme and a host, such as wss://chat.example/ws", address)
	case u.User != nil || strings.Contains(u.Host, "@"):
		return "", fmt.Errorf("apron: %q is no address: it has user information (@)", address)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(address, "?#"):
		return "", fmt.Errorf("apron: %q is no address: it has a query or a fragment", address)
	}
	scheme, rest, ok := strings.Cut(address, "://")
	host, path, hasPath := strings.Cut(rest, "/")
	if !ok || host != u.Host {
		// url.Parse took what is no scheme://host[/path], such as a
		// scheme without //.
		return "", fmt.Errorf("apron: %q is no address: it needs scheme://host", address)
	}
	if !validPort(u) {
		return "", fmt.Errorf("apron: %q is no address: its port is not 1 to 65535", address)
	}
	normalized := strings.ToLower(scheme) + "://" + lowerHost(host)
	if hasPath {
		normalized += "/" + path
	}
	return normalized, nil
}

// validPort reports whether a URL's host has no port, or one of 1 to
// 65535: url.Parse takes any digits, and a host such as b.example:8443:1,
// whose port it reads as 1.
func validPort(u *url.URL) bool {
	if !strings.HasPrefix(u.Host, "[") && strings.Contains(u.Hostname(), ":") {
		return false
	}
	if !strings.Contains(strings.TrimPrefix(u.Host, "["+u.Hostname()+"]"), ":") {
		return true
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && 1 <= port && port <= 65535
}

// DisplayHost is the host of address as clients show it beside a remote
// user's name (ext:remote): lowercase, with its port unless the port is the
// scheme's default, so that two servers on one host stay apart, such as
// b.example:8443 for wss://b.example:8443/ws, and irc.libera.chat for
// ircs://irc.libera.chat:6697. It is "" for what is no address.
func DisplayHost(address string) string {
	normalized, err := NormalizeAddress(address)
	if err != nil {
		return ""
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return ""
	}
	if port := u.Port(); port != "" && port == defaultPorts[u.Scheme] {
		return strings.ToLower(u.Hostname())
	}
	return strings.ToLower(u.Host)
}

// defaultPorts are the default ports of the schemes that links' addresses
// use.
var defaultPorts = map[string]string{
	"ws": "80", "http": "80", "wss": "443", "https": "443",
	"irc": "6667", "ircs": "6697",
}

// lowerHost lowercases a host, and keeps its port as written.
func lowerHost(hostport string) string {
	i := strings.LastIndexByte(hostport, ':')
	if i < 0 || strings.HasSuffix(hostport, "]") {
		return strings.ToLower(hostport)
	}
	return strings.ToLower(hostport[:i]) + hostport[i:]
}

// remoteIDSuffix is the shape of what follows the @ of a remote user's
// user_id, the host of its server and the port, if any: what Appendix
// A.3 lets a mention hold, ending with a letter or a digit, so that a
// mention of the user ends where its user_id does.
var remoteIDSuffix = regexp.MustCompile(`^[a-z0-9_.+:-]*[a-z0-9]$`)

// remoteIDLocal is the shape of a remote user's ID on its server, as its
// user_id here takes it: what a mention holds (Appendix A.3), but `@`,
// starting with a letter, a digit, or _.
var remoteIDLocal = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+:-]*$`)

// RemoteUserID is the user_id of the remote user userID of the server at
// address (ext:remote): userID, @, and the host of the normalized address
// with its port, if any, such as carol@a.example, or alice@irc.example:6697
// for ircs://irc.example:6697. It is refused for a userID with an @, which
// the recipe never makes a remote user for, or with a character a mention
// does not hold (Appendix A.3), and for a host a mention does not hold,
// such as an IPv6 literal.
func RemoteUserID(userID, address string) (string, error) {
	normalized, err := NormalizeAddress(address)
	if err != nil {
		return "", err
	}
	if !remoteIDLocal.MatchString(userID) {
		return "", fmt.Errorf("apron: %q is no remote user's ID: letters, digits, _, ., +, :, and -, without @, starting with a letter, a digit, or _", userID)
	}
	u, _ := url.Parse(normalized)
	host := strings.ToLower(u.Host)
	if !remoteIDSuffix.MatchString(host) {
		return "", errors.New("apron: the host of " + normalized + " cannot end a user_id that a mention holds")
	}
	return userID + "@" + host, nil
}

// MaxRemoteIDBytes bounds a remote user's exact ID on its server
// (ext.remote.user_id), and the part of its user_id before the @.
const MaxRemoteIDBytes = 256

// CheckRemoteID refuses what is no remote user's exact ID on its server:
// it is 1 to MaxRemoteIDBytes bytes of UTF-8, without control characters,
// the network's own, opaque, compared exactly, case and all; and it does
// not start with ~, as a system identity's user_id does, such as ~room.
func CheckRemoteID(id string) error {
	if id == "" || len(id) > MaxRemoteIDBytes || !utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) || id[0] == '~' {
		return fmt.Errorf("apron: a remote user's ID is 1 to %d bytes of UTF-8, without control characters, not starting with ~", MaxRemoteIDBytes)
	}
	return nil
}

// DeriveRemoteUserID is the user_id of the remote user whose exact ID is
// id on the server at address, as ext:remote has every server derive it,
// the same each time: RemoteUserID of id, when a user_id holds id as it
// is before its @; and otherwise SuffixedRemoteUserID, such as
// foo_bar-aahtrx@irc.libera.chat for IRC's foo[bar. It is refused for an
// id CheckRemoteID refuses, and an address RemoteUserID refuses. A server
// that tells user_ids apart ignoring case, as aprond does, may give the
// second of two ids that differ only in case the suffixed form.
func DeriveRemoteUserID(id, address string) (string, error) {
	if err := CheckRemoteID(id); err != nil {
		return "", err
	}
	if remoteLocal(id) == id {
		return RemoteUserID(id, address)
	}
	return SuffixedRemoteUserID(id, address)
}

// SuffixedRemoteUserID is the user_id, with a hash of id, of the remote
// user whose exact ID is id on the server at address (DeriveRemoteUserID):
// id with each character Appendix A.3 does not let an ID hold as _, cut
// to leave room for the suffix, then -, and the first 6 characters of the
// lowercase base32 (RFC 4648, without padding) of the SHA-256 of id's
// UTF-8 bytes; @, and the host of address, as RemoteUserID has it.
func SuffixedRemoteUserID(id, address string) (string, error) {
	if err := CheckRemoteID(id); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))[:6]
	local := remoteLocal(id)
	return RemoteUserID(local[:min(len(local), MaxRemoteIDBytes-len(suffix))]+suffix, address)
}

// remoteLocal is the part before the @ of the user_id of a remote user
// whose exact ID is id, before any suffix: id, case and all, with each
// character Appendix A.3 does not let an ID hold as _, a first character
// that may not start one too, such as IRC's [ ] \ ` ^ { | }, or a letter
// beyond ASCII. It is ASCII, so any cut of it is whole characters.
func remoteLocal(id string) string {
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

// Text written on another server (ext:remote, "Reading text"): servers
// never rewrite a message's text, so a remote user's reads as their own
// server, its origin, wrote it, with that server's IDs, while body.mentions
// holds the users it mentions by their IDs here. IDHost, OriginMention,
// and Message.Mentioned read it as apron-web's client does.

// IDHost is the host of a server's address as the user_ids of its users
// end with it (ext:remote, "Addresses"): the host, lowercased, and the
// port as written, even the scheme's own, such as b.example:8443 for
// wss://b.example:8443/ws. It is not the host a client shows
// (DisplayHost), which leaves a default port out. It is "" for what is no
// such address: without scheme:// and a host, or with user information.
func IDHost(address string) string {
	scheme, rest, ok := strings.Cut(address, "://")
	if !ok || !validScheme(scheme) {
		return ""
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r == '/' || r == '?' || r == '#' || r == '@' || isJSSpace(r) })
	authority := rest
	if end >= 0 {
		if c := rest[end]; c != '/' && c != '?' && c != '#' {
			return ""
		}
		authority = rest[:end]
	}
	if authority == "" {
		return ""
	}
	return lowerHost(authority)
}

// validScheme reports whether scheme is a URL's scheme: a letter, then
// letters, digits, +, ., and -.
func validScheme(scheme string) bool {
	for i, r := range scheme {
		letter := 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
		if !letter && (i == 0 || !('0' <= r && r <= '9' || r == '+' || r == '.' || r == '-')) {
			return false
		}
	}
	return scheme != ""
}

// isJSSpace reports whether r is whitespace as a JavaScript regular
// expression's \s matches it, so that IDHost reads an address as
// apron-web's idHost does.
func isJSSpace(r rune) bool {
	return unicode.IsSpace(r) && r != 0x85 || r == 0xfeff
}

// OriginMention is who the @id in a remote user's text mentions here: the
// user_id in mentions (§3.5.5) that it refers to, read relative to its
// origin, the server of its author, whose host as user_ids use it is
// origin (IDHost), "" for none. It returns "" and false when the token
// refers to no one mentions lists, so that it stays text.
//
//   - @x, without @: the origin's user x, here x@<origin>.
//   - @y@h: this server's user y where h is this server's own host, else
//     y@h, as a third server's users have the same ID on every server.
//     mentions tells which: y@h where it lists that, else y where it lists
//     that. A server maps an ID that ends with its own host to its own
//     user's, so it never lists y@h for one of its own, and a client need
//     not know its server's host.
func OriginMention(id, origin string, mentions []string) (string, bool) {
	at := strings.LastIndexByte(id, '@')
	if at < 0 {
		if origin == "" {
			return "", false
		}
		if there := id + "@" + origin; slices.Contains(mentions, there) {
			return there, true
		}
		return "", false
	}
	if slices.Contains(mentions, id) {
		return id, true
	}
	if local := id[:at]; slices.Contains(mentions, local) {
		return local, true
	}
	return "", false
}

// Mentioned is who the @id in the message's text mentions here, the
// user_id in its body.mentions, which alone mentions anyone (§3.5.5),
// or "" and false for no one, so that the token stays text. The text of
// an author whose user object has an origin in ext.remote, a remote user,
// is read relative to that server (OriginMention); a local author's, as
// without ext:remote: @id mentions id.
func (m Message) Mentioned(id string) (string, bool) {
	if r, ok := m.From.Ext.Remote(); ok && r.Server != "" {
		if userID, ok := OriginMention(id, IDHost(r.Server), m.Body.Mentions); ok {
			return userID, true
		}
		return "", false
	}
	if slices.Contains(m.Body.Mentions, id) {
		return id, true
	}
	return "", false
}
