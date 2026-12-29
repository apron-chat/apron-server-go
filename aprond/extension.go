package aprond

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	emojiext "github.com/apron-chat/apron-server-go/apron/ext/emoji"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/server/commands"
	"github.com/apron-chat/apron-server-go/aprond/internal/messages"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/internal/auth/email"
)

// Extension adds features to a Server without forking it: commands, request
// methods, HTTP routes, capabilities, message filters, bots, sign-in, and
// reactions to what is logged. Put extensions in Config.Extensions; Open
// calls Init on each, in order, once the stored state is restored and before
// the server serves anything, and fails if one returns an error.
//
// Init registers the extension's features with its Registrar, which works
// only during Init. The Registrar's Host is the extension's handle on the
// server for as long as it runs: keep it, not the Registrar.
//
// Extension code never runs while the server holds its lock, so a callback
// may call any Host, Actor, Bot, or Session method. A callback that runs for a
// request, such as a command, method, or filter, delays that request's
// connection until it returns, and gets a context that is canceled when the
// connection closes; long work belongs in Host.Go.
//
// An extension with settings has a method Flags() any that returns a
// pointer to them: a struct of options tagged as aproncmd reads them
// (aproncmd.Configurable), such as `long:"days" default:"3"`. Settings are
// plain values, never pointers. aproncmd sets each from the command line
// or the config file, zero too, or else to its default; when a program or
// a test sets them in Go, Open gives each that is zero its default. So in
// Go a setting's zero is its default, and a setting whose zero is a choice
// of its own, such as a limit where 0 means none, gives that choice a
// value of its own for Go, such as Unlimited or None, which the extension
// reads as it reads zero.
type Extension interface {
	// Name is the extension's name: lowercase letters, digits, and dashes,
	// starting with a letter, such as "weather". It names the extension's
	// capability (ext:weather), its data in ext (EXTENSIONS.md), its
	// request methods (weather.forecast), and the values it keeps. Two
	// extensions of a name are an error. An extension named after one the
	// server still implements itself, account or emoji, replaces it: the
	// server turns its own off, its capability, data, methods, commands,
	// and routes, and Open logs that it did. "oauth", external sign-in's,
	// is refused.
	Name() string
	// Init registers the extension's features.
	Init(r *Registrar) error
}

var extensionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// builtinExtensions are the extensions the server implements itself, each
// unless an extension of the same name replaces it (Extension.Name).
var builtinExtensions = []string{accountExt, emojiext.Key}

// replacedBuiltins are the names of builtinExtensions that extensions
// take.
func replacedBuiltins(extensions []Extension) map[string]bool {
	replaced := make(map[string]bool)
	for _, extension := range extensions {
		if name := extension.Name(); slices.Contains(builtinExtensions, name) {
			replaced[name] = true
		}
	}
	return replaced
}

// Without is an extension that registers nothing, named name: put it in
// Config.Extensions to turn off the extension of that name the server
// implements itself, such as Without("emoji"), as any extension of that
// name replaces it (Extension.Name). It gives way to another extension of
// its name, which replaces the server's own as well.
// ext.DefaultsWithout (package aprond/ext) adds it for those names.
func Without(name string) Extension { return without(name) }

type without string

func (w without) Name() string          { return string(w) }
func (without) Init(r *Registrar) error { return nil }

// builtin reports whether the server implements ext:name itself: name is
// one of builtinExtensions, and no extension replaces it.
func (s *Server) builtin(name string) bool { return !s.replaced[name] }

// Values of an extension's settings for Go, where a setting's zero means
// its default (Extension), that say what zero says on the command line or
// in the config file. An extension reads them as it reads zero, such as
// with limit <= 0 or max(days, 0).
const (
	// Unlimited is the value of a limit that means no limit.
	Unlimited = -1
	// None is the value of an amount that means none, zero.
	None = -1
)

// Roles the server gives meaning to (§3.3.4). Config.Roles grants them, and
// so may external sign-in; extensions may define others.
const (
	// RoleAdmin may set the server's profile with /server, replace and
	// remove any custom emoji, and remove people from rooms.
	RoleAdmin = "admin"
	// RoleModerator may remove people from rooms.
	RoleModerator = "moderator"
	// RoleBot marks an extension's bot (Registrar.Bot).
	RoleBot = "bot"
	// RoleGuest marks a guest (§3.2) where its tier shows it
	// (TierOptions.Roles), as lobby mode's guests are marked; no guest
	// shows it without a policy. Nothing may grant it, and no account
	// shows it.
	RoleGuest = "guest"
)

// Host is an extension's handle on its server, valid for as long as the
// server runs.
//
// A Host method that takes a context returns once its change is stored
// (Sync), such as Invite, SetScope, and RevokeInvitation, as do a Bot's
// IssueToken, RotateToken, and RevokeToken; one that does not applies its
// change at once, and the store has it by the next Sync, such as
// Store().Put, RoomNotice, and Advertise. A Bot's or a Session's requests,
// such as Post and Join, which take a context of the request's, return
// with the server's answer, as a client's requests do: the change is
// made, and stored in the background.
//
// Each callback an extension registers runs either in the path of the
// request it is for, which waits for it, with a context canceled when the
// request's connection closes (Command, Method, FilterMessage,
// PrepareSave, FilterProfile, Handle, ExternalSignIn), or on a goroutine
// of its own, which never runs two of its calls at once, with a context
// canceled at Shutdown (OnEvent, OnEventFrom, Follow, OnHistory, Host.Go).
type Host struct {
	s      *Server
	name   string
	logger *slog.Logger

	// acting is what the extension keeps for acting as its bots, the
	// Actors and the principal connections of the extension itself; each
	// of its links keeps its own (principal.go).
	acting *actingPool
	// partitioned is the extension's FollowBy, nil for none.
	partitioned *partitioned
	// resealed is done once the extension's secrets are sealed with the
	// first key (Secrets.reseal).
	resealed sync.Once
}

// Registrar registers an extension's features during its Init. Its methods
// panic once Init has returned; keep its Host instead, which it embeds.
type Registrar struct {
	*Host
	// errs collects registration errors, which Open returns.
	errs      []error
	done      atomic.Bool
	following bool
}

