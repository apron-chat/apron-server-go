package aprond

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/accounts"
	"github.com/apron-chat/apron-server-go/aprond/internal/devices"
	"github.com/apron-chat/apron-server-go/aprond/internal/durable"
	"github.com/apron-chat/apron-server-go/aprond/internal/embeds"
	"github.com/apron-chat/apron-server-go/aprond/internal/emoji"
	"github.com/apron-chat/apron-server-go/aprond/internal/invitations"
	"github.com/apron-chat/apron-server-go/aprond/internal/kv"
	"github.com/apron-chat/apron-server-go/aprond/internal/profile"
	"github.com/apron-chat/apron-server-go/aprond/internal/proposals"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/aprond/internal/services"
	"github.com/apron-chat/apron-server-go/aprond/internal/sessions"
	"github.com/apron-chat/apron-server-go/aprond/internal/uploads"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/aprond/internal/webhook"
	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
	"github.com/apron-chat/apron-server-go/internal/auth/external"
	"github.com/apron-chat/apron-server-go/internal/auth/passkey"
	"github.com/apron-chat/apron-server-go/internal/authn"
	"github.com/apron-chat/apron-server-go/internal/settings"
	"github.com/apron-chat/apron-server-go/store"
)

// encodeJSON encodes a value as frames are encoded (apron.Marshal), or
// returns nil if it cannot: deterministically, sorting object keys, with
// nil slices and maps as [] and {}, and without escaping <, >, and &,
// which only matter for JSON embedded in HTML and would make stored text
// up to six times larger than it arrived.
func encodeJSON(value any) []byte {
	payload, err := apron.Marshal(value)
	if err != nil {
		return nil
	}
	return payload
}

// encodeResult encodes the result of an extension's method or command as
// frames are encoded (apron.Marshal).
func encodeResult(value any) ([]byte, error) { return apron.Marshal(value) }

// notification renders a frame once, for sending to many connections.
func notification(method string, params any) jsontext.Value {
	return encodeJSON(&notificationFrame{Method: method, Params: params})
}

// notificationFrame is a notification (§1.1), its members in the order of
// their names, as a map of them encodes, without what encoding a map
// costs.
type notificationFrame struct {
	Method string `json:"method"`
	Params any    `json:"params"`
}

// rawNotification renders a frame around params that are already JSON, as
// notification would with the decoded params ("method" sorts first).
func rawNotification(method string, params jsontext.Value) jsontext.Value {
	payload := make([]byte, 0, len(method)+len(params)+24)
	payload = append(payload, `{"method":`...)
	// A method is the server's own, valid UTF-8, so AppendQuote's error,
	// which only reports invalid UTF-8 it replaced, cannot occur.
	payload, _ = jsontext.AppendQuote(payload, method)
	payload = append(payload, `,"params":`...)
	payload = append(payload, params...)
	return append(payload, '}')
}

func formatID(id int64) string {
	return strconv.FormatInt(id, 10)
}

// logIDOf is a message_id or log_id as the log keeps it, a decimal string,
// as an apron.LogID: 0 for "", none.
func logIDOf(id string) apron.LogID {
	n, _ := strconv.ParseInt(id, 10, 64)
	return apron.LogID(n)
}

