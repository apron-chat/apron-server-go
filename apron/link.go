package apron

import (
	"fmt"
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

// LinkScheme is the scheme of a link's apron: form, apron:?server=…&room=…,
// which servers' commands and configuration may use for a link with a
// token, such as a trusted federation link's invite: it goes to admins and
// servers, not to apps, which open the https form.
const LinkScheme = "apron:"

// Apron writes l in the apron: form: apron:? and l's keys as URL does.
func (l Link) Apron() string {
	_, pairs, _ := strings.Cut(l.URL(""), "#")
	return LinkScheme + "?" + pairs
}

// ParseLink reads a link of Appendix A.4 in either form: the https form,
// any page with the keys in its fragment, such as LinkPage's, or the
// apron: form. Spaces around it, and the backticks of a code span or the
// angle brackets that may enclose it, are left out. Keys it does not know
// are ignored. It fails for text that is neither form, or that has no key.
func ParseLink(text string) (Link, error) {
	text = strings.Trim(strings.TrimSpace(text), "`<>")
	var pairs string
	if rest, ok := strings.CutPrefix(text, LinkScheme); ok {
		pairs = strings.TrimPrefix(rest, "?")
	} else if page, fragment, ok := strings.Cut(text, "#"); ok && strings.HasPrefix(page, "https://") {
		pairs = fragment
	} else {
		return Link{}, fmt.Errorf("apron: %q is no link: it is neither https://…#server=… nor apron:?server=…", text)
	}
	values, err := url.ParseQuery(pairs)
	if err != nil {
		return Link{}, fmt.Errorf("apron: %q is no link: %w", text, err)
	}
	l := Link{
		Server: values.Get("server"), Room: values.Get("room"), Message: values.Get("message"),
		User: values.Get("user"), Token: values.Get("token"), State: values.Get("state"),
	}
	if l == (Link{}) {
		return Link{}, fmt.Errorf("apron: %q is no link: it has no keys", text)
	}
	return l, nil
}