// initExtensions runs each extension's Init, in order.
func (s *Server) initExtensions(extensions []Extension) error {
	for _, name := range s.config.Delegation {
		if !slices.ContainsFunc(extensions, func(e Extension) bool { return e.Name() == name }) {
			return fmt.Errorf("Config.Delegation names %q, which is no extension of the server's (aprond --delegation)", name)
		}
	}
	all := extensions
	extensions = slices.DeleteFunc(slices.Clone(all), func(e Extension) bool {
		w, ok := e.(without)
		return ok && slices.ContainsFunc(all, func(other Extension) bool {
			_, off := other.(without)
			return !off && other.Name() == string(w)
		})
	})
	names := make(map[string]bool)
	for _, extension := range extensions {
		name := extension.Name()
		switch {
		case !extensionNamePattern.MatchString(name):
			return fmt.Errorf("extension %q: a name is lowercase letters, digits, and dashes, starting with a letter", name)
		case name == "oauth":
			// ext:oauth is external sign-in's, whose routes the server
			// serves with the scheme.
			return fmt.Errorf("extension %q: the server's external sign-in implements ext:oauth", name)
		case names[name]:
			return fmt.Errorf("extension %q is added twice", name)
		}
		names[name] = true
		if s.replaced[name] {
			s.logger.Info("extension "+name+" replaces the server's own ext:"+name, "extension", name)
		}
		h := &Host{s: s, name: name, logger: s.logger.With("extension", name)}
		h.acting = newActingPool(h, extensionPrincipal(name))
		r := &Registrar{Host: h}
		err := extension.Init(r)
		r.done.Store(true)
		if err = errors.Join(append(r.errs, err)...); err != nil {
			return fmt.Errorf("extension %s: %w", name, err)
		}
	}
	return nil
}

// register runs a registration under s.mu, refusing one after Init.
func (r *Registrar) register(what string, add func() error) {
	if r.done.Load() {
		panic(fmt.Sprintf("apron: extension %s registered %s after Init", r.name, what))
	}
	s := r.s
	s.mu.Lock()
	err := add()
	s.unlock()
	if err != nil {
		r.errs = append(r.errs, err)
	}
}

// Name is the extension's name.
func (h *Host) Name() string { return h.name }

// Logger logs with the extension's name.
func (h *Host) Logger() *slog.Logger { return h.logger }

// Context is canceled when the server shuts down.
func (h *Host) Context() context.Context { return h.s.extContext }

// Go runs fn on its own goroutine with a context that Shutdown cancels.
// Shutdown waits for fn to return before it closes the store, so fn may
// keep values as it stops. Once the server is shutting down, Go runs
// nothing and reports false.
func (h *Host) Go(fn func(ctx context.Context)) bool {
	return h.s.goExtension(func() { fn(h.s.extContext) })
}

// goExtension runs fn as extension work, which Shutdown waits for, unless
// the server is closed.
func (s *Server) goExtension(fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.extensionWork.Go(fn)
	return true
}

// requestContext is the context of the request c is processing, which
// callbacks run for it get: canceled when the connection closes.
func (s *Server) requestContext(c *client) context.Context {
	if c.request != nil {
		return c.request
	}
	return s.extContext
}

// protocolError turns an extension's error into a reply: an *Error as it
// is, and anything else, logged, as an internal error.
func (h *Host) protocolError(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		if e != nil {
			return e
		}
		err = errors.New("returned a nil *aprond.Error as its error")
	}
	h.logger.Error("extension failed", "error", err)
	return internalError()
}

func internalError() *Error {
	return &Error{Code: CodeInternalError, Message: "Something went wrong; try again later"}
}

// Command is a command, which people run by sending /Name as a `command`
// request (PROTOCOL.md §4.1), such as /weather <city>: the forms that /help
// and ext:command_list (apron's extensions/ext_command_list.md) show of it,
// each with who may use it, and how each runs. Most commands have one form,
// which the Command's own fields describe. A command of more, such as
// /slowmode <seconds> and /slowmode off, lists them in Forms, each with a
// Run of its own, so that adding a form changes nothing about the others.
type Command struct {
	// Name is what follows the slash: lowercase letters, digits, and
	// dashes. It may not be a command the server has. Names are
	// case-sensitive (ext:command_list): only /name exactly runs it, and
	// /Name is an unknown command.
	Name string
	// Usage, Help, Uses, Requires, Group, Available, Refusal, and Run
	// describe the command's one form, as Form's do. A command with Forms
	// leaves Usage, Help, and Run to its forms, and its Uses and Requires,
	// Group, Available, and Refusal are those of each form that sets none
	// of its own: what all its forms share, such as that moderators may
	// use them in the room they run in.
	Usage, Help    string
	Uses, Requires []string
	Group          string
	Available      func(u User, r Room) bool
	Refusal        string
	Run            func(ctx context.Context, call *CommandCall) (map[string]any, error)
	// Forms are the command's forms, in the order /help shows them, for a
	// command of more than one: one for each fixed word that may follow
	// the name, such as "slowmode off", and one for the name alone, if
	// it runs alone or with arguments, such as /slowmode <seconds>. A
	// command line runs the form with the most fixed words that start its
	// arguments; one that selects no form, such as /poll alone of
	// /poll open and /poll close, is refused as invalid_params, with the
	// forms' usage.
	Forms []Form
	// Unlisted keeps the command out of /help and ext:command_list, while
	// it runs as any other: an alias, or a command people are not meant to
	// find.
	Unlisted bool
}

// Form is one form of a command (Command.Forms): the command's name and
// any fixed words after it, what /help and ext:command_list show of it, who
// may use it, and how it runs.
type Form struct {
	// Name is the words people type after the slash: the command's name,
	// then any fixed word, such as "slowmode off", each one space from the
	// next. "" is the command's name alone.
	Name string
	// Usage and Help describe the form in /help, such as
	// "/weather <city>" and "show the forecast". When Usage starts with
	// the slash and the form's name, then whitespace or nothing, what
	// follows is the form's hint in ext:command_list, such as "<city>",
	// which follows its suggested convention: <value>, [optional], a|b,
	// repeats..., and @user for a mention, its whitespace collapsed. ""
	// is the slash and the name alone. Any other Usage gives the form no
	// hint, /help shows it as written, and Open logs it. Help is its
	// description: plain text on one line, its whitespace collapsed;
	// without it, the form has none.
	Usage, Help string
	// Uses are the fields of the `command` request, besides body.text,
	// that change what the form does, as ext:command_list lists them:
	// FieldRoom when it acts on the room it runs in (CommandCall.Room),
	// and the arguments it reads, FieldReplyTo, FieldMentions, and
	// FieldEmbeds. Requires are those of Uses that the form fails
	// without; Run checks them itself, but FieldRoom: a form that requires
	// it acts only on a room the client names, and one sent without
	// room_id is refused as invalid_params rather than run in the default
	// room.
	Uses, Requires []string
	// Group says who may use the form, for display in ext:command_list:
	// one of the Group constants, or "" to leave it out. It changes
	// nothing about who may use it, which is Available's. Open refuses any
	// other value, on purpose, so that a typo does not reach clients.
	Group string
	// Available reports whether u may use the form in r. The server asks
	// it about the room a command runs in, to refuse the command as denied
	// where it is not, and to list the form in /help; and
	// ext:command_list about each room the user can see, the user's default room
	// room (View) first, until it reports one. So it may be called
	// once for each room the user can see on every listing: keep it cheap
	// and free of side effects. A user who can see no room may use no command; nil makes
	// the form available to everyone else.
	Available func(u User, r Room) bool
	// Refusal is the text of the denied error that refuses the form where
	// Available does not let the user use it, such as which roles may;
	// "" for "You cannot use /<name> here".
	Refusal string
	// Run runs the form. Its replies are notices (CommandCall.Notice,
	// Host.RoomNotice) and the effects of what it does; the result, {} for
	// nil, with nil slices and maps in it as [] and {}, follows them. An
	// *Error, such as CommandCall.UsageError's, refuses the command with
	// its code; any other error is logged and refused as an internal
	// error.
	Run func(ctx context.Context, call *CommandCall) (map[string]any, error)
}