type client struct {
	server *Server
	// conn is the connection as package apron/server serves it, and session the
	// Session it is, if any.
	conn    *server.Conn
	session *Session
	// delegation is how the connection acts as its user: as itself, or,
	// for an Actor's Session, or a request an Actor sends
	// (actingClient), by its principal's delegation (mayActAsLocked),
	// which decides what it may do. principal is set on a principal
	// connection, which acts as no user of its own, each of its requests
	// as the user it names (principal.go); its delegation names its
	// principal.
	delegation delegation
	// sending is the request of a link's account, as the remote user this
	// client is, whose result is to be kept (sent.go); viaAccount is set
	// on such a client (linkActing).
	sending    *sending
	viaAccount bool
	principal  bool
	// request is the context of the request being processed, which the
	// extension code it runs gets: canceled when the connection closes. It
	// is set by whoever processes the connection's frames, one at a time.
	request context.Context

	// user is the connection's identity, nil before authentication. Guarded
	// by server.mu.
	user *userState
	// baseURL prefixes the write, file, and live text URLs this connection mints.
	baseURL string
	// sentView is the view of the server frame the connection was last
	// sent (frameView). Guarded by server.mu.
	sentView frameView
	// address is the WebSocket address the connection came through
	// (connectionAddress), "" for one without a request, such as a
	// Session's.
	address string
	origin  string
	// connectedAt is when the connection opened, and lastRequest when it
	// last sent a request, in Unix nanoseconds, 0 for none (/users online).
	connectedAt time.Time
	lastRequest atomic.Int64
	// agent is what the connection's latest auth request named as its
	// client (§3.2), and method how it last signed in (signInMethod), for
	// /users online. Guarded by server.mu.
	agent, method string
	// authStates are each sign-in scheme's state for the connection, such
	// as a pending passkey ceremony, which a sign-in to another account
	// clears. Only the connection's own auth requests use them, one at a
	// time.
	authStates map[string]*authn.State
	// proposalBudget limits the proposals made on the connection, of any
	// scheme (proposalsPerConnection). Guarded by server.mu.
	proposalBudget *rate.Limiter
	// token is the key of the session token the connection last signed in
	// or resumed with, which a later sign-in forgets. device is the key of
	// the /invite-device token it signed in with, zero for none; a later
	// session token leaves it, so replacing the device token still closes
	// the connection.
	token  [32]byte
	device [32]byte
	// credential names the credential the connection signed in with, as
	// scheme:id, such as a passkey's, or its session token was made with;
	// verified is its latest proof of its account with a credential, a
	// reauthentication (account.go). Guarded by server.mu.
	credential string
	verified   verification
	// service is the key of the service token the connection signed in
	// with, zero for none, and serviceManage whether it may manage its
	// account (service.go). Guarded by server.mu.
	service       [32]byte
	serviceManage bool
	// proposal is the connection's latest proposal (§4.11.1), which may
	// have been dropped since, and clientKey names its client address for
	// the limits of all its connections. Guarded by server.mu.
	proposal  *proposals.Proposal
	clientKey string
	// idle reports that nobody is attending the connection (§4.5): false
	// until the connection says otherwise. Guarded by server.mu.
	idle bool
	// grant is set on a connection a webhook call's token signed in, which
	// may do only what the token allows (webhookGrantMethods); answer marks
	// the connection a call's answer runs its frames on, which is no
	// connection of its user's: it receives no broadcast, and shows the
	// user to nobody (webhook.go); answerAuth is set once its one auth, with
	// the call's token, came, after which it refuses any other. Guarded by
	// server.mu.
	grant      *webhookGrant
	answer     bool
	answerAuth bool
}

