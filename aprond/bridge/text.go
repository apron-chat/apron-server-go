package bridge

import (
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
)

// What a message is, on networks that differ: one that limits its
// length, one without replies to a message it has no copy of, one
// without edits, and one that calls something an edit that is none.

// Split cuts text into parts of at most max bytes each, for a network
// that limits a message's length, such as IRC's lines, or Slack's 4,000
// characters, which bytes never exceed: each at the last line break that
// fits, else the last space, else a character's end. The breaks a part is
// cut at are left out, and no part is empty, but for text that is. A
// bridge sends each part, and records each one's ID against the message
// (Outbox.Post), so that its edits and deletion reach every part. max 0
// or less is no limit.
func Split(text string, max int) []string {
	if max <= 0 || len(text) <= max {
		return []string{text}
	}
	var parts []string
	for len(text) > max {
		cut := strings.LastIndexByte(text[:max+1], '\n')
		if cut <= 0 {
			cut = strings.LastIndexByte(text[:max+1], ' ')
		}
		next := cut + 1
		if cut <= 0 {
			cut = max
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			if cut == 0 { // a character longer than max
				_, cut = utf8.DecodeRuneInString(text)
			}
			next = cut
		}
		if part := strings.TrimRight(text[:cut], " \n"); part != "" {
			parts = append(parts, part)
		}
		text = strings.TrimLeft(text[next:], "\n")
	}
	if text = strings.TrimRight(text, " \n"); text != "" || len(parts) == 0 {
		parts = append(parts, text)
	}
	return parts
}

// maxQuoted bounds what Quote quotes of the message replied to, in
// characters.
const maxQuoted = 100

// Quote is the text of a reply, for a network that has no copy of the
// message it replies to, parent, so that it cannot reply to it there,
// such as one from before the bridge: the first line of parent, cut short,
// quoted with the name of its author, which Identities gives, above
// text. On a network without replies at all, such as IRC, a bridge
// quotes each.
func Quote(parent apron.Message, author, text string) string {
	quoted, _, more := strings.Cut(strings.TrimSpace(parent.Body.Text), "\n")
	if parent.Deleted {
		quoted = "a deleted message"
	}
	if runes := []rune(quoted); len(runes) > maxQuoted {
		quoted, more = string(runes[:maxQuoted]), true
	}
	if more {
		quoted += "…"
	}
	return "> " + author + ": " + quoted + "\n" + text
}

// EditSuffix ends an edit that a bridge sends as a new message, on a
// network without edits, such as IRC: the message's new text, then
// EditSuffix, so that it is read as a correction, not as more.
const EditSuffix = " (edited)"

// Unchanged reports whether an edit leaves a message's text as it was,
// ignoring the spaces it starts and ends with, such as one of Slack's
// message_changed events for a link's preview, or an edit here of a
// message's embeds alone: a bridge sends no such edit on, which would
// show the network, or the room, an edit of nothing.
func Unchanged(before, after string) bool {
	return strings.TrimSpace(before) == strings.TrimSpace(after)
}

// Mentions in text, for a bridge that translates text into its
// network's markup, whose users have other IDs there (PROTOCOL.md Appendix
// A.3). Trusted federation does not: it maps the IDs of mentions, and
// leaves text as its author wrote it, which clients, and bridges, read
// relative to the author's server (apron/ext/remote's Mentioned).

// idChar reports a character an ID after a prefix may hold (Appendix
// A.3): [A-Za-z0-9_.+@:-].
func idChar(r byte) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.IndexByte("_.+@:-", r) >= 0
}

// idEdge reports a character an ID starts and ends with: a letter, a
// digit, or _.
func idEdge(r byte) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_'
}

// MapMentions is text with each @id replaced by what mapUser returns for
// its ID, when it reports true: such as the network's form of the user
// the @id mentions, <@U0456> on Slack, which apron/ext/remote's
// Mentioned reads, relative to the author's server. An @id that mapUser
// leaves stays as it is, and so do a role (@&), and code in Markdown text
// (markdown): a code span, or a fenced block, from a run of backticks to
// the next run of as many. The @ids are Appendix A.3's: the prefix is not
// preceded by a letter or a digit, and the ID is the longest run of ID
// characters that starts and ends with a letter, a digit, or _.
func MapMentions(text string, markdown bool, mapUser func(id string) (string, bool)) string {
	if !strings.Contains(text, "@") {
		return text
	}
	var out strings.Builder
	previous := rune(-1)
	for i := 0; i < len(text); {
		if markdown && text[i] == '`' {
			end := codeEnd(text, i)
			out.WriteString(text[i:end])
			previous, i = '`', end
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if r != '@' || previous >= 0 && (unicode.IsLetter(previous) || unicode.IsDigit(previous)) {
			out.WriteString(text[i : i+size])
			previous = r
			i += size
			continue
		}
		start := i + size
		end := start
		for end < len(text) && idChar(text[end]) {
			end++
		}
		for end > start && !idEdge(text[end-1]) {
			end--
		}
		id := text[start:end]
		mapped, ok := "", id != "" && idEdge(id[0])
		if ok {
			mapped, ok = mapUser(id)
		}
		if !ok {
			out.WriteByte('@')
			previous = '@'
			i = start
			continue
		}
		out.WriteString(mapped)
		previous = rune(text[end-1])
		i = end
	}
	return out.String()
}

// codeEnd is the end of the code that starts at the run of backticks at
// i: past the next run of as many, or past the run alone without one.
func codeEnd(text string, i int) int {
	n := len(text[i:]) - len(strings.TrimLeft(text[i:], "`"))
	for j := i + n; j < len(text); {
		if text[j] != '`' {
			j++
			continue
		}
		run := len(text[j:]) - len(strings.TrimLeft(text[j:], "`"))
		if run == n {
			return j + run
		}
		j += run
	}
	return i + n
}

// LinkValue escapes a value of a link of Appendix A.4: : and / and the
// unreserved characters stay as they are.
func LinkValue(value string) string {
	return strings.NewReplacer("%3A", ":", "%2F", "/").Replace(url.QueryEscape(value))
}

// A Mentioner finds whom text from a network mentions, by a convention of
// the network's: such as Appendix A.3's @ids (AtMentions), or IRC's
// people addressing one another as "bob: ...". user is the bridge's own
// way to find a user here by what the text names them, in its network's
// terms, and reports whether it knows them. A Mentioner returns their
// user_ids, each once, which the bridge posts as the message's mentions
// (aprond.Mention), and leaves text as it is: trusted federation reads
// text relative to its author's origin, and maps only mentions. A bridge
// with none mentions no one, as irc-bridge does: a convention is a
// network's guess, so each bridge chooses its own.
type Mentioner func(text string, user func(name string) (userID string, ok bool)) []string

// AtMentions is the Mentioner of @ids, Appendix A.3's, as MapMentions
// finds them in plain text: the name is the ID after @.
func AtMentions(text string, user func(name string) (string, bool)) []string {
	var mentions []string
	MapMentions(text, false, func(id string) (string, bool) {
		if userID, ok := user(id); ok && !slices.Contains(mentions, userID) {
			mentions = append(mentions, userID)
		}
		return "", false
	})
	return mentions
}