// The fields of a `command` request, besides body.text, that a command
// form may use or require (Form.Uses): room_id, when it acts on the room it
// runs in, and the arguments of §4.1; ext:command_list's (package
// commandlist).
const (
	FieldRoom     = commandlist.FieldRoom
	FieldReplyTo  = commandlist.FieldReplyTo
	FieldMentions = commandlist.FieldMentions
	FieldEmbeds   = commandlist.FieldEmbeds
)

// The groups a command form may name (Form.Group), from the widest to the
// narrowest: who may use it, for display in ext:command_list only (package
// commandlist).
const (
	GroupAll    = commandlist.GroupAll
	GroupGuest  = commandlist.GroupGuest
	GroupMember = commandlist.GroupMember
	GroupRoom   = commandlist.GroupRoom
	GroupRole   = commandlist.GroupRole
	GroupAdmin  = commandlist.GroupAdmin
)

// CommandCall is one run of an extension's command: who ran it, where, and
// with what.
type CommandCall struct {
	// User ran the command in Room: the room the request names, or the
	// user's default room (View) for one without room_id, which the user can
	// see.
	User User
	Room Room
	// Args is the command line after the form's name, trimmed, such as
	// "30" of "/slowmode 30", and "" of "/slowmode off".
	Args string
	// ReplyTo is the message_id the command replied to, 0 for none, and
	// ReplyAuthor the user_id of who wrote that message, as its from names
	// them (§3.5.4): "" for none, and a notice's sender for a notice.
	ReplyTo     apron.LogID
	ReplyAuthor string
	// Mentions are the user_ids the command line mentions (§3.5.5).
	Mentions []string
	// Body is a copy of the command's message body, as the request sent
	// it: its embeds and the members package apron has no field for kept
	// as they arrived, numbers exactly.
	Body apron.Body

	call *commands.Call
}

// Notice sends a ~private notice (Appendix A.1), Markdown, to the connection
// that ran the command, before the command's result.
func (c *CommandCall) Notice(text string) {
	c.call.Notice(text)
}

// UsageError is the error of a command line the form cannot run, for Run
// to return: invalid_params, "Usage: " and the form as /help shows it, then
// detail, if any, such as "Usage: /slowmode <seconds>, at most 3600
// seconds".
func (c *CommandCall) UsageError(detail string) *Error {
	return c.call.UsageError(detail)
}

var commandNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Command adds a command. Its forms' Run run in the path of the command's
// request.
func (r *Registrar) Command(command Command) {
	r.register("a command", func() error {
		if !commandNamePattern.MatchString(command.Name) {
			return fmt.Errorf("command %q: a name is lowercase letters, digits, and dashes", command.Name)
		}
		forms, err := command.forms()
		if err != nil {
			return err
		}
		// Each form takes its hint from Usage, and its Help is collapsed
		// into one line of plain text in /help's Markdown list; the Router
		// checks the fields and the group, as package commands does for
		// any backend. A form's May asks Available, outside s.mu, and the
		// Router refuses the command where it is not available, and a
		// command line that selects no form; Run checks the other fields
		// it requires itself, but room_id, which the Router does. The
		// Router's command runs the Run of the form the line selects.
		runs := make(map[string]func(context.Context, *CommandCall) (map[string]any, error), len(forms))
		listed := make([]commands.Form, len(forms))
		for i, f := range forms {
			name := cmp.Or(f.Name, command.Name)
			if f.Run == nil {
				if len(command.Forms) == 0 {
					return fmt.Errorf("command /%s has no Run", command.Name)
				}
				return fmt.Errorf("command /%s: form %q has no Run", command.Name, name)
			}
			runs[name] = f.Run
			listed[i] = commands.Form{
				Name: f.Name, Usage: f.Usage, Help: f.Help, Group: f.Group,
				Uses: slices.Clone(f.Uses), Requires: slices.Clone(f.Requires), May: available(f.Available), Refusal: f.Refusal,
			}
		}
		h := r.Host
		err = r.s.commands.router.Add(commands.Command{
			Name: command.Name, Forms: listed, Unlisted: command.Unlisted,
			Run: func(ctx context.Context, call *commands.Call) error {
				return h.runCommand(ctx, call, runs[call.Form.Name])
			},
			SkipChecks: commands.CheckRequires,
		})
		if err != nil {
			return err
		}
		// /help shows any Usage that does not start with "/name" and
		// whitespace as written.
		for _, f := range forms {
			name := cmp.Or(f.Name, command.Name)
			if _, ok := commands.ParseUsage(name, f.Usage); !ok && f.Usage != "" {
				r.logger.Warn("a command's Usage does not start with its name, so ext:command_list gives it no hint", "command", name, "usage", f.Usage)
			}
		}
		return nil
	})
}

// forms are the command's forms: its Forms, each with the command's Uses
// and Requires, Group, Available, and Refusal where it sets none of its own, or the
// one form that the command's own fields describe.
func (c Command) forms() ([]Form, error) {
	if len(c.Forms) == 0 {
		return []Form{{
			Usage: c.Usage, Help: c.Help, Uses: c.Uses, Requires: c.Requires,
			Group: c.Group, Available: c.Available, Refusal: c.Refusal, Run: c.Run,
		}}, nil
	}
	if c.Usage != "" || c.Help != "" || c.Run != nil {
		return nil, fmt.Errorf("command /%s has Forms, which have its Usage, Help, and Run", c.Name)
	}
	forms := slices.Clone(c.Forms)
	for i := range forms {
		f := &forms[i]
		if f.Uses == nil && f.Requires == nil {
			f.Uses, f.Requires = c.Uses, c.Requires
		}
		f.Group = cmp.Or(f.Group, c.Group)
		if f.Available == nil {
			f.Available = c.Available
		}
		f.Refusal = cmp.Or(f.Refusal, c.Refusal)
	}
	return forms, nil
}

