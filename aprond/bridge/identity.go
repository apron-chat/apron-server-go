package bridge

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
)

// Identities name the people here on a network that shows a name, and
// an avatar, with each message a bridge sends as its own account, such as
// Slack's username and icon_url (chat:write.customize), or the name an
// IRC line starts with. A name says where its user is from: this server,
// or the remote network of a remote user here, so that a message that
// came from one network and goes out to another is not taken for
// someone's on either. The zero Identities show "name (label)", with no
// avatar.
type Identities struct {
	// Local labels the people of this server, such as its name or host.
	// A remote user's label is the host of its network (ext.remote).
	Local string
	// Format is the name shown of a user's own name and its label; nil
	// is "name (label)", or the name alone without a label.
	Format func(name, label string) string
	// MaxName bounds the name shown, in characters, such as Slack's 80,
	// or Discord's 32; 0 is none.
	MaxName int
	// Unhighlight puts a zero-width space after the name's first letter,
	// so that a name shown on IRC does not highlight a nick of the same
	// name.
	Unhighlight bool
	// Rehost, if set, returns an https: URL that the network can load of
	// a user's avatar, which may be a data:image URL, such as a copy the
	// bridge serves, or "" for none; without it, only an https: avatar is
	// shown, as it is.
	Rehost func(avatar string) string
}

// Identity is how a user here is shown on a network (Identities.Of): its
// name, and the https: URL of its avatar, or "" for none.
type Identity struct {
	Name, Avatar string
}

// Of is how the user u, the author of a message the bridge sends, is
// shown on the network.
func (ids Identities) Of(u apron.User) Identity {
	name := SafeName(u.Name)
	if name == "" {
		name, _, _ = strings.Cut(u.UserID, "@")
	}
	if ids.Unhighlight {
		if _, size := utf8.DecodeRuneInString(name); size > 0 && size < len(name) {
			name = name[:size] + "\u200b" + name[size:]
		}
	}
	label := ids.Label(u)
	switch {
	case ids.Format != nil:
		name = ids.Format(name, label)
	case label != "":
		name += " (" + label + ")"
	}
	if ids.MaxName > 0 && utf8.RuneCountInString(name) > ids.MaxName {
		name = string([]rune(name)[:ids.MaxName])
	}
	return Identity{Name: name, Avatar: ids.avatar(u.Avatar)}
}

// Label is where u is from: the host of its network, for a remote user,
// as ext.remote says, which only the server writes, or else Local.
func (ids Identities) Label(u apron.User) string {
	if origin, _ := remote.Of(u.Ext); origin.Server != "" {
		if host := remote.DisplayHost(origin.Server); host != "" {
			return host
		}
	}
	return ids.Local
}

// avatar is the https: URL of the avatar, or "".
func (ids Identities) avatar(avatar string) string {
	if ids.Rehost != nil && avatar != "" {
		avatar = ids.Rehost(avatar)
	}
	parsed, err := url.Parse(avatar)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	return avatar
}

// SafeName is a name to show on a network: without control or invisible
// characters (zero-width spaces and joiners, bidirectional controls, and
// the like), with which a name could pass for another's, its spaces
// collapsed, and without a leading @ or #, which some networks read as a
// mention or a channel.
func SafeName(name string) string {
	var b strings.Builder
	space := false
	for _, r := range name {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || !unicode.IsPrint(r):
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	return strings.TrimLeft(b.String(), "@#")
}
