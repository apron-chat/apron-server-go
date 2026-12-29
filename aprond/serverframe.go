package aprond

import (
	"encoding/json/jsontext"
	"maps"
	"slices"
	"strconv"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/editors"
	emojiext "github.com/apron-chat/apron-server-go/apron/ext/emoji"
	"github.com/apron-chat/apron-server-go/apron/ext/pushfilters"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/ext/settings"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/internal/auth/external"
	"github.com/apron-chat/apron-server-go/internal/auth/passkey"
	"github.com/apron-chat/apron-server-go/internal/authn"
)

// frameView is what a connection's server frame (§3.1) depends on, beside
// the server's own state. Connections of the same view get the same frame,
// which is made once for all of them (announceFramesLocked).
type frameView struct {
	// baseURL starts the URLs the frame gives, such as the emoji
	// catalog's.
	baseURL string
	// revealed is set for a connection that gets the whole frame: once it
	// is signed in, or before when anyone may sign in as a guest anyway.
	// Before a sign-in that only some may make, the frame holds what
	// signing in needs: not the default room's description, the custom
	// emoji, or what extensions advertise.
	revealed bool
	// defaultRoom is the room_id of the default room of the connection's
	// user's tier, or a new guest's for someone who has not signed in
	// (View), whose description is the frame's where it would be
	// general's, when the two differ; "" otherwise, and always while no
	// tier has a default room.
	defaultRoom string
}

// frameViewLocked is the view of a connection whose URLs start with
// baseURL, signed in as u, nil before it signs in.
func (s *Server) frameViewLocked(baseURL string, u *userState) frameView {
	view := frameView{baseURL: baseURL, revealed: u != nil || s.guestsAllowedLocked()}
	if len(s.access.defaultRooms) > 0 {
		if defaultRoom := s.defaultRoomLocked(u); defaultRoom != nil && defaultRoom.ID() != defaultRoomID {
			theirs, _ := s.profileValueForLocked("description", defaultRoom.ID())
			general, _ := s.profileValueLocked("description")
			if theirs != general {
				view.defaultRoom = defaultRoom.ID()
			}
		}
	}
	return view
}

// refreshFrameLocked sends c a new server frame when its view as the
// connection of u, the user it is signed in as or is about to be, is not
// the one it was last sent (client.sentView), as when a sign-in reveals
// the whole frame (§3.1). A connection of the same view is sent nothing.
func (s *Server) refreshFrameLocked(c *client, u *userState) {
	view := s.frameViewLocked(c.baseURL, u)
	if view == c.sentView {
		return
	}
	c.sentView = view
	c.conn.SendServerInfo(s.serverParams(view))
}

// announceFramesLocked sends a new server frame (§3.1) to every
// connection, signed in or not, of a view whose frame changed, as changed
// reports: each view's frame is made and encoded once, for all of its
// connections (server.ServerFrame).
func (s *Server) announceFramesLocked(changed func(frameView) bool) {
	frames := make(map[frameView]server.ServerFrame)
	for c := range s.clients {
		view := s.frameViewLocked(c.baseURL, c.user)
		frame, seen := frames[view]
		if !seen {
			if changed(view) {
				made, err := s.srv.NewServerFrame(s.serverParams(view))
				if err != nil {
					s.logger.Error("apron: encoding the server frame", "error", err)
				}
				frame = made
			}
			frames[view] = frame
		}
		// The zero frame, of a view whose frame is the same, sends nothing.
		if c.conn.SendServerFrame(frame) {
			c.sentView = view
		}
	}
}

// everyView reports that the frame of every view changed.
func everyView(frameView) bool { return true }