// available makes a form's Available a commands.Form's May, which reports
// whether the connection's user may use the form in the room roomID, or,
// for "", in some room it can see: fn runs outside s.mu, with copies of the
// user and the rooms made under it.
func available(fn func(u User, r Room) bool) func(ctx context.Context, c *server.Conn, roomID string) bool {
	return func(ctx context.Context, wc *server.Conn, roomID string) bool {
		c, err := clientOf(ctx, wc)
		if err != nil {
			return false
		}
		s := c.server
		s.mu.RLock()
		user := userViewOf(c.user)
		var rooms []Room
		switch {
		case roomID != "":
			rooms = []Room{s.roomViewLocked(s.rooms.Get(roomID))}
		case fn != nil:
			rooms = s.visibleRoomsLocked(c.user)
		case !s.seesARoomLocked(c.user):
			// A user who sees no room can run no command: each runs in a
			// room.
			s.mu.RUnlock()
			return false
		}
		s.mu.RUnlock()
		if fn == nil {
			return true
		}
		return slices.ContainsFunc(rooms, func(r Room) bool { return fn(user, r) })
	}
}

// runCommand runs a form of an extension's command, after the core
// commands' checks (beforeCommand), in the room they checked, unless it has
// gone since: its result, which it renders as an object, goes out as a
// CommandResult, whose Unknown keeps any field of the extension's own, and
// its error as the extension's.
func (h *Host) runCommand(ctx context.Context, call *commands.Call, run func(context.Context, *CommandCall) (map[string]any, error)) error {
	c, err := clientOf(ctx, call.Conn)
	if err != nil {
		return err
	}
	cc, callErr := c.server.commandCall(c, call)
	if callErr != nil {
		return callErr
	}
	var typed apron.CommandResult
	result, runErr := run(ctx, cc)
	if runErr == nil {
		typed, runErr = commandResult(call.Form.Name, result)
	}
	if runErr != nil {
		return replyError(h.protocolError(runErr))
	}
	_ = call.Reply.Send(typed)
	return nil
}

// commandResult is the result of the form name's Run as a CommandResult,
// or the error of one that is none.
func commandResult(name string, result map[string]any) (apron.CommandResult, error) {
	var typed apron.CommandResult
	if result == nil {
		result = map[string]any{}
	}
	encoded, err := encodeResult(result)
	if err != nil {
		return typed, fmt.Errorf("/%s returned a result that is not JSON: %w", name, err)
	}
	if err := json.Unmarshal(encoded, &typed); err != nil {
		return typed, fmt.Errorf("/%s returned a result that is not an object, or embeds that are not embed writes (§4.8.3): %w", name, err)
	}
	return typed, nil
}

// commandCall is the run of an extension's command as aprond sees it, in
// the room the Router's Before checked, unless it has gone since.
func (s *Server) commandCall(c *client, call *commands.Call) (*CommandCall, *Error) {
	body := cloneBody(call.Params.Body)
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.visibleRoomLocked(c.user, call.Params.RoomID)
	if r == nil {
		return nil, invalidParams("Unknown room %q", call.Params.RoomID)
	}
	var replyAuthor string
	if replyID := replyIDOf(call.Params); replyID != "" {
		if m := s.visibleMessageLocked(c.user, replyID); m != nil {
			replyAuthor = m.Owner()
		}
	}
	return &CommandCall{
		User: userViewOf(c.user), Room: s.roomViewLocked(r), Args: call.Rest(), ReplyTo: call.Params.ReplyTo.MessageID,
		ReplyAuthor: replyAuthor, Mentions: slices.Clone(body.Mentions), Body: body, call: call,
	}, nil
}

// MethodCall is one request to an extension's method.
type MethodCall struct {
	// User sent the request.
	User User
	// Params are the request's params object, raw, as it was sent ({}
	// when it had none): the call's own copy, which the extension may
	// keep.
	Params jsontext.Value
}

// decodeOptions match JSON names to Go fields as encoding/json/v2's
// MatchCaseInsensitiveNames does, for the values extensions decode: ignoring
// case, and also underscores and hyphens, so that room_id, RoomID, roomid
// and ROOM-ID all fill a field named room_id. (encoding/json v1 ignored case
// only.)
var decodeOptions = json.MatchCaseInsensitiveNames(true)

// Fields are the params' members, by name: a param of its own is read
// with Get, such as call.Fields().Get("q"), or with a Decoder of them,
// which checks each as the server checks its own (server.Fields.Decoder);
// Decode decodes them all into a struct. A params object that is not one,
// which a request never has, has no fields.
func (m *MethodCall) Fields() server.Fields {
	fields, _ := server.ParseFields(m.Params)
	return fields
}

// Decode decodes the params into a struct, as with encoding/json, or
// returns a CodeInvalidParams error.
func (m *MethodCall) Decode(into any) error {
	if err := json.Unmarshal(m.Params, into, decodeOptions); err != nil {
		return InvalidParams("Invalid params: " + err.Error())
	}
	return nil
}

// MethodFunc answers a request to an extension's method. Its result is
// encoded as the reply's result, {} for nil, with nil slices and maps in it
// as [] and {}, not null; an *Error refuses the request with its code, and
// any other error, or a result that does not encode as JSON, is logged and
// refused as an internal error.
type MethodFunc func(ctx context.Context, call *MethodCall) (any, error)