// Server is an Apron server, which Open starts. It serves the protocol
// through Handler, and is safe for concurrent use.
type Server struct {
	// The server's state is guarded by mu. Cohesive parts of it live in modules under
	// apron/internal, which know nothing of Server: the log and its paging
	// (roomlog), rooms, their members, who may see them, and the messages by
	// message_id (rooms), the store writer and its fences (durable), user_ids
	// (accounts), what the server keeps of each user and the accounts by
	// identity (users, whose timed mutes and coalesced statuses take mu),
	// users' statuses (presence), push registrations (push), sessions (sessions), device tokens (devices), service tokens
	// (services, whose expiry takes mu), invitations (invitations), hosted
	// embeds (embeds), the custom emoji (emoji), the profile set with /server
	// (profile), out-of-band sign-in proposals (proposals), and the
	// extensions' values (kv), whose methods are called holding mu; and push
	// delivery (webpush, which also keeps the VAPID key the server made, and
	// webhook, whose calls take mu, webhook.go), live
	// text (livetext), and upload files (uploads), which own their own locks
	// or atomics. Each module that keeps state in the store tracks its own
	// changes and renders its own entries (persist.go). Server keeps what ties
	// them together: users' live links, what it keeps of each user and
	// message beyond the modules (userState, messageState), and delivery, and
	// it acts on the modules' timers, which call it back to take mu.

	config Config

	mu sync.RWMutex
	// saving makes the saves of each message one at a time; a save takes
	// its message's lock before mu (messageLocks).
	saving messageLocks
	// log is the single append-only log of every room (roomlog), which
	// issues the log_id sequence; rooms are the rooms and the messages by
	// message_id (rooms), which log their records in it.
	log     *roomlog.Log
	rooms   *rooms.Table[*userState, *messageState]
	clients map[*client]struct{}
	// users are the users, connected guests and accounts, and the accounts
	// by the identities that prove them (users).
	users *users.Table[*userState]
	// ids assigns user_ids, none twice (§3.3), and never one Config.Roles
	// names to a new identity unless already used; roleHolders are the
	// principals Config.Roles grants each role, lowercased.
	ids *accounts.IDs
	// placeholders are the user_ids of the placeholders an archive's
	// import made (users.ImportOwner), lowercased, which hold their IDs
	// while they exist but reserve none (idTakenLocked).
	placeholders map[string]bool
	roleHolders  map[string][]Principal
	// embeds are the hosted embeds, their writes, and the finished uploads
	// oldest first, for eviction beyond MaxUploadStorageBytes (embeds.go),
	// which name new embeds and order the finished uploads across restarts.
	// Custom emoji have their own bound, MaxEmojiStorageBytes.
	embeds *embeds.Table[*embedState]
	// files holds upload content, and counts the bytes of bodies arriving,
	// which MaxUploadStorageBytes also bounds.
	files *uploads.Dir
	// emoji is the custom emoji catalog (ext:emoji), served at emojiPath
	// and the name it renders.
	emoji *emoji.Catalog[*embedState]
	// profile is the server's title, description, and avatar as admins set
	// them with /server (§3.1), which override Config's (profile).
	profile profile.Profile[*embedState]

	// store writes the changes made under mu, in batches, in the
	// background (persist.go); storedMeta are the counters it last wrote.
	// roomEntryTimer writes the entries of large rooms that lag behind
	// once they are due, and closingStore makes the last batch write them
	// all (flushLocked).
	store          *durable.Writer
	storedMeta     storedMeta
	roomEntryTimer *time.Timer
	closingStore   bool
	// flushAll makes the next batch write every entry that lags behind
	// (flushLocked), as one that discards history does (retention.go);
	// logFloor is where the log of several rooms starts once history was
	// discarded, 0 before.
	flushAll bool
	logFloor int64
	// formatDue is set until the store's format is stored, and upgraded
	// are the entries an upgrade of the store's format changed, stored
	// with it (format.go); retention is what history retention did, and
	// sweeping its sweep, which Shutdown waits for (retention.go).
	formatDue bool
	upgraded  []store.Entry
	retention RetentionStatus
	// retainedAt is, by room_id, the latest_log_id of a room when history
	// retention last found it holding no more than Config.HistoryRecords
	// records, which it counts again once the room has a later one.
	retainedAt map[string]int64
	sweeping   sync.WaitGroup
	// pushes are the users' push registrations (push.go).
	pushes   *push.Table
	closed   bool
	sessions *sessions.Table[*userState]
	// devices are the /invite-device tokens (devices.go).
	devices *devices.Table[*userState]
	// invitations are the outstanding invitations (invitations.go).
	invitations *invitations.Table
	// services are the bots' service tokens (service.go).
	services *services.Table[*userState]
	// schemes are the sign-in schemes the server offers (auth.go), in the
	// order the server frame lists them; proposals are the outstanding
	// proposals of sign-ins that finish out of band (§4.11), in memory
	// only.
	schemes   []authn.Scheme
	proposals *proposals.Table
	// externalBy names the extension that offers external sign-in.
	externalBy string
	// schemeWork tracks the schemes' work in progress, such as email
	// deliveries, which Shutdown awaits.
	schemeWork sync.WaitGroup

	ops map[string]operation
	// srv serves the protocol, with s as its Backend (backend.go).
	srv  *server.Server
	push *webpush.Deliverer
	// storedVAPID is the webpush key (§4.9) the server made, which push
	// signs with unless Config sets one.
	storedVAPID webpush.StoredKey
	// stopped ends the background sweep of expired push registrations,
	// and the webhooks' waits.
	stopped chan struct{}
	// The webhooks (webhook.go): their state by endpoint ID, the keys
	// their calls are signed with, current first, and whether the server
	// made the one it keeps and has yet to store it; the call tokens;
	// the client that sends the calls, at most maxConcurrentWebhookCalls
	// at once; the calls made today, server-wide; and the goroutines
	// that call and verify, which Shutdown waits for.
	hooks        map[string]*webhookState
	hookKeys     []*webhook.Key
	hookKeyDirty bool
	hookTokens   *webhook.Tokens
	hookClient   *webhook.Client
	// linkHookClient calls the webhooks of links' accounts, which are on
	// their servers, internal addresses too (linkWebhookURL).
	linkHookClient *webhook.Client
	hookSlots      chan struct{}
	hookCalls      push.Day
	hookWork       sync.WaitGroup
	// hookRetry and hookStopAfter are webhookRetryDelays and
	// webhookStopAfter, which a test may shorten before any webhook is
	// registered.
	hookRetry     []time.Duration
	hookStopAfter time.Duration

	// commands are the core commands, then the extensions' (§4.1).
	commands *serverCommands
	// The extensions' state (extension.go): the capabilities and ext they
	// advertise, sorted by name, their HTTP routes, message filters, and
	// kept values by entry kind and key. Registration takes s.mu.
	advertised []advertised
	routes     []route
	filters    []extensionFilter
	// editor is the extension that lets users save the text of others'
	// messages (Editor), nil for none.
	editor Editor
	// profileFilters are the extensions' FilterProfile functions.
	profileFilters []profileFilter
	// takeovers are the extensions' TakeOver functions, in order, and
	// profileHooks their OnProfile functions.
	takeovers    []takeover
	profileHooks []func(ctx context.Context, userID string)
	extData      *kv.Values
	// extContext is canceled by Shutdown, which waits for extensionWork:
	// Host.Go goroutines and event followers.
	extContext    context.Context
	extCancel     context.CancelFunc
	extensionWork sync.WaitGroup
	// followers are the event followers' places in the log (events.go).
	followers followers
	// floorWatchers are the OnHistory registrations (history_floors.go).
	floorWatchers []*floorWatcher
	// faults are what is wrong with the server (health.go).
	faults faults
	// allowlist is who may sign in, once an extension restricts sign-in
	// (allowlist.go); nil lets in anyone.
	allowlist *allowlist
	// access is the access policy (access.go), set before the state is
	// restored, and never changed.
	access accessState
	logger *slog.Logger
	// sessionCount counts the clients that are Sessions, which
	// MaxConnections does not bound; remoteUsers counts the links' remote
	// users (Link.User, Link.Forget).
	sessionCount int
	remoteUsers  int
	// links are the extensions' links to remote servers (Host.Remote),
	// by their addresses, and by the host and port their remote users'
	// user_ids end with, which no two links share. They are made by
	// extensions, during Init or later, and kept under s.mu.
	links, linkHosts map[string]*Link
	// sharedRooms are the addresses of the links whose rooms list each
	// room, sorted, by its room_id (roomLinksLocked), and sharedVersion
	// counts their changes, which the rooms' records with their links
	// are kept for (roomViewOfLocked).
	sharedRooms map[string][]string
	// hostedRooms are the rooms that mirror a room a link's server hosts
	// (LinkRoom.Hosted), with that server and room, by room_id
	// (roomRemoteLocked).
	hostedRooms   map[string]remote.Ext
	sharedVersion int64
	// grants are what the links may apply as the people here in the rooms
	// they mirror (apply.go), by the link's address, loaded as each is
	// bound first.
	grants map[string]grantSet
	// sent are the results of the latest requests of the links' accounts
	// as their remote users, kept past a restart (sent.go), by the link's
	// address, loaded as each is bound first.
	sent map[string]*sentRing
	// lockedAs is the client whose request holds the lock (lockAs), until
	// it is released (unlock).
	lockedAs *client
	// linkAliases are the addresses links moved from (Host.MoveLink), each
	// to the address of the link it moved to, which the store keeps
	// (linkAliasEntries); linkAliasesDirty is set while it has a change to
	// write.
	linkAliases      map[string]string
	linkAliasesDirty bool
	// sealers seal and open extensions' secrets (Config.SecretKeys,
	// secrets.go), the first sealing; set at Open.
	sealers []sealer
	// remoteIDs are the remote users' user_ids by their identity, their
	// server and exact ID there (Link.User).
	remoteIDs map[remoteKey]string
	// remoteFolded are the remote users' user_ids by their lowercase
	// form, which tells a new one apart (newRemoteUserIDLocked).
	remoteFolded map[string]string
	// linkUsers are the remote users by the address of the link that
	// relays them (users.Remote.Link), as each was when it was indexed
	// last: those of an address may have moved since, which its readers
	// check (leaveUnlinkedLocked).
	linkUsers map[string]map[string]*userState
	// linkRemoteUsers counts the remote users by the address of the link
	// that relays them (countRemoteLocked).
	linkRemoteUsers map[string]int
	// linkAccounts are the links' accounts (Link.Account) by the address
	// of their link, bound or not.
	linkAccounts map[string]*userState
	// signedIn counts the clients signed in, and online are the users
	// with a client (attachLocked, detachLocked), which delivery to a
	// large room's members walks rather than its members (membersConns);
	// pushStats counts the push deliveries answered, by kind (Stats).
	signedIn  int
	online    map[*userState]struct{}
	pushStats map[string]PushStats
	// seenBaseURL is the latest WebSocket connection's baseURL, for
	// Sessions without Config.PublicURL.
	seenBaseURL string
	// handler serves Handler, built once the extensions have added their
	// routes.
	handler http.Handler
}

