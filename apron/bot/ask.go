package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/feed"
)

// AskOptions configure Ask.
type AskOptions struct {
	// Choices are the answers Ask takes: a reply whose text is one of
	// them, whatever its case and the space around it, or a reaction with
	// one of them, such as "👍". The question then ends with them, for the
	// person to choose from. None takes any reply.
	Choices []string
	// From are the user_ids of those whose answer counts. None is anyone
	// but the bot itself and other bots (the bot role, §3.3.4).
	From []string
}

// Answer is the answer Ask waited for.
type Answer struct {
	// Choice is the choice the answer made, or, with no choices, "".
	Choice string
	// Message is the reply that answered, or the zero Message for a
	// reaction.
	Message apron.Message
	// From is who answered, a recorded user object (§3.3.1).
	From apron.User
}

// ErrNoChoice is the error of a question with a choice that is empty.
var ErrNoChoice = errors.New("bot: a choice is empty")

// ErrNotPosted is the error of a question the server saved no message
// for, such as one with an empty body, which nobody can reply to.
var ErrNotPosted = errors.New("bot: the question was not posted")

// Ask posts a question, and waits until someone answers it, as ctx lasts:
// with a reply to it, or, if it has choices, a reaction with one, from
// one of AskOptions.From. Its result is the first answer that counts,
// which also reaches the handlers as any message does. It never answers
// with what arrived before the question was posted.
//
// A handler that asks waits for a person, as Options.OnMessage says not
// to: it asks on a goroutine of its own.
//
//	go func() {
//		answer, err := b.Ask(ctx, apron.MessageParams{RoomID: m.RoomID, Body: apron.Body{Text: "Deploy v1.2?"}},
//			bot.AskOptions{Choices: []string{"yes", "no"}, From: []string{m.From.UserID}})
//		if err == nil && answer.Choice == "yes" {
//			deploy(ctx)
//		}
//	}()
func (b *Bot) Ask(ctx context.Context, p apron.MessageParams, o AskOptions) (Answer, error) {
	if slices.Contains(o.Choices, "") {
		return Answer{}, ErrNoChoice
	}
	if len(o.Choices) > 0 {
		p.Body.Text = strings.TrimRight(p.Body.Text, " \n") + "\n\nReply with one of: " + strings.Join(o.Choices, ", ")
	}
	w := &waiter{b: b, options: o, answer: make(chan Answer, 1)}
	b.asking.Lock()
	b.waiters[w] = struct{}{}
	b.asking.Unlock()
	defer func() {
		b.asking.Lock()
		delete(b.waiters, w)
		b.asking.Unlock()
	}()
	result, err := b.Post(ctx, p)
	if err != nil {
		return Answer{}, err
	}
	if result.MessageID == 0 {
		return Answer{}, ErrNotPosted
	}
	w.asked(result.MessageID)
	select {
	case a := <-w.answer:
		return a, nil
	case <-ctx.Done():
		return Answer{}, ctx.Err()
	case <-b.ctx.Done():
		return Answer{}, apron.ErrClosed
	}
}

// waiter is an Ask that waits for its answer.
type waiter struct {
	b       *Bot
	options AskOptions
	answer  chan Answer

	mu sync.Mutex
	// id is the question's message_id, 0 until it is posted; early are
	// the records that arrived before then, which may answer it.
	id    apron.LogID
	early []feed.Event
}

// maxEarly bounds the records a waiter holds while its question posts.
const maxEarly = 256

// offer offers what the feed read to each Ask.
func (b *Bot) offer(ev feed.Event) {
	if ev.Message == nil && ev.Reactions == nil {
		return
	}
	b.asking.Lock()
	defer b.asking.Unlock()
	for w := range b.waiters {
		w.offer(ev)
	}
}

func (w *waiter) offer(ev feed.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.id == 0 {
		if len(w.early) < maxEarly {
			w.early = append(w.early, ev)
		}
		return
	}
	w.match(ev)
}

// asked sets the question's message_id, and offers the records that
// arrived before it.
func (w *waiter) asked(id apron.LogID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.id = id
	for _, ev := range w.early {
		w.match(ev)
	}
	w.early = nil
}

// match answers the question with ev, if it does.
func (w *waiter) match(ev feed.Event) {
	if m := ev.Message; m != nil && m.IsNew() && m.RepliesTo(w.id) && w.counts(m.From) {
		if len(w.options.Choices) == 0 {
			w.give(Answer{Message: *m, From: m.From})
			return
		}
		text := strings.TrimSpace(m.Body.Text)
		for _, choice := range w.options.Choices {
			if strings.EqualFold(text, choice) {
				w.give(Answer{Choice: choice, Message: *m, From: m.From})
				return
			}
		}
	}
	if r := ev.Reactions; r != nil && r.MessageID == w.id {
		for _, reaction := range r.Reactions {
			if !w.counts(reaction.From) {
				continue
			}
			for _, choice := range w.options.Choices {
				if slices.Contains(reaction.Emojis, choice) {
					w.give(Answer{Choice: choice, From: reaction.From})
					return
				}
			}
		}
	}
}

// counts reports whether an answer from u counts.
func (w *waiter) counts(u apron.User) bool {
	if len(w.options.From) > 0 {
		return slices.Contains(w.options.From, u.UserID)
	}
	return u.UserID != w.b.UserID() && !slices.Contains(u.Roles, "bot")
}

// give answers the question, unless it has its answer already.
func (w *waiter) give(a Answer) {
	select {
	case w.answer <- a:
	default:
	}
}
