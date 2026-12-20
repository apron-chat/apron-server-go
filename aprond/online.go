package aprond

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
)

// /list-online shows admins who is connected now, and with what: each
// signed-in user's connections, with the client each named in its auth
// request's agent (§3.2), the User-Agent header of its WebSocket request,
// the site it was opened from (Origin), how it signed in, when it
// connected, and whether anyone is attending it (§4.5). It reads only what
// the server keeps of its open connections, and stores nothing.
const (
	// maxAgentRunes and maxUserAgentRunes bound what a connection keeps
	// of its auth agent and its User-Agent header, which the client
	// chooses.
	maxAgentRunes     = 128
	maxUserAgentRunes = 256
	// listOnlineNoticeBytes bounds the text of each of /list-online's
	// notices, which hold whole lines.
	listOnlineNoticeBytes = 16 << 10
)

// clientString is a client's string as /list-online shows it: on one line,
// with control, line separator, and bidirectional formatting characters
// as spaces, at most max runes, and trimmed.
func clientString(value string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range value {
		if n == max {
			break
		}
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Bidi_Control, r) {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// plainMarkdown is text shown on one line of a Markdown notice as it was
// written: markdown's punctuation, & included, is escaped, so that a name
// or a client's string starts no list, link, or emphasis.
func plainMarkdown(text string) string {
	var b strings.Builder
	for _, r := range clientString(text, len(text)) {
		if strings.ContainsRune("\\`*_[]<>#~|&", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// shortDuration is how long ago, as /list-online says it: its largest two
// units, such as "2d 3h", "5m", or "12s".
func shortDuration(d time.Duration) string {
	d = max(d, 0).Truncate(time.Second)
	days, hours, minutes, seconds := d/(24*time.Hour), d%(24*time.Hour)/time.Hour, d%time.Hour/time.Minute, d%time.Minute/time.Second
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	}
	return fmt.Sprintf("%ds", seconds)
}

// signInMethod names how a connection signed in, for /list-online: the
// token it presented, or else the scheme that proved it.
func signInMethod(scheme string, with signInWith) string {
	switch {
	case with.service != [32]byte{}:
		return "service token"
	case with.device != [32]byte{}:
		return "device token"
	case with.session != [32]byte{} && !with.issue:
		return "session token"
	}
	return scheme
}

// onlineLineLocked describes the connection for /list-online.
func (c *client) onlineLineLocked(now time.Time) string {
	var parts []string
	switch {
	case c.session != nil:
		parts = append(parts, "in process")
	case c.agent != "":
		parts = append(parts, "agent: "+plainMarkdown(c.agent))
	default:
		parts = append(parts, "no agent")
	}
	if c.userAgent != "" {
		parts = append(parts, "user agent: "+plainMarkdown(c.userAgent))
	}
	if c.origin != "" {
		parts = append(parts, "from "+plainMarkdown(c.origin))
	}
	switch {
	case c.grant != nil:
		parts = append(parts, "via webhook token")
	case c.method != "":
		parts = append(parts, "via "+plainMarkdown(c.method))
	}
	if !c.connectedAt.IsZero() {
		parts = append(parts, "connected "+shortDuration(now.Sub(c.connectedAt))+" ago")
	}
	if c.idle {
		parts = append(parts, "idle")
	}
	return "  - " + strings.Join(parts, ", ")
}

// listOnlineCommand answers /list-online with ~private notices that list
// the users connected now, each with their connections (onlineLineLocked),
// by user_id, and how many connections have not signed in.
func (s *Server) listOnlineCommand(c *client, r *roomState, _ *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	if !c.user.hasRole(RoleAdmin) {
		return apron.CommandResult{}, &Error{Code: CodeDenied, Message: "Only an admin can list who is online"}
	}
	if args != "" {
		return apron.CommandResult{}, invalidParams("Usage: /list-online")
	}
	now := time.Now()
	byUser := map[*userState][]*client{}
	pending := 0
	for peer := range s.clients {
		switch {
		case peer.answer:
			// A webhook call's answer is no connection of its user's.
		case peer.user == nil:
			pending++
		default:
			byUser[peer.user] = append(byUser[peer.user], peer)
		}
	}
	users := make([]*userState, 0, len(byUser))
	connections := 0
	for u, clients := range byUser {
		users = append(users, u)
		connections += len(clients)
		slices.SortFunc(clients, func(a, b *client) int { return a.connectedAt.Compare(b.connectedAt) })
	}
	slices.SortFunc(users, func(a, b *userState) int { return cmp.Compare(a.id, b.id) })

	lines := []string{fmt.Sprintf("**%s online**, %s:", plural(len(users), "user"), plural(connections, "connection"))}
	for _, u := range users {
		var kind []string
		switch {
		case u.Bot:
			kind = append(kind, "bot")
		case !u.Account():
			kind = append(kind, "guest")
		}
		kind = append(kind, u.roles...)
		line := "- " + plainMarkdown(cmp.Or(u.Name, u.id)) + " (`@" + strings.ReplaceAll(u.id, "`", "'") + "`)"
		if len(kind) > 0 {
			line += ", " + plainMarkdown(strings.Join(kind, ", "))
		}
		lines = append(lines, line)
		for _, peer := range byUser[u] {
			lines = append(lines, peer.onlineLineLocked(now))
		}
	}
	if pending > 0 {
		lines = append(lines, "", plural(pending, "connection")+" not signed in.")
	}
	var notice []string
	size := 0
	for _, line := range lines {
		if len(notice) > 0 && size+1+len(line) > listOnlineNoticeBytes {
			c.enqueue(privateNotice(r.ID(), strings.Join(notice, "\n")))
			notice, size = nil, 0
		}
		if len(notice) > 0 {
			size++
		}
		size += len(line)
		notice = append(notice, line)
	}
	c.enqueue(privateNotice(r.ID(), strings.Join(notice, "\n")))
	return apron.CommandResult{}, nil
}

// plural is n and noun, plural unless n is 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