// Method adds a request method for signed-in users, whose fn runs in the
// path of each request. Its name starts with
// the extension's name and a dot, such as "search.query", so that
// extensions never take each other's or the protocol's methods. Clients
// learn of it from the extension's capability (Advertise).
func (r *Registrar) Method(name string, fn MethodFunc) {
	h := r.Host
	r.register("a method", func() error {
		suffix, ok := strings.CutPrefix(name, h.name+".")
		switch {
		case !ok || suffix == "" || strings.ContainsFunc(suffix, func(r rune) bool { return r <= ' ' }):
			return fmt.Errorf("method %q: a method's name is %s.<name>", name, h.name)
		case fn == nil:
			return fmt.Errorf("method %q has no function", name)
		case h.s.ops[name] != nil:
			return fmt.Errorf("method %q exists already", name)
		}
		h.s.ops[name] = func(s *Server, c *client, r *server.Request, reply server.Reply[any]) *Error {
			s.mu.RLock()
			user := userViewOf(c.user)
			s.mu.RUnlock()
			result, err := fn(s.requestContext(c), &MethodCall{User: user, Params: slices.Clone(r.Params())})
			if err != nil {
				return h.protocolError(err)
			}
			if result == nil {
				result = map[string]any{}
			}
			// The result is encoded now: one that is not JSON is the
			// extension's error, not the connection's, and the reply that
			// deduplication keeps (§1.2) cannot change afterwards.
			encoded, encodeErr := encodeResult(result)
			if encodeErr != nil {
				return h.protocolError(fmt.Errorf("method %s returned a result that is not JSON: %w", name, encodeErr))
			}
			_ = reply.Send(jsontext.Value(encoded))
			return nil
		}
		h.s.registerOp(name, h.s.ops[name])
		return nil
	})
}

// Advertise lists the extension's capability, ext:<name>, in the server
// frame (PROTOCOL.md §3.1), with value, encoded now, under its name in the
// frame's ext unless value is nil. Called after Init, it sends every
// connection a new server frame. A value that does not encode as JSON is
// an error, and changes nothing. The frame of a connection that has not
// signed in, where only some may (frameView), lists it only after
// AdvertisePublic.
func (h *Host) Advertise(value any) error { return h.advertise(value, false) }

// AdvertisePublic is Advertise, and lists the capability also in the
// frame a connection gets before it signs in, which otherwise holds only
// what signing in needs: for a capability that tells nothing of the
// server's people, rooms, or content, such as ext:editors.
func (h *Host) AdvertisePublic(value any) error { return h.advertise(value, true) }

func (h *Host) advertise(value any, public bool) error {
	var encoded jsontext.Value
	if value != nil {
		var err error
		if encoded, err = apron.Marshal(value); err != nil {
			return fmt.Errorf("apron: advertised value: %w", err)
		}
	}
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	s.advertised[h.name] = advertised{encoded, public}
	s.announceServerLocked()
	return nil
}

// advertised is what an extension advertises (Host.Advertise): its value,
// encoded, and whether connections that have not signed in are told.
type advertised struct {
	value  jsontext.Value
	public bool
}

// Config is the server's configuration, as Open completed it with its
// defaults: what Config.Extensions read of it, such as MaxPrivateRooms. It
// is a copy, whose changes do nothing; read the slices and maps it holds,
// which are the server's, without changing them.
func (h *Host) Config() Config { return h.s.config }

// route is an HTTP route an extension serves.
type route struct {
	pattern string
	handler http.Handler
}

// Handle serves handler at pattern, as http.ServeMux patterns go, beside the
// server's own routes, such as "/sso/callback" or "POST /hooks/github",
// in the path of each HTTP request, as an http.Handler runs. A
// pattern that conflicts with another, the server's included, fails Open.
func (r *Registrar) Handle(pattern string, handler http.Handler) {
	r.register("a route", func() error {
		if handler == nil {
			return fmt.Errorf("route %q has no handler", pattern)
		}
		routes := append(slices.Clone(r.s.routes), route{pattern, handler})
		if _, err := r.s.buildHandler(routes); err != nil {
			return err
		}
		r.s.routes = routes
		return nil
	})
}

// Draft is a message as a `message` request saves it: a new message, or an
// edit (MessageID set) or a move (RoomID changed) of one, or the opening
// text of an /embed-append. Deletions are no drafts. A draft and what it
// holds are the filter's for its call: it may change them in place, and
// keeps none of them past it. Nothing in a draft is shared with what the
// server keeps: the body starts as the request's own decoded copy, and the
// server saves what the filters left read again from its encoding, and
// their ext writes merged into the message's ext.
type Draft struct {
	// From is the author.
	From User
	// RoomID is the room the message is saved to, MessageID the message an
	// edit saves, 0 for a new message, and ReplyTo the message it replies
	// to, 0 for none.
	RoomID             string
	MessageID, ReplyTo apron.LogID
	// Body is the message's body (§3.5), which a filter may change: the
	// request's own, its embeds and the members package apron has no field
	// for as they arrived, numbers exactly. The server checks it again
	// after the filters: one that is no longer a valid body refuses the
	// message.
	Body apron.Body

	// ext is what the request writes to the message's ext (§4.12), and
	// filter the extension whose filter runs.
	ext    extObject
	filter string
}

// Text is the body's text.
func (d *Draft) Text() string { return d.Body.Text }

// SetText replaces the body's text, which the body then sends, "" too.
func (d *Draft) SetText(text string) {
	d.Body.Text = text
	d.Body.Include(apron.BodyText)
}

// Ext is what the request writes to the message's ext under name (§4.12),
// nil for nothing.
func (d *Draft) Ext(name string) jsontext.Value {
	return slices.Clone(d.ext[name])
}

// SetExt writes value under the filtering extension's name in the
// message's ext, encoded now; nil clears it. A value that does not encode as
// JSON is an error, and changes nothing.
func (d *Draft) SetExt(value any) error {
	encoded := jsontext.Value(`{}`) // an empty value clears the key (§4.12)
	if value != nil {
		var err error
		if encoded, err = apron.Marshal(value); err != nil {
			return fmt.Errorf("apron: ext value: %w", err)
		}
	}
	if d.ext == nil {
		d.ext = make(extObject)
	}
	d.ext[d.filter] = encoded
	return nil
}

type extensionFilter struct {
	host *Host
	fn   func(ctx context.Context, d *Draft) error
}

// FilterMessage checks each message people and bots save before it is
// saved, and the opening text of each /embed-append: fn may change d, or
// refuse the message by returning an error, an *Error with its code, or any
// other as an internal error. Filters run in the order they were added, on
// messages to rooms their authors may see. The server checks the message
// after them, so a message a filter passes may still be refused: a filter
// that counts messages counts them from OnEvent instead. The sender waits
// for filters, which run in the path of the save's request, so they need
// to be quick.
//
// What filters do not see: the text that live text (§4.8.3) appends, a
// terminal's output and title, uploads, reactions, and room titles; a
// profile's change is FilterProfile's.
func (r *Registrar) FilterMessage(fn func(ctx context.Context, d *Draft) error) {
	r.register("a filter", func() error {
		if fn == nil {
			return errors.New("a filter needs a function")
		}
		r.s.filters = append(r.s.filters, extensionFilter{r.Host, fn})
		return nil
	})
}