// Open starts a server with the state in config.Store, or an empty memory
// store when it is nil, then runs the Init of each extension in
// config.Extensions in order, which it logs. It fails when the
// configuration is invalid, Config.Extensions included (Set.Err), the
// stored state cannot be read, or an extension fails to start. The server
// owns config.Store: it closes it on Shutdown, or when Open fails.
//
// An extension with settings, whose Flags method returns a pointer to them
// (Configurable), has each setting that is zero and has a default
// tag, such as `long:"timeout" default:"30m"`, set to that default first,
// when a program or a test sets them in Go: so its Init finds every
// setting with a default set, as when aproncmd parsed them as flags, which
// sets every setting as given, zero too, or else to its default. A zero
// setting set in Go so means its default (see Extension).
func Open(config Config) (*Server, error) {
	config = config.withDefaults()
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}
	fail := func(err error) (*Server, error) {
		if config.Store != nil {
			if closeErr := config.Store.Close(); closeErr != nil {
				logger.Error("cannot close the store", "error", closeErr)
			}
		}
		return nil, err
	}
	if config.Avatar != "" && !validAvatar(config.Avatar) {
		return fail(fmt.Errorf("the server avatar must be an https: URL or a data:image URL of at most %d bytes", maxAvatarDataURLBytes))
	}
	if err := config.Extensions.Err(); err != nil {
		return fail(fmt.Errorf("aprond: Config.Extensions: %w", err))
	}
	extensions := config.Extensions.Extensions()
	if ext, ok := config.Access.(Extension); ok && !slices.ContainsFunc(extensions, func(e Extension) bool { return sameExtension(e, ext) }) {
		// A policy that is an extension too, such as one with commands of
		// its own, starts first, before the extensions it decides for.
		extensions = append([]Extension{ext}, extensions...)
	}
	editor, err := editorOf(extensions)
	if err != nil {
		return fail(err)
	}
	for _, extension := range extensions {
		if configurable, ok := extension.(Configurable); ok {
			if err := settings.ApplyDefaults(configurable.Flags()); err != nil {
				return fail(fmt.Errorf("extension %s: its settings: %w", extension.Name(), err))
			}
		}
	}
	if config.Store == nil {
		config.Store = store.NewMemory()
	}
	// The server keeps its state in memory and writes it through: no other
	// process may write the store meanwhile (store.Locker).
	switch st := config.Store.(type) {
	case store.Locker:
		if err := st.Lock(context.Background()); err != nil {
			return fail(err)
		}
	case *store.Memory:
		// No other process can open it.
	default:
		// Such as one that wraps a Locker without forwarding Lock.
		logger.Warn("the store takes no lock (store.Locker): nothing stops another process, such as an import, from writing it while the server runs", "store", fmt.Sprintf("%T", st))
	}
	log := roomlog.NewLog(config.Store)
	s := &Server{
		config:      config,
		log:         log,
		rooms:       rooms.NewTable[*userState](log, holdMessage),
		retainedAt:  make(map[string]int64),
		clients:     make(map[*client]struct{}),
		pushStats:   make(map[string]PushStats),
		ids:         accounts.NewIDs(),
		roleHolders: make(map[string][]Principal),
		embeds:      embeds.New[*embedState](),
		emoji:       emoji.NewCatalog[*embedState](),
		sessions:    sessions.New[*userState](),
		devices:     devices.New[*userState](),
		invitations: invitations.New(),
		proposals:   proposals.NewTable(),
		stopped:     make(chan struct{}),

		commands: coreCommands(),
		editor:   editor,
		extData:  kv.New(),
		logger:   logger,
	}
	s.services = services.New(s.serviceExpired)
	s.pushes = push.NewTable(s.logger)
	s.hooks = make(map[string]*webhookState)
	s.hookTokens = webhook.NewTokens()
	s.hookClient = webhook.NewClient(config.AllowInsecurePush)
	s.linkHookClient = webhook.NewClient(true)
	s.hookSlots = make(chan struct{}, maxConcurrentWebhookCalls)
	s.hookRetry, s.hookStopAfter = webhookRetryDelays, webhookStopAfter
	// Each record logged reaches the webhooks that wake for every record
	// (§4.9.2), as it is logged, holding s.mu.
	log.OnAppend = s.webhookRecordLocked
	// Each record of a link's act names the remote room it was for
	// (Event.LinkRoom).
	log.LinkRoom = s.linkRoomLocked
	s.users = users.NewTable(s.logger, users.Timers[*userState]{MuteEnded: s.muteEnded, StatusDue: s.statusDue, UnreadDue: s.unreadDue})

	// The tiers decide what the restored users see, and which roles
	// nothing may grant (reservedLocked); the policy declares them.
	if err := s.setAccess(config); err != nil {
		return fail(err)
	}

	s.extContext, s.extCancel = context.WithCancel(context.Background())
	for role, holders := range config.Roles {
		role = normalizeRole(role)
		if role == "" {
			return fail(errors.New("Config.Roles grants an empty role"))
		}
		if err := s.checkGrantable(role); err != nil {
			return fail(fmt.Errorf("Config.Roles: %w", err))
		}
		for _, holder := range holders {
			principals, err := roleHolder(holder)
			if err != nil {
				return fail(fmt.Errorf("Config.Roles[%q]: %w", role, err))
			}
			for _, p := range principals {
				if p.kind == principalUser {
					s.ids.Grant(p.value)
				}
			}
			s.roleHolders[role] = append(s.roleHolders[role], principals...)
		}
	}
	sealers, err := newSealers(config.SecretKeys)
	if err != nil {
		return fail(err)
	}
	s.sealers = sealers
	s.ops = s.operations()
	s.newSrv()
	s.push = webpush.NewDeliverer(config.AllowInsecurePush)
	if config.VAPIDPrivateKey != "" {
		key, err := webpush.ParseVAPIDKey(config.VAPIDPrivateKey)
		if err != nil {
			return fail(err)
		}
		s.push.VAPID = key
	}
	s.push.Subject = config.VAPIDSubject
	if s.push.Subject == "" && strings.HasPrefix(config.PublicURL, "https://") {
		s.push.Subject = config.PublicURL
	}
	// The sign-in schemes get what they keep with the accounts once the
	// extensions have added theirs (startSignIn).
	if config.WebAuthn != nil {
		scheme := passkey.New(config.WebAuthn)
		scheme.SignalUnknown = config.SignalUnknownPasskeys
		scheme.GuestFirst = config.GuestFirstPasskeys
		if err := s.addSchemeLocked(scheme); err != nil {
			return fail(err)
		}
	}
	if config.EmailSender != nil {
		if err := s.addSchemeLocked(emailScheme(config.EmailSender, config.EmailLinkURL)); err != nil {
			return fail(err)
		}
	}
	if issuer := config.ExternalIssuer; issuer != nil {
		scheme, err := external.NewForeign(issuer.Issuer, issuer.Scope, issuer.HTTPClient)
		if err == nil {
			err = s.addSchemeLocked(scheme)
		}
		if err != nil {
			return fail(err)
		}
		s.externalBy = "Config.ExternalIssuer"
	}
	s.files = uploads.Open(config.UploadDir, config.MaxUploadStorageBytes, s.logger)
	s.faults.logger = s.logger
	// A message whose push waits for its live text stays held, as the
	// wait is the held message's (wakeNewLocked).
	s.rooms.Pinned = func(m *messageState) bool { return m.pushHeld }
	historyFailed := func(err error) { s.logger.Error("cannot read the stored history", "error", err) }
	s.log.OnError, s.rooms.OnError = historyFailed, historyFailed
	s.store = durable.Start(config.Store, s.logger, func(err error) {
		s.faults.set("store", err.Error(), 0)
		if config.OnStoreError != nil {
			config.OnStoreError(err)
		}
	}, ErrStoreFailed, ErrServerClosed)
	s.mu.Lock()
	files, err := s.restoreLocked()
	if err != nil {
		s.store.Stop()
		s.mu.Unlock()
		return fail(fmt.Errorf("restoring the stored state: %w", err))
	}
	// What retention discarded before the restart (retention.go).
	s.logFloor = s.logFloorLocked()
	s.log.RestoreDiscarded(s.logFloor - 1)
	if s.rooms.Get(defaultRoomID) == nil {
		// The seeded default room has a logged creation record like any
		// other room, so its history_log_id is never null.
		s.rooms.Create(defaultRoomID, nil, false, "", roomlog.RoomRecord{Title: "General"})
	}
	s.files.RemoveStale(files)
	// A verification the server ended as it stopped, or one that a server
	// that offered no webhooks did not start, starts again.
	s.verifyPendingWebhooksLocked()
	s.unlock()
	go s.sweepPushes()
	if s.retaining() {
		s.mu.Lock()
		backlog := s.retainLocked(time.Now())
		s.unlock()
		s.sweeping.Add(1)
		go s.sweepHistory(s.nextPass(backlog))
	}
	names := make([]string, 0, len(extensions))
	for _, e := range config.Extensions.Extensions() {
		names = append(names, e.Name())
	}
	logger.Info("starting the extensions", "names", names)
	err = s.initExtensions(extensions)
	if err == nil {
		s.handler, err = s.buildHandler(s.routes)
	}
	if err == nil {
		err = s.startSignIn()
	}
	if err != nil {
		// Shutdown stops what the extensions started, and closes the store.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		return nil, err
	}
	return s, nil
}

