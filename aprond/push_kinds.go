package aprond

import (
	"encoding/json/jsontext"
	"strings"

	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
)

// pushKind is a push kind the server implements (§4.9): its name and the
// wake scopes it supports (push.Kind), how push_register reads the fields
// of its own, what server.push advertises of it, and how its pushes reach
// their endpoint. pushKinds holds one for each of push.Kinds, so a kind is
// added, or retired, there and here.
type pushKind struct {
	push.Kind
	// register reads the kind's own fields of a push_register into p,
	// which holds the url, token, and push_id that registerPush reads for
	// every kind, and checks them.
	register func(r *server.Request, p *pushRegistration) *Error
	// config is the kind's configuration in server.push, nil when the
	// server does not offer the kind.
	config func(s *Server) any
	// deliver hands a push to the kind's deliverer, which calls done with
	// the endpoint's status, or 0 for none; latest is as for
	// webpush.Deliverer.Deliver.
	deliver func(s *Server, p *pushRegistration, payload []byte, urgency, latest string, done func(status int))
}

// pushKinds are the kinds push_register accepts, in the order of
// push.Kinds.
var pushKinds = []pushKind{
	{Kind: push.Relay, register: registerRelay, config: relayConfig, deliver: (*Server).deliverWebPush},
	{Kind: push.Webpush, register: registerWebpush, config: webpushConfig, deliver: (*Server).deliverWebPush},
}

// pushKindNamed returns the kind of a name, and whether the server
// implements it.
func pushKindNamed(name string) (pushKind, bool) {
	for _, kind := range pushKinds {
		if kind.Name == name {
			return kind, true
		}
	}
	return pushKind{}, false
}

// pushKindNames lists the kinds push_register accepts, as a phrase, such
// as "relay and webpush".
func pushKindNames() string {
	names := make([]string, len(pushKinds))
	for i, kind := range pushKinds {
		names[i] = kind.Name
	}
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// pushConfig is server.push (§4.9): the configuration of each kind the
// server offers, and wake, the scopes those kinds support, as version 10
// advertises them.
func (s *Server) pushConfig() map[string]jsontext.Value {
	config := make(map[string]jsontext.Value, len(pushKinds)+1)
	var wake wakeScope
	for _, kind := range pushKinds {
		if value := kind.config(s); value != nil {
			config[kind.Name] = encodeJSON(value)
			wake |= kind.Wake
		}
	}
	config["wake"] = encodeJSON(wake.Names())
	return config
}

// registerRelay reads a relay's keys, which are optional (§4.9.2): with
// them, its pushes are encrypted as for webpush, and the token, if any, is
// their bearer.
func registerRelay(r *server.Request, p *pushRegistration) *Error {
	keys, err := parseKeysParam(r)
	if err != nil {
		return err
	}
	p.Keys = keys
	return nil
}

// relayConfig is the server frame's push.relay (§4.9.2), which has no
// fields.
func relayConfig(*Server) any { return struct{}{} }

// registerWebpush reads a subscription's keys, which webpush requires
// (§4.9.2). A webpush subscription has no bearer token.
func registerWebpush(r *server.Request, p *pushRegistration) *Error {
	keys, err := parseKeysParam(r)
	if err != nil {
		return err
	}
	if keys == nil {
		return invalidParams("A webpush registration needs keys with p256dh and auth")
	}
	p.Keys, p.Token = keys, ""
	return nil
}

// webpushConfig is the server frame's push.webpush (§4.9.2), the server's
// VAPID public key; webpush is offered only with one.
func webpushConfig(s *Server) any {
	if s.push.VAPID == nil {
		return nil
	}
	return webpushKind{Key: s.push.VAPID.Public}
}

// webpushKind is the server frame's push.webpush (§4.9).
type webpushKind struct {
	Key string `json:"key"`
}

// deliverWebPush hands a push to the deliverer that POSTs relay and
// webpush pushes (webpush.Deliverer).
func (s *Server) deliverWebPush(p *pushRegistration, payload []byte, urgency, latest string, done func(status int)) {
	s.push.Deliver(p.Target(), payload, urgency, latest, done)
}