// filterMessage runs the filters on a new message c's user saves, as the
// opening text of an /embed-append is (runFilters), unless the user may not
// see its room, which the server refuses unfiltered.
func (s *Server) filterMessage(c *client, d *Draft) *Error {
	s.mu.RLock()
	d.From = userViewOf(c.user)
	filters := s.filters
	if s.visibleRoomLocked(c.user, d.RoomID) == nil {
		filters = nil
	}
	s.mu.RUnlock()
	return s.runFilters(c, filters, d)
}

// Save is a save of a message as PrepareSave sees it: a new message, or an
// edit or a move of one, before the filters (FilterMessage) and the
// server's checks. Deletions are none. A Save is the hook's for its call:
// it keeps nothing of it past it.
type Save struct {
	// By saves the message, and Sender is the user_id of the message's
	// sender: By.ID for a new message.
	By     User
	Sender string
	// Ext and Mentions are the ext and body.mentions of the message as the
	// save found it, the snapshot it replaces: none for a new message, or
	// one deleted.
	Ext      apron.Ext
	Mentions []string

	// write is what the request writes to the message's ext, set what the
	// hooks write instead, and name the extension whose hook runs. shared
	// is set by Share.
	write, set extObject
	name       string
	shared     bool
}

// Write is what the request writes to the message's ext under the
// extension's name (§4.12), nil for nothing.
func (s *Save) Write() jsontext.Value { return slices.Clone(s.write[s.name]) }

// SetExt writes value under the extension's name in the message's ext, in
// place of what the request writes there, encoded now; nil clears it. A
// value that does not encode as JSON is an error, and changes nothing.
func (s *Save) SetExt(value any) error {
	encoded := jsontext.Value(`{}`) // an empty value clears the key (§4.12)
	if value != nil {
		var err error
		if encoded, err = apron.Marshal(value); err != nil {
			return fmt.Errorf("apron: ext value: %w", err)
		}
	}
	if s.set == nil {
		s.set = make(extObject)
	}
	s.set[s.name] = encoded
	return nil
}

// Share lets By, who is not the message's sender, save its text, as
// ext:editors lets the users a message mentions (package
// aprond/ext/editors). Such a save changes only body.text: the server
// keeps the message's room, its reply, the rest of its body, and its ext,
// but for what the hooks write with SetExt, and it ignores the rest of the
// request. The filters see it as it will be saved. Without Share, only the
// sender may edit or move a message.
func (s *Save) Share() { s.shared = true }

type extensionSaver struct {
	host *Host
	fn   func(ctx context.Context, s *Save)
}

// PrepareSave calls fn with each save of a message, new or an edit or a
// move, before the filters (FilterMessage), in the order the hooks were
// added, on messages to rooms their savers may see. fn may let someone other
// than the sender save the text (Save.Share), and set what the save writes
// under the extension's name in the message's ext (Save.SetExt), such as
// who saved it. It decides on the message as the save found it: an edit by
// someone other than the sender that it shares is refused, to try again,
// if the message changes before the save. Like filters, fn runs in the path
// of the save's request.
func (r *Registrar) PrepareSave(fn func(ctx context.Context, s *Save)) {
	r.register("a save hook", func() error {
		if fn == nil {
			return errors.New("a save hook needs a function")
		}
		r.s.savers = append(r.s.savers, extensionSaver{r.Host, fn})
		return nil
	})
}

type profileFilter struct {
	host *Host
	fn   func(ctx context.Context, u User, p apron.MeParams) error
}

// FilterProfile checks each `me` request (§3.3.2), a person's, a guest's,
// or a bot's, before the server applies it: fn may refuse it by returning
// an error, an *Error with its code, or any other as an internal error,
// such as a value under the extension's name in p.Ext that it does not
// take. u is the user as it was before the change, and p the request's
// params, the call's own copy. Filters run in the order they were added,
// in the path of the request, before the server's own checks, so a change
// a filter passes may still be refused.
func (r *Registrar) FilterProfile(fn func(ctx context.Context, u User, p apron.MeParams) error) {
	r.register("a profile filter", func() error {
		if fn == nil {
			return errors.New("a profile filter needs a function")
		}
		r.s.profileFilters = append(r.s.profileFilters, profileFilter{r.Host, fn})
		return nil
	})
}

// filterProfile runs the profile filters on c's `me` request.
func (s *Server) filterProfile(c *client, p apron.MeParams) *Error {
	if len(s.profileFilters) == 0 {
		return nil
	}
	s.mu.RLock()
	u := userViewOf(c.user)
	s.mu.RUnlock()
	ctx := s.requestContext(c)
	for _, filter := range s.profileFilters {
		copied := p
		copied.Ext = maps.Clone(p.Ext)
		if err := filter.fn(ctx, u, copied); err != nil {
			return filter.host.protocolError(err)
		}
	}
	return nil
}

// prepared is what saveMessage takes of a message before it saves it,
// under s.mu, for the hooks and filters it runs outside it.
type prepared struct {
	// allowed is false for a save the server refuses unfiltered: of a
	// message to a room the saver may not see, or of a message it does not
	// see.
	allowed bool
	save    *Save
	// shared is the record of the snapshot of another's message that the
	// save shares (Save.Share), and body, roomID, and replyTo what the save
	// of its text saves (sharedTextBody).
	shared  *roomlog.Record
	body    apron.Body
	roomID  string
	replyTo apron.LogID
}

// prepareLocked takes what the hooks and filters of d's save, by u, need.
func (s *Server) prepareLocked(u *userState, d *Draft) prepared {
	p := prepared{allowed: s.visibleRoomLocked(u, d.RoomID) != nil}
	d.From = userViewOf(u)
	var m *messageState
	if d.MessageID != 0 {
		if m = s.visibleMessageLocked(u, d.MessageID.String()); m == nil {
			p.allowed = false
		}
	}
	switch {
	case !p.allowed:
		return p
	case len(s.savers) == 0:
		// Only the sender saves a message.
		p.allowed = m == nil || m.Owner() == u.id
		return p
	}
	p.save = &Save{By: d.From, Sender: u.id, write: d.ext}
	if m == nil {
		return p
	}
	snapshot := m.Current()
	p.save.Sender = m.Owner()
	if !snapshot.Deleted {
		p.save.Ext, p.save.Mentions = maps.Clone(snapshot.Ext), slices.Clone(snapshot.Mentions())
	}
	if m.Owner() != u.id && !snapshot.Deleted {
		records := m.Records()
		p.shared, p.body = records[len(records)-1], sharedTextBody(snapshot, d.Body)
		p.roomID, p.replyTo = m.RoomID(), logIDOf(snapshot.ReplyID())
	}
	return p
}

