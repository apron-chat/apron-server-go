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
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
)

// /users online shows admins who of a room's members is connected now, and
// with what: each such user's connections, with the client each named in its auth
// request's agent (§3.2), the site it was opened from (Origin), how it signed in
// (naming its device token), when it connected and last sent a request,
// and whether anyone is attending it (§4.5); and each user's device tokens
// by name, and push registrations and webhooks by count. It reads only what
// the server holds in memory, and stores nothing.
const (
	// maxAgentRunes bounds what a connection keeps of its auth agent,
	// which the client chooses.
	maxAgentRunes = 128
	// maxOriginRunes bounds the Origin /users online shows of a
	// connection, which the server's origin check reads only the scheme
	// and host of.
	maxOriginRunes = 256
	// usersListMax bounds the users /users online lists.
	usersListMax = 500
	// usersNoticeBytes bounds the text of each of /users online's
	// notices, which hold whole lines.
	usersNoticeBytes = 16 << 10
)

// clientString is a client's string as /users online shows it: on one line,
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

// shortDuration is how long ago, as /users online says it: its largest two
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

// signInMethod names how a connection signed in, for /users online: the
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

// onlineLineLocked describes the connection for /users online; devices are
// its user's device tokens, by key.
func (c *client) onlineLineLocked(now time.Time, devices map[[32]byte]string) string {
	var parts []string
	switch {
	case c.session != nil:
		parts = append(parts, "in process")
	case c.agent != "":
		parts = append(parts, "agent: "+codeSpan(clientString(c.agent, maxAgentRunes)))
	default:
		parts = append(parts, "no agent")
	}
	if c.origin != "" {
		parts = append(parts, "from "+codeSpan(clientString(c.origin, maxOriginRunes)))
	}
	switch {
	case c.grant != nil:
		parts = append(parts, "via webhook token")
	case c.method != "":
		via := "via " + plainMarkdown(c.method)
		// A device token stays the connection's through a later sign-in
		// (sessions.go), which named its own method.
		if name, ok := devices[c.device]; ok && c.method == "device token" {
			via += " (" + plainMarkdown(name) + ")"
		}
		parts = append(parts, via)
	}
	if !c.connectedAt.IsZero() {
		parts = append(parts, "connected "+shortDuration(now.Sub(c.connectedAt))+" ago")
	}
	if last := c.lastRequest.Load(); last != 0 {
		parts = append(parts, "last request "+shortDuration(now.Sub(time.Unix(0, last)))+" ago")
	}
	if c.idle {
		parts = append(parts, "idle")
	}
	return "  - " + strings.Join(parts, ", ")
}

// usersCommand answers /users online with ~private notices that list the
// members of r connected now, each with their connections
// (onlineLineLocked), by user_id.
func (s *Server) usersCommand(c *client, r *roomState, _ *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	if !c.user.hasRole(RoleAdmin) {
		return apron.CommandResult{}, &Error{Code: CodeDenied, Message: "Only an admin can list a room's users"}
	}
	if args != "online" {
		return apron.CommandResult{}, invalidParams("Usage: /users online")
	}
	now := time.Now()
	byUser := map[*userState][]*client{}
	for peer := range s.clients {
		// A webhook call's answer is no connection of its user's.
		if !peer.answer && peer.user != nil && peer.user.joined[r.ID()] != nil {
			byUser[peer.user] = append(byUser[peer.user], peer)
		}
	}
	if len(byUser) == 0 {
		c.enqueue(privateNotice(r.ID(), "No one in this room is online."))
		return apron.CommandResult{}, nil
	}
	users := make([]*userState, 0, len(byUser))
	connections := 0
	for u, clients := range byUser {
		users = append(users, u)
		connections += len(clients)
		slices.SortFunc(clients, func(a, b *client) int { return a.connectedAt.Compare(b.connectedAt) })
	}
	slices.SortFunc(users, func(a, b *userState) int { return cmp.Compare(a.id, b.id) })

	lines := []string{fmt.Sprintf("**%s of this room online**, %s:", plural(len(users), "member"), plural(connections, "connection"))}
	for _, u := range users[:min(len(users), usersListMax)] {
		var kind []string
		switch {
		case u.Bot:
			kind = append(kind, "bot")
		case !u.Account():
			kind = append(kind, "guest")
		}
		kind = append(kind, u.roles...)
		for i := range kind {
			kind[i] = plainMarkdown(kind[i])
		}
		keys, held := s.devices.Of(u)
		devices := make(map[[32]byte]string, len(keys))
		if len(held) > 0 {
			names := make([]string, len(held))
			for i, d := range held {
				names[i] = plainMarkdown(d.Name)
				devices[keys[i]] = d.Name
			}
			kind = append(kind, "devices: "+strings.Join(names, ", "))
		}
		pushes, hooks := 0, 0
		for _, registration := range s.pushes.Of(u.id) {
			switch {
			case registration.Kind == push.Webhook:
				hooks++
			case registration.Live(now):
				pushes++
			}
		}
		if pushes > 0 {
			kind = append(kind, fmt.Sprintf("push: %d", pushes))
		}
		if hooks > 0 {
			kind = append(kind, fmt.Sprintf("webhooks: %d", hooks))
		}
		line := "- " + plainMarkdown(cmp.Or(u.Name, u.id)) + " (`@" + strings.ReplaceAll(u.id, "`", "'") + "`)"
		if len(kind) > 0 {
			line += ", " + strings.Join(kind, ", ")
		}
		lines = append(lines, line)
		for _, peer := range byUser[u] {
			lines = append(lines, peer.onlineLineLocked(now, devices))
		}
	}
	if len(users) > usersListMax {
		// A paragraph of its own, not a continuation of the last line.
		lines = append(lines, "", fmt.Sprintf("…and %d more not listed.", len(users)-usersListMax))
	}
	// One batch takes one slot of the connection's queue, however many
	// notices it holds.
	var notices []any
	var notice []string
	size := 0
	for _, line := range lines {
		if len(notice) > 0 && size+1+len(line) > usersNoticeBytes {
			notices = append(notices, privateNotice(r.ID(), strings.Join(notice, "\n")))
			notice, size = nil, 0
		}
		if len(notice) > 0 {
			size++
		}
		size += len(line)
		notice = append(notice, line)
	}
	c.enqueueBatch(append(notices, privateNotice(r.ID(), strings.Join(notice, "\n")))...)
	return apron.CommandResult{}, nil
}

// plural is n and noun, plural unless n is 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
