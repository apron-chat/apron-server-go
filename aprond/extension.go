package aprond

import (
	"bytes"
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
// reactions to what is logged. Add extensions to Config.Extensions (Set); Open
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
// An extension with settings is Configurable.
type Extension interface {
	// Name is the extension's name: lowercase letters, digits, and dashes,
	// starting with a letter, such as "weather". It names the extension's
	// capability (ext:weather), its data in ext (EXTENSIONS.md), its
	// request methods (weather.forecast), and the values it keeps. Two
	// extensions of a name are an error, and "oauth", external sign-in's,
	// is refused, as are "account" and "emoji", which are fused with the
	// core of aprond: every server has them.
	Name() string
	// Init registers the extension's features.
	Init(r *Registrar) error
}

var extensionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// fused reports whether name is that of an extension fused with the
// server's core, ext:account or ext:emoji, which every server has.
func fused(name string) bool { return name == accountExt || name == emojiext.Key }

func fusedError(name string) error {
	return fmt.Errorf("extension %q is fused with the core of aprond, so every server has it, and no extension takes its name", name)
}

// nameError says why no extension may be named name, or is nil.
func nameError(name string) error {
	switch {
	case !extensionNamePattern.MatchString(name):
		return fmt.Errorf("extension %q: a name is lowercase letters, digits, and dashes, starting with a letter", name)
	case name == "oauth":
		// ext:oauth is external sign-in's, whose routes the server serves
		// with the scheme.
		return fmt.Errorf("extension %q: the server's external sign-in implements ext:oauth", name)
	case fused(name):
		return fusedError(name)
	}
	return nil
}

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

// Configurable is an Extension with settings of its own. Flags returns a
// pointer to a struct of options tagged as github.com/jessevdk/go-flags
// reads them ("long", "description", "default"), such as
//
//	type Settings struct {
//		APIKey string `long:"api-key" description:"The weather service's key"`
//	}
//
// aproncmd.Main parses them as flags named after the extension,
// --weather.api-key, and from the config file's table of its name,
// [weather] api-key = "...", before it starts the server, and so before
// the extension's Init. It sets every setting: as given on the command
// line or in the config file, zero too, as --weather.days 0, or else to
// its default. A list emptied in the config file stays empty.
//
// Settings are plain values, never pointers (a pointer setting is an
// error). The defaults apply without aproncmd too: Open sets each setting
// that is zero and has a default tag to its default, so that an extension
// opened by a program or a test of its own, with the settings it sets in
// Go, finds the others' defaults in Init. In Go a zero setting so means
// its default, as Go cannot tell zero from unset, and a setting whose
// zero is a choice of its own gives that choice a value of its own for
// Go, such as Unlimited for a limit or None for an amount, which the
// extension reads as it reads zero:
//
//	Limit int `long:"limit" default:"100" description:"Most posts an hour; 0 is no limit"`
//
//	if limit := settings.Limit; limit > 0 { ... } // 0 from flags, Unlimited from Go
type Configurable interface {
	Extension
	Flags() any
}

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
// Editor.CanEdit, FilterProfile, Handle, ExternalSignIn), or on a goroutine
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
	names := make(map[string]bool)
	for _, extension := range extensions {
		name := extension.Name()
		if err := nameError(name); err != nil {
			return err
		}
		switch {
		case names[name]:
			return fmt.Errorf("extension %q is added twice", name)
		}
		names[name] = true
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
	entry := advertised{h.name, encoded, public}
	if i, found := slices.BinarySearchFunc(s.advertised, h.name, func(a advertised, name string) int { return strings.Compare(a.name, name) }); found {
		s.advertised[i] = entry
	} else {
		s.advertised = slices.Insert(s.advertised, i, entry)
	}
	s.announceServerLocked()
	return nil
}

// advertised is what an extension advertises (Host.Advertise): its name,
// its value, encoded, and whether connections that have not signed in are
// told.
type advertised struct {
	name   string
	value  jsontext.Value
	public bool
}

// Limits are the server's limits that clients may be told of, as an
// extension advertises them, such as ext:settings (package
// aprond/ext/settings).
type Limits struct {
	// MaxPrivateRooms is Config.MaxPrivateRooms: the most top-level
	// private rooms one user is in at once, 0 for no bound.
	MaxPrivateRooms int
}

// Limits returns the server's limits.
func (h *Host) Limits() Limits { return Limits{MaxPrivateRooms: h.s.config.MaxPrivateRooms} }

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
//
// A user who did not send a message saves only its body.text, where an
// Editor lets them: such a draft has the message's room, reply, and the
// rest of its body, whatever the request says, and the server saves only
// the text of what the filters leave, and their ext writes (SetExt).
type Draft struct {
	// By is the user who saves the message, who is its sender (From) but
	// for an edit of another's message (Editor).
	By User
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
	// filter the extension whose filter runs. current is the encoding of
	// the snapshot an edit replaces.
	ext     extObject
	filter  string
	current jsontext.Value
	// from is the message's sender, when it is not By.
	from *User
}

// From returns the message's sender: By, but for an edit of another's
// message (Editor).
func (d *Draft) From() User {
	if d.from != nil {
		return *d.from
	}
	return d.By
}

// Current returns the message as the save found it, the snapshot that an
// edit replaces, which may be a deletion's tombstone, or false for a new
// message. Each call decodes it, into a copy of the caller's own. The
// saves of a message are made one at a time, so no other save changes it
// before this one: only the server may, as an upload or live text in its
// embeds progresses, which the save keeps.
func (d *Draft) Current() (apron.Message, bool) {
	if d.current == nil {
		return apron.Message{}, false
	}
	return decodeMessageRecord(d.current)
}

// CurrentExt is the value under name in the ext of the message as the save
// found it (Current), the caller's own, or nil for none and for a new
// message. It reads that value alone, so a filter that needs only its own
// key of the message reads it without decoding the rest.
func (d *Draft) CurrentExt(name string) jsontext.Value {
	return recordExt(d.current, name)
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
// to be quick; and the saves of a message are made one at a time, so the
// next save of the message waits for them too (Draft.Current): a filter
// must not wait for a save of the message it filters.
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
	filters, _ := s.draftLocked(c.user, d)
	s.mu.RUnlock()
	return s.runFilters(c, filters, d, nil)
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

// Editor is an optional interface for an extension: the server lets a
// user who did not send a message edit its body.text when CanEdit
// reports true. Without one, only the sender may edit. At most one
// extension may implement it.
//
// m is the message as the save found it (Draft.Current), never a
// deletion's tombstone, and by the user who saves it. CanEdit runs in the
// path of the save's request, outside the server's lock, before the
// filters (Registrar.FilterMessage), which see the draft as it will be
// saved. Such a save changes only the text: the server keeps the room,
// the reply, the rest of the body, and the ext of the message, but for
// what the filters write with Draft.SetExt, and refuses it while live
// text still writes into the text (§4.8.5). No other save changes the
// message before this one is made (Draft.Current).
//
// Open finds the Editor by its method, so an extension that wraps
// another in a struct of its own implements Editor only when the struct
// embeds the other, or has a CanEdit of its own: package aprond/ext/editors
// shows both.
type Editor interface {
	CanEdit(ctx context.Context, by User, m apron.Message) bool
}

// editorOf is the one extension of extensions that is an Editor, if any.
func editorOf(extensions []Extension) (Editor, error) {
	var editor Editor
	var name string
	for _, e := range extensions {
		if next, ok := e.(Editor); ok {
			if editor != nil {
				return nil, fmt.Errorf("extensions %s and %s both decide who may edit others' messages (aprond.Editor), which one extension does: put one in the other's place with Set.Replace, or leave one out with Set.Without(%q)", name, e.Name(), name)
			}
			editor, name = next, e.Name()
		}
	}
	return editor, nil
}

// draftLocked makes d u's save as the hooks see it: who saves it, the
// snapshot an edit replaces, and, for an edit of another's message, the
// message's room, reply, and body with the request's text alone, and no
// ext write. It returns the filters to run on it, none for a save the
// server refuses unfiltered, and whether the Editor decides on it first.
func (s *Server) draftLocked(u *userState, d *Draft) (filters []extensionFilter, other bool) {
	d.By = userViewOf(u)
	if s.visibleRoomLocked(u, d.RoomID) == nil {
		return nil, false
	}
	if d.MessageID == 0 {
		return s.filters, false
	}
	m := s.visibleMessageLocked(u, d.MessageID.String())
	if m == nil {
		return nil, false
	}
	records := m.Records()
	d.current = records[len(records)-1].Raw
	if m.Owner() == u.id {
		return s.filters, false
	}
	if s.editor == nil {
		return nil, false
	}
	from := userViewOf(s.users.Get(m.Owner()))
	if from.ID == "" {
		from.ID = m.Owner()
	}
	d.from = &from
	// The rest of the draft is the snapshot's, which the save decodes
	// outside s.mu, before the Editor decides on it.
	d.RoomID = m.RoomID()
	return nil, true
}

// sharedTextBody is the body of a save of only body.text: the current
// snapshot's body, with the text that the request carries (withText).
func sharedTextBody(current *roomlog.Message, request apron.Body) apron.Body {
	var body apron.Body
	if current.Body != nil {
		body = cloneBody(current.Body.Body)
	}
	return withText(body, request)
}

// withText is body, a snapshot's own, with the text that the request
// carries, or none when it carries none.
func withText(body apron.Body, request apron.Body) apron.Body {
	if request.Has(apron.BodyText) {
		body.Text = request.Text
		body.Include(apron.BodyText)
	} else {
		body.Omit(apron.BodyText)
	}
	return body
}

// runFilters runs filters on d, outside s.mu, and checks what they leave:
// the body must still be one, and is normalized to decoded JSON. A body
// that encodes as request, the body the server checked already, if any,
// needs no check.
func (s *Server) runFilters(c *client, filters []extensionFilter, d *Draft, request *apron.Body) *Error {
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
	if request != nil && sameBody(&d.Body, request) {
		return nil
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

// sameBody reports whether a and b encode alike: the members each sends,
// and their values.
func sameBody(a, b *apron.Body) bool {
	for _, name := range [...]string{apron.BodyText, apron.BodyFormat, apron.BodyMentions, apron.BodyEmbeds} {
		if a.Has(name) != b.Has(name) {
			return false
		}
	}
	return a.Text == b.Text && a.Format == b.Format && slices.Equal(a.Mentions, b.Mentions) &&
		slices.EqualFunc(a.Embeds, b.Embeds, func(x, y jsontext.Value) bool { return bytes.Equal(x, y) }) && bytes.Equal(a.Unknown, b.Unknown)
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