// prepare runs the save hooks on d's save, outside s.mu, and returns the
// filters to run on it, and the record of the snapshot of another's
// message whose text it saves, if any. A save of shared text is filtered as it will be saved:
// in the message's room, with its reply and the rest of its body, and only
// the request's text.
func (s *Server) prepare(c *client, p prepared, d *Draft) ([]extensionFilter, *roomlog.Record) {
	if p.save != nil {
		ctx := s.requestContext(c)
		for _, saver := range s.savers {
			p.save.name = saver.host.name
			saver.fn(ctx, p.save)
		}
	}
	var shared *roomlog.Record
	switch {
	case p.save == nil:
	case p.shared != nil && p.save.shared:
		shared = p.shared
		d.RoomID, d.ReplyTo, d.Body, d.ext = p.roomID, p.replyTo, p.body, p.save.set
	case p.save.Sender != p.save.By.ID:
		// Another's message, which only its sender saves: the server
		// refuses the save unfiltered.
		p.allowed = false
	case p.save.set != nil:
		d.ext = mergeWrite(d.ext, p.save.set)
	}
	if !p.allowed {
		return nil, shared
	}
	return s.filters, shared
}

// sharedTextBody is the body of a save of only body.text: the current
// snapshot's body, with the text that the request carries, or none when it
// carries none.
func sharedTextBody(current *roomlog.Message, request apron.Body) apron.Body {
	var body apron.Body
	if current.Body != nil {
		body = cloneBody(current.Body.Body)
	}
	if request.Has(apron.BodyText) {
		body.Text = request.Text
		body.Include(apron.BodyText)
	} else {
		body.Omit(apron.BodyText)
	}
	return body
}

// mergeWrite is the ext write of a request, with the keys of set in place
// of its own.
func mergeWrite(write, set extObject) extObject {
	merged := maps.Clone(write)
	if merged == nil {
		merged = make(extObject, len(set))
	}
	maps.Copy(merged, set)
	return merged
}

// runFilters runs filters on d, outside s.mu, and checks what they leave:
// the body must still be one, and is normalized to decoded JSON.
func (s *Server) runFilters(c *client, filters []extensionFilter, d *Draft) *Error {
	if len(filters) == 0 {
		return nil
	}
	ctx := s.requestContext(c)
	for _, filter := range filters {
		d.filter = filter.host.name
		if err := filter.fn(ctx, d); err != nil {
			return filter.host.protocolError(err)
		}
	}
	// What the filters left is checked as a client's body is, by
	// encoding it and reading it again, which also leaves it as one read.
	encoded, err := apron.Marshal(&d.Body)
	if err != nil {
		return internalError()
	}
	body, e := messages.CheckRaw(encoded)
	if e != nil {
		return e
	}
	d.Body = body
	return nil
}

// User is a user as extensions see it: a copy, which does not change.
type User struct {
	// ID is the user_id, and Name the display name. Avatar is its avatar,
	// an https: URL or a data:image URL (§4.8.6), "" for none, which a
	// message's recorded user object (from) does not carry: a bridge that
	// shows the author's avatar on its network reads it here.
	ID     string
	Name   string
	Avatar string
	// Roles are the server roles the user holds (§3.3.4), sorted: those
	// that grant it what they permit, which its user objects show, but not
	// a role the server only shows of it.
	Roles []string
	// Account is false for a guest.
	Account bool
	// Tier is the user's tier (Access.SignUp, AccessCore.SetTier): without
	// an access policy, GuestTier or MemberTier. It is the zero Tier for an
	// account stored with a tier the policy does not declare (Access.SignIn).
	Tier Tier
	// Owner is the ID of the principal that manages the user, "" for a
	// person or a guest: ~ext:<name> for an extension's bot
	// (Registrar.Bot), when Bot is set, and for the remote users of the
	// extension's links (Link.User), whose Remote says where they are
	// from (ext:remote). Neither is a guest: Account is true. Its forms
	// may grow, such as a principal of a link's own: compare it as a
	// whole, and read nothing from it beyond what this says.
	Owner  string
	Bot    bool
	Remote remote.Ext
	// Email is the account's sign-in address, if any.
	Email string
	// Created is when the user was made, zero if not known, as for
	// accounts made before the server kept it.
	Created time.Time
}

// HasRole reports whether the user holds role, such as RoleModerator.
func (u User) HasRole(role string) bool { return slices.Contains(u.Roles, role) }

func userViewOf(u *userState) User {
	if u == nil {
		return User{}
	}
	return User{
		ID: u.id, Name: u.Name, Avatar: u.Avatar, Roles: slices.Clone(u.roles), Account: u.Account(), Tier: u.tier, Owner: u.Owner, Bot: u.Bot,
		Remote: u.remote(), Email: u.Identities[email.Name], Created: u.Created,
	}
}

// Room is a room as extensions see it: a copy, which does not change.
type Room struct {
	// ID is the room_id, and Title the title clients show.
	ID    string
	Title string
	// ParentID is the room a thread belongs to, if any.
	ParentID string
	// Restricted reports a room that only some users may see: a private
	// room (§4.2.4), or a thread of one. Whether a given user may see it,
	// or anyone may, is Host.Visible's and Host.Public's to say.
	Restricted bool
	// MemberCount is how many users have joined it, as member_count
	// counts them (§4.2.1).
	MemberCount int
}

func (s *Server) roomViewLocked(r *roomState) Room {
	if r == nil {
		return Room{}
	}
	// Restricted as audience() would say, without copying its members:
	// a private room on the way up makes the room one some users see.
	restricted := false
	for room := r; room != nil && !restricted; room = room.Parent() {
		restricted = room.Private()
	}
	room := Room{ID: r.ID(), Title: r.Title(), Restricted: restricted, MemberCount: r.MemberCount()}
	if r.Parent() != nil {
		room.ParentID = r.Parent().ID()
	}
	return room
}

// User returns the user with this user_id, if there is one.
func (h *Host) User(id string) (User, bool) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	u := h.s.users.Get(id)
	return userViewOf(u), u != nil
}

// Room returns the room with this room_id, if there is one.
func (h *Host) Room(id string) (Room, bool) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r := h.s.rooms.Get(id)
	return h.s.roomViewLocked(r), r != nil
}

// Rooms lists every room, threads and private rooms included, oldest
// first.
func (h *Host) Rooms() []Room {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	rooms := h.s.rooms.All()
	views := make([]Room, len(rooms))
	for i, r := range rooms {
		views[i] = h.s.roomViewLocked(r)
	}
	return views
}