// defaultRoomID is the seeded room that requests without room_id address
// (§3.5.1, §4.3) and that new guests join.
const defaultRoomID = "general"

// Handler returns the HTTP handler serving /ws, /healthz, the passkey related
// origins, the write, file, live text, and emoji catalog endpoints, the
// extensions' routes (Registrar.Handle), and StaticDir.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// buildHandler builds the server's routes with the extensions' routes,
// reporting a pattern that conflicts with another as an error.
func (s *Server) buildHandler(routes []route) (handler http.Handler, err error) {
	var pattern string
	defer func() {
		// http.ServeMux panics on a conflict.
		if recovered := recover(); recovered != nil {
			handler, err = nil, fmt.Errorf("route %q: %v", pattern, recovered)
		}
	}()
	mux := http.NewServeMux()
	mux.Handle("/ws", s.srv)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc(writePath, s.handleWrite)
	mux.HandleFunc(filePath, s.handleFile)
	mux.HandleFunc(livePath, s.handleLive)
	mux.HandleFunc(emojiPath, s.handleEmoji)
	for _, scheme := range s.schemes {
		if router, ok := scheme.(authn.Router); ok {
			router.Routes(mux)
		}
	}
	if s.config.StaticDir != "" {
		root := filepath.Clean(s.config.StaticDir)
		mux.Handle("/", http.FileServer(staticFS{http.Dir(root)}))
	} else {
		mux.HandleFunc("/", s.handleRoot)
	}
	for _, route := range routes {
		pattern = route.pattern
		mux.Handle(route.pattern, route.handler)
	}
	return mux, nil
}

