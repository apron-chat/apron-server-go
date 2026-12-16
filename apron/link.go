package apron

import (
	"net/url"
	"strings"
)

// LinkPage is Apron's link page, which offers the apps a link of Appendix
// A.4 can open in: a server's own page for a browser that opens it, such
// as with Link{Server: address}.URL(LinkPage).
const LinkPage = "https://link.apron.chat/"

// Link is a link of Appendix A.4, which refers to a server, or to a room,
// message, or user on one, so that any client can open it. Empty keys are
// left out.
type Link struct {
	Server  string // the server's address, such as wss://chat.example/ws (§1)
	Room    string // a room_id, also of a thread
	Message string // a message_id in Room
	User    string // a user_id; with Room, of a member of that room
	Token   string // an invite or a sign-in token; only servers write it
	State   string // with a sign-in token, the state of its proposal
}

// URL writes l in the https form, after page, such as LinkPage: page
// without its fragment, then # and l's keys as
// application/x-www-form-urlencoded pairs, with : and / left as they are.
func (l Link) URL(page string) string {
	page, _, _ = strings.Cut(page, "#")
	var b strings.Builder
	b.WriteString(page)
	b.WriteByte('#')
	first := true
	for _, kv := range [...][2]string{
		{"server", l.Server}, {"room", l.Room}, {"message", l.Message},
		{"user", l.User}, {"token", l.Token}, {"state", l.State},
	} {
		if kv[1] == "" {
			continue
		}
		if !first {
			b.WriteByte('&')
		}
		first = false
		b.WriteString(kv[0])
		b.WriteByte('=')
		b.WriteString(linkValue(kv[1]))
	}
	return b.String()
}

// linkValue escapes a value of a link of Appendix A.4, as a value of
// application/x-www-form-urlencoded with : and / left as they are.
func linkValue(value string) string {
	return strings.NewReplacer("%3A", ":", "%2F", "/").Replace(url.QueryEscape(value))
}