// MemberIDs returns the user_ids of the room's members, sorted, and false
// when there is no such room.
func (h *Host) MemberIDs(roomID string) ([]string, bool) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r := h.s.rooms.Get(roomID)
	if r == nil {
		return nil, false
	}
	ids := make([]string, 0, r.MemberCount())
	for id := range r.Members() {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, true
}

// IsMember reports whether the user userID is a member of the room.
func (h *Host) IsMember(roomID, userID string) bool {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r := h.s.rooms.Get(roomID)
	return r != nil && r.Member(userID) != nil
}

// Visible reports whether u may see the room and its messages: a room that
// is not restricted, or whose private rooms all have u as a member, in u's
// scope, and that the access policy shows u (Config.Access). An extension
// that shows messages to people checks it, so that it never shows anyone a
// private room's.
func (h *Host) Visible(u User, roomID string) bool {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r, user := h.s.rooms.Get(roomID), h.s.users.Get(u.ID)
	return r != nil && user != nil && r.VisibleTo(user)
}

// HistoryLogID is the room's history_log_id (§4.3.3): where its retained
// history starts, its creation unless history retention discarded the
// start of it (Config.HistoryRecords, HistoryMaxAge), and false when there
// is no such room. An extension that keeps messages of its own, such as an
// index of them, lets go of those of a room before it, which history no
// longer has: a message whose LogID, its latest snapshot's, is before it.
func (h *Host) HistoryLogID(roomID string) (apron.LogID, bool) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r := h.s.rooms.Get(roomID)
	if r == nil {
		return 0, false
	}
	return apron.LogID(r.Log().HistoryID()), true
}

// Public reports whether anyone may see the room, without an account: a
// newcomer sees it (newcomerSeesLocked), so that whoever is not signed in
// could see it by signing in as a guest. An extension that shows messages
// to people who are not signed in, such as on the web, shows only those of
// public rooms.
func (h *Host) Public(roomID string) bool {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	r := h.s.rooms.Get(roomID)
	return r != nil && h.s.newcomerSeesLocked(r)
}

// RoomNotice posts a ~room notice (Appendix A.1), logged, to the room's
// members.
func (h *Host) RoomNotice(roomID, text string) error {
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	r := s.rooms.Get(roomID)
	if r == nil {
		return invalidParams("Unknown room %q", roomID)
	}
	s.postRoomNoticeLocked(r, text)
	return nil
}

// Notice sends a ~private notice (Appendix A.1), Markdown, in the room
// roomID, to each connection the user userID has open as themself, as a
// command's Notice does, such as to tell a person of something the
// extension did for them outside a command: a bridge that stopped posting
// as them on its network. It is neither logged nor kept for a later
// sign-in, and Notice reports whether any connection was sent it: none is
// when the user has none open, or does not see the room.
func (h *Host) Notice(userID, roomID, text string) bool {
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	u := s.users.Get(userID)
	if u == nil || s.visibleRoomLocked(u, roomID) == nil {
		return false
	}
	sent := false
	for c := range u.clients {
		if c.delegation.delegated() || c.session != nil {
			continue
		}
		c.enqueue(privateNotice(roomID, text))
		sent = true
	}
	return sent
}

// ErrServerClosed is returned by what an extension asks of a server that
// shut down.
var ErrServerClosed = errors.New("apron: the server is shut down")

// extEntryPrefix starts the store's entry kinds of the values extensions
// keep: ext/<name> (extKind).
const extEntryPrefix = "ext/"

// extKind is the store's entry kind of the values the extension name keeps.
func extKind(name string) string { return extEntryPrefix + name }

// reservedKeyPrefix starts the KV keys the server keeps for an extension,
// such as Follow's cursor.
const reservedKeyPrefix = "apron:"

// maxKVKeyBytes bounds a key an extension keeps a value under.
const maxKVKeyBytes = 512

// KV keeps an extension's values across restarts, by key, in the server's
// store, written in order with the server's own state. Values are encoded
// as JSON. It suits settings and cursors, not bulk data. Keys starting with
// "apron:" are the server's.
type KV struct{ h *Host }

// Store is the extension's KV.
func (h *Host) Store() KV { return KV{h} }

func (kv KV) kind() string { return extKind(kv.h.name) }

// Get decodes the value kept under key into into, and reports whether
// there was one.
func (kv KV) Get(key string, into any) (bool, error) {
	s := kv.h.s
	s.mu.RLock()
	raw, ok := s.extData.Get(kv.kind(), key)
	s.mu.RUnlock()
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, into, decodeOptions)
}

// Put keeps value under key. Once the server's store is closed, it is
// ErrServerClosed.
func (kv KV) Put(key string, value any) error {
	if err := checkKey(key); err != nil {
		return err
	}
	return kv.put(key, value)
}

func checkKey(key string) error {
	switch {
	case key == "" || len(key) > maxKVKeyBytes:
		return fmt.Errorf("apron: a key is 1 to %d bytes", maxKVKeyBytes)
	case strings.HasPrefix(key, reservedKeyPrefix):
		return fmt.Errorf("apron: keys starting with %q are the server's", reservedKeyPrefix)
	}
	return nil
}

func (kv KV) put(key string, value any) error {
	raw, err := apron.Marshal(value)
	if err != nil {
		return err
	}
	s := kv.h.s
	s.mu.Lock()
	defer s.unlock()
	if s.store.Stopped() {
		return ErrServerClosed
	}
	s.extData.Put(kv.kind(), key, raw)
	return nil
}

// Delete forgets the value under key. Once the server's store is closed, it
// is ErrServerClosed.
func (kv KV) Delete(key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	s := kv.h.s
	s.mu.Lock()
	defer s.unlock()
	if s.store.Stopped() {
		return ErrServerClosed
	}
	s.extData.Delete(kv.kind(), key)
	return nil
}

// deleteKey forgets the value under key, the server's too.
func (kv KV) deleteKey(key string) error {
	s := kv.h.s
	s.mu.Lock()
	defer s.unlock()
	if s.store.Stopped() {
		return ErrServerClosed
	}
	s.extData.Delete(kv.kind(), key)
	return nil
}

// Keys lists the extension's keys that start with prefix, sorted.
func (kv KV) Keys(prefix string) []string {
	s := kv.h.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.DeleteFunc(s.extData.Keys(kv.kind(), prefix), func(key string) bool {
		return strings.HasPrefix(key, reservedKeyPrefix)
	})
}

// sameExtension reports whether a and b are the same extension value,
// without comparing values whose types are not comparable, which would
// panic.
func sameExtension(a, b Extension) bool {
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}