// handleRoot answers the HTTP root of a server without a frontend
// (StaticDir): a browser that opens it goes to Config.ClientURL, with this
// server's WebSocket URL in the fragment, where it chooses an Apron app to
// open the server in. Any other path, or the root without ClientURL, is
// not found.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	client := s.config.ClientURL
	if client == "" || r.URL.Path != "/" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	server := webSocketURL(s.baseURL(r))
	if server == "" {
		http.NotFound(w, r)
		return
	}
	header := w.Header()
	header.Set("Location", apron.Link{Server: server}.URL(client))
	// The address depends on the Host the request came with.
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
}

// browser sends a browser that opens the WebSocket address itself, as
// someone who pastes it into one does, where the root sends it
// (handleRoot): to Config.ClientURL with the address, without StaticDir.
// Otherwise it is refused, as a request that is no WebSocket handshake is.
func (s *Server) browser(r *http.Request) string {
	if s.config.ClientURL == "" || s.config.StaticDir != "" {
		return ""
	}
	return apron.Link{Server: s.connectionAddress(r)}.URL(s.config.ClientURL)
}

// staticFS serves a built frontend without directory listings or dotfiles.
type staticFS struct{ root http.FileSystem }

func (f staticFS) Open(name string) (http.File, error) {
	for part := range strings.SplitSeq(path.Clean(name), "/") {
		if strings.HasPrefix(part, ".") {
			return nil, fs.ErrNotExist
		}
	}
	file, err := f.root.Open(name)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err == nil && info.IsDir() {
		// A directory is served only through its index.html.
		index, err := f.root.Open(strings.TrimSuffix(name, "/") + "/index.html")
		if err != nil {
			file.Close()
			return nil, fs.ErrNotExist
		}
		index.Close()
	}
	return file, nil
}

