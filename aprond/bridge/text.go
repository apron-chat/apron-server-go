package bridge

import (
	"strings"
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