// serverParams is the `server` frame (PROTOCOL.md §3.1) for a connection
// of view: its URLs start with view.baseURL, and it is whole when
// view.revealed. Package apron/server adds the protocol version and the
// ping interval. Callers hold s.mu.
func (s *Server) serverParams(view frameView) apron.ServerInfo {
	baseURL, revealed := view.baseURL, view.revealed
	authSchemes := s.authSchemesLocked()
	signup := s.signupSchemesLocked(authSchemes)
	info := apron.ServerInfo{
		Agent: "apron-go/" + strconv.Itoa(apron.Version),
		// Package apron/server adds the capability of each handler and method the
		// server has, such as rooms, status, and ext:command_list
		// (methodCapabilities), so this lists only what no method stands
		// for: what the server keeps and does beyond its requests, and the
		// extensions that need no method, or that only some connections
		// are told of.
		Capabilities: slices.Clone(featureCapabilities),
		Auth:         authSchemes,
		// The optional statuses accepted with `me` (§4.5); online and ""
		// always are, and are not listed.
		Status: optionalStatuses,
	}
	if s.builtin(editors.Key) {
		// ext:editors (editors.go) needs no method or data of its own.
		info.Capabilities = append(info.Capabilities, "ext:"+editors.Key)
	}
	if slices.Contains(authSchemes, external.Name) {
		// ext:oauth: external sign-in's OAuth extras (SERVER.md), the
		// server's own authorization server metadata and token endpoint,
		// or its protected resource metadata naming another issuer. A
		// client needs it to sign in, so it is listed before.
		info.Capabilities = append(info.Capabilities, "ext:oauth")
	}
	if revealed && s.builtin(accountExt) && (len(s.config.Delegation) > 0 || slices.ContainsFunc(s.schemes, func(scheme authn.Scheme) bool {
		_, ok := scheme.(authn.Credentials)
		return ok
	})) {
		// ext:account (account.go): credentials, such as passkeys, and
		// other sessions, and, with Config.Delegation, the grants to
		// links (account.delegate, account.delegations, and
		// account.delegation_revoke), which a server without passkeys
		// has too.
		info.Capabilities = append(info.Capabilities, "ext:"+accountExt)
	}
	if revealed && len(s.links) > 0 {
		// ext:remote (link.go): the server has links, whose remote users
		// and copies carry ext.remote, which a client with the capability
		// shows as theirs.
		info.Capabilities = append(info.Capabilities, "ext:"+remote.Key)
	}
	var ext apron.Ext
	if catalog, offered := s.emojiExt(baseURL); offered && revealed && s.builtin(emojiext.Key) {
		info.Capabilities = append(info.Capabilities, "ext:"+emojiext.Key)
		ext = ext.With(emojiext.Key, catalog)
	}
	if !s.config.DisablePush {
		// Each kind's configuration carries the triggers the server
		// supports for it (§4.9).
		kinds := map[string]jsontext.Value{}
		if s.offersKind(push.WebPush) {
			supported := push.Supported(push.WebPush).Names()
			kinds[push.WebPush] = encodeJSON(webpushConfig{VAPIDKey: s.push.VAPID.Public, Triggers: supported})
		}
		if s.offersKind(push.Webhook) {
			kinds[push.Webhook] = encodeJSON(s.webhookConfigLocked())
			// ext:push_filters (apron's extensions/ext_push_filters.md):
			// the filters of the trigger reactions, which only webhooks
			// support.
			info.Capabilities = append(info.Capabilities, "ext:"+pushfilters.Key)
		}
		if len(kinds) > 0 {
			info.Push = kinds
		}
	}
	roomDescribes := false
	for _, field := range profileFields {
		if value, source := s.profileValueForLocked(field, view.defaultRoom); value != "" && (revealed || source != fromRoom) {
			switch field {
			case "title":
				info.Title = value
			case "description":
				info.Description, roomDescribes = value, source == fromRoom
			case "avatar":
				info.Avatar = value
			}
		}
	}
	// The operator's welcome, else the access policy's (Greeter), unless
	// the default room's description, which admins write for those it
	// greets, is the frame's.
	switch {
	case s.config.Welcome != "":
		info.Welcome = s.config.Welcome
	case !roomDescribes:
		info.Welcome = s.access.offered.welcome
	}
	if s.config.MaxPrivateRooms > 0 && s.builtin(settings.Key) {
		// ext:settings (apron's extensions/ext_settings.md): read_cursors
		// is absent, so true, since the server keeps read_message_id
		// (§4.6).
		info.Capabilities = append(info.Capabilities, "ext:"+settings.Key)
		ext = ext.With(settings.Key, settings.Ext{PrivateRooms: s.config.MaxPrivateRooms})
	}
	// Each extension that advertises (Host.Advertise) adds its capability,
	// ext:<name>, and its data under its name in ext (EXTENSIONS.md).
	for _, name := range slices.Sorted(maps.Keys(s.advertised)) {
		if !revealed && !s.advertised[name].public {
			continue
		}
		info.Capabilities = append(info.Capabilities, "ext:"+name)
		if value := s.advertised[name].value; len(value) > 0 {
			if ext == nil {
				ext = make(apron.Ext)
			}
			ext[name] = value
		}
	}
	info.Ext = ext
	if !slices.Equal(signup, authSchemes) {
		info.Signup = signup
	}
	return info
}

// authSchemesLocked is the server frame's auth (§3.2): the sign-in schemes,
// token with any, and guest where guests may sign in.
func (s *Server) authSchemesLocked() []string {
	var authSchemes []string
	for _, scheme := range s.schemes {
		authSchemes = append(authSchemes, scheme.Name())
	}
	if len(authSchemes) > 0 {
		authSchemes = append(authSchemes, "token")
	}
	if s.guestsAllowedLocked() {
		authSchemes = append(authSchemes, "guest")
	}
	return authSchemes
}

// signupSchemesLocked is the server frame's signup (§3.2), which lists the
// schemes of authSchemes that can create an account. Token makes one only
// with an invitation (PROTOCOL.md Appendix B.3), which it is listed for
// where an access policy decides on newcomers, as lobby and private mode
// do, which send them for an invite link, and as apron-server-cloudflare
// lists it, so that a closed Lobby, or a private server, lists the way in
// it has; elsewhere, as in public mode, it only resumes an account here.
// Email, external sign-in, and guest start one,
// and so does a passkey registration where sign-up is open
// (signUpLocked), on a connection that is not signed in (§4.10).
// Elsewhere a registration makes an account only with an invitation, so
// webauthn is no way to sign up. An invitation does not put it back, since
// signup tells every client what it can do, and an invitation is a secret
// one person was given; an invited client registers anyway, as webauthn
// stays in auth. With GuestFirstPasskeys a registration makes an account
// only of a signed-in guest, so signup lists guest but not webauthn, which
// tells clients to sign in as a guest first. A scheme the access policy
// does not list (Access.SignUpSchemes), as where it takes in only the
// invited, is left out too, unless an extension's allowlist names anyone,
// since a client of theirs may sign up with it then.
func (s *Server) signupSchemesLocked(authSchemes []string) []string {
	signUp := s.signUpLocked()
	return slices.DeleteFunc(slices.Clone(authSchemes), func(scheme string) bool {
		switch {
		case scheme == "token":
			return s.access.policy == nil
		case scheme == passkey.Name && (!signUp.Open || s.config.GuestFirstPasskeys):
			return true
		case scheme == "guest", s.access.policy == nil:
			return false
		}
		return !s.listsLocked(scheme) && s.allowlist == nil
	})
}

// webpushConfig is the server frame's push.webpush (§4.9.3).
type webpushConfig struct {
	VAPIDKey string   `json:"vapid_key"`
	Triggers []string `json:"triggers"`
}