// ServeHTTP serves the Handler, so a Server is an http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	if s.StoreErr() != nil {
		// The server serves what it holds, but keeps none of it.
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"store_failed"}`))
		return
	}
	if closed {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// Shutdown tells active WebSockets to retry later, closes them, ends live
// text, and waits for the connection handlers to finish.
//
// It shuts the server down in this order: it stops taking connections and
// cancels the extensions' context (Host.Context), which ends their
// followers of the log (OnEvent, OnEventFrom, Follow), their OnHistory, and
// what Host.Go runs; it closes the connections, after what is queued for
// them; it waits for push deliveries, the sign-in schemes' work, and
// history retention's sweep; then it waits for the extensions' goroutines
// to return, which may still keep values (Host.Store) as they stop; and
// only then it writes the last changes and closes the store.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.stopped)
		s.extCancel()
		for _, e := range s.embeds.All() {
			e.endLive()
		}
		s.services.Stop()
		// The ends of timed mutes and coalesced statuses would find the
		// server closed: none is kept waiting past it.
		s.users.Stop()
		s.files.Close()
		s.faults.stop()
	}
	s.unlock()

	done := make(chan struct{})
	go func() {
		// Each connection is told to come back shortly, after what is
		// already queued for it.
		if s.srv != nil {
			_ = s.srv.Shutdown(ctx)
		}
		s.sweeping.Wait()
		s.push.Wait()
		s.hookWork.Wait()
		s.schemeWork.Wait()
		// Extensions may keep values as they stop, so the store closes
		// after them.
		s.extensionWork.Wait()
		s.mu.Lock()
		s.closeStoreLocked()
		s.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// nativeOrigin reports whether origin is a native app's, such as
// android:apk-key-hash:…, that the RP accepts as a ceremony's origin: a
// trusted app connects with it (§4.10). OriginPatterns match a host, and
// such an origin has none, so they cannot accept it; a browser never sends
// one.
func (s *Server) nativeOrigin(origin string) bool {
	if s.config.WebAuthn == nil || !protocol.IsKnownOpaqueOrigin(origin) {
		return false
	}
	if parsed, err := url.Parse(origin); err != nil || parsed.Host != "" {
		return false
	}
	return slices.Contains(s.config.WebAuthn.Config.RPOrigins, origin)
}

// clientKey identifies a connection's client for rate limits: its IP, or
// the /64 of an IPv6 address, which one household or host usually has.
func clientKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// clientIP is the address of the client that opened a request: with
// Config.ClientIPHeader, the last entry across every line of that header,
// which the proxy in front added itself (a client can send earlier ones),
// without a port; else, or when that is not an IP address, the
// connection's own address.
func (s *Server) clientIP(r *http.Request) string {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	header := s.config.ClientIPHeader
	if header == "" {
		return remote
	}
	values := strings.Split(strings.Join(r.Header.Values(header), ","), ",")
	entry := strings.TrimSpace(values[len(values)-1])
	if host, _, err := net.SplitHostPort(entry); err == nil {
		entry = host
	}
	entry = strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]")
	if net.ParseIP(entry) == nil {
		return remote
	}
	return entry
}

// baseURL is the configured PublicURL or the scheme and host the WebSocket
// request arrived on.
func (s *Server) baseURL(r *http.Request) string {
	if s.config.PublicURL != "" {
		return s.config.PublicURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return (&url.URL{Scheme: scheme, Host: r.Host}).String()
}

// connectionAddress is the WebSocket address a request came through
// (§1), such as a webhook's registration was made on (§4.9.4): its
// scheme, ws, or wss over TLS, its host, and its path, as the client used
// them, so that a server reachable at several addresses, such as a public
// one and a local one, names the one the client knows. A request for the
// host of Config.PublicURL came through it, behind a proxy that may end
// TLS and strip a path prefix: its address is PublicURL's WebSocket URL.
func (s *Server) connectionAddress(r *http.Request) string {
	if public := s.config.PublicURL; public != "" {
		if parsed, err := url.Parse(public); err == nil && strings.EqualFold(parsed.Host, r.Host) {
			return webSocketURL(public)
		}
	}
	if r.Host == "" {
		return webSocketURL(s.baseURL(r))
	}
	path := r.URL.Path
	if target, err := url.ParseRequestURI(r.RequestURI); err == nil && target.Path != "" {
		// The path as the client sent it, before a handler that strips a
		// prefix, such as http.StripPrefix.
		path = target.Path
	}
	scheme := "ws"
	if r.TLS != nil {
		scheme = "wss"
	}
	return (&url.URL{Scheme: scheme, Host: r.Host, Path: path}).String()
}

// stopConnection ends the connection at once.
func (c *client) stopConnection() { c.conn.Close() }

// closeWithError sends an error about the connection as a whole, without id
// (PROTOCOL.md §1.1), after the frames already queued, then closes the
// connection.
func (c *client) closeWithError(e *Error) { c.conn.CloseWithError(e) }

func (c *client) enqueue(value any) bool {
	return c.enqueueBatch(value)
}

// enqueueBatch keeps a sequence of protocol frames together in the writer's
// queue while each frame is still written as its own WebSocket message,
// such as a room_list result and the read cursors that follow it, without
// consuming one queue slot per frame or interleaving another broadcast
// between them. A slow client whose queue is full is disconnected: it
// cannot hold the room lock or the server's broadcast path.
func (c *client) enqueueBatch(values ...any) bool {
	if len(values) == 0 {
		return true
	}
	if c.conn.Closing() {
		return false
	}
	frames := make([]apron.Frame, 0, len(values))
	for _, value := range values {
		// A frame rendered once for many connections is shared as is; the
		// writer never modifies it.
		payload, rendered := value.(jsontext.Value)
		if !rendered {
			if payload = encodeJSON(value); payload == nil {
				c.stopConnection()
				return false
			}
		}
		frames = append(frames, apron.Frame(payload))
	}
	return c.conn.Send(frames...)
}

// operation handles one of the server's own methods, a method of the
// server.Server (server.Handler.Serve): it reads the request's params with
// its server.Decoder, and replies with reply.Send, or returns nil without replying,
// which answers {}, or an error. Operations whose
// results describe state reply while holding s.mu, so that a result
// reflects every notification sent before it on the connection, and after
// the notifications the request causes, which precede its result (§1).
type operation func(s *Server, c *client, r *server.Request, reply server.Reply[any]) *Error

func (s *Server) operations() map[string]operation {
	ops := map[string]operation{
		// ext:command_list (apron's extensions/ext_command_list.md).
		commandlist.Method: (*Server).listCommands,
	}
	accountOps(ops)
	if !s.config.DisablePush {
		ops["push_register"] = (*Server).registerPush
		ops["push_unregister"] = (*Server).unregisterPush
	}
	return ops
}

// readOnlyOps change nothing, so their results are not kept for
// deduplication (§1.2): a duplicate after the original finished runs again.
var readOnlyOps = map[string]bool{commandlist.Method: true}

// methodCapabilities are the capabilities of the server's own methods,
// which package apron/server lists in the server frame as it does its handlers'
// (server.Handler.Capability). A method of a capability that only some
// connections are told of, such as ext:account's, has none here, and its
// capability is in serverParams.
var methodCapabilities = map[string]string{
	// ext:command_list (apron's extensions/ext_command_list.md) lists the
	// commands that `command` runs.
	commandlist.Method: commandlist.Method,
}

// featureCapabilities are the capabilities of what the server does beyond
// its requests, which every connection is told of: the embeds it makes
// (§4.8), and the ext it keeps (§4.12).
var featureCapabilities = []string{"embed:upload", "embed:append", "embed:terminal", "ext"}

var _ http.Handler = (*Server)(nil)
