package federation

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond/internal/webhook"
)

// Waking. A mirror that sleeps between writes registers a webhook for its
// link on each connection (§4.9.4): of kind webhook, with the trigger
// records and the mode thin, at a URL on its own address's host, where it
// answers the owner's verification, checks each call's signature, and
// connects again. It registers whatever triggers server.push.webhook
// lists, as an owner that lets only links use records need not list it;
// without a webhook from the owner, or when the owner refuses it, it
// stays connected. One that stays connected, with no linger, removes the
// webhooks an earlier start registered (push_unregister by kind), and
// one whose token /remote revoke forgot answers the owner's calls with
// 410, which removes its webhook there.

// wakePath is where a mirror serves its webhooks, each owner's at a key of
// its own.
const wakePath = "/remote/wake/"

// wakeKey is the key of the URL the owner calls the mirror's webhook at.
func (m *mirror) wakeKey() string {
	sum := sha256.Sum256([]byte(m.p.address))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// webhookConfig is server.push.webhook (§4.9.4), of which the mirror
// reads the keys the owner signs its calls with.
type webhookConfig struct {
	SignatureKeys []string `json:"signature_keys"`
}

// registerWake registers the mirror's webhook on the connection, when the
// mirror sleeps (a linger) and the owner offers webhooks, and reports
// whether it did; with no linger, it removes the webhooks registered
// before.
func (m *mirror) registerWake(ctx context.Context, conn *client.Conn) bool {
	raw, ok := conn.ServerInfo().Push["webhook"]
	var config webhookConfig
	if !ok || json.Unmarshal(raw, &config) != nil {
		return false
	}
	if m.f.Settings.Linger <= 0 {
		// Such as one a start with a linger registered: the owner would
		// call a mirror that is connected for each record.
		if _, _, err := m.call(ctx, conn, "", "push_unregister", map[string]any{"kind": "webhook"}, false); err != nil {
			m.f.host.Logger().Warn("removing the mirror's webhooks on the owner", "owner", m.p.address, "error", err)
		}
		return false
	}
	var keys []ed25519.PublicKey
	for _, text := range config.SignatureKeys {
		if key, err := webhook.ParsePublic(text); err == nil {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return false
	}
	// The endpoint ID of a registration before, which the owner may have
	// removed since, is not this one's: its verification, which may come
	// first, waits for the result (webhookKeys).
	m.mu.Lock()
	m.keys, m.endpointID = keys, ""
	m.mu.Unlock()
	result, _, err := m.call(ctx, conn, "", "push_register", map[string]any{
		"kind": "webhook", "url": m.f.wakeBase + wakePath + m.wakeKey(), "triggers": []string{"records"}, "mode": "thin",
	}, false)
	var registered struct {
		EndpointID string `json:"endpoint_id"`
	}
	if err != nil || json.Unmarshal(result, &registered) != nil || registered.EndpointID == "" {
		m.f.host.Logger().Warn("the owner took no webhook: the mirror stays connected", "owner", m.p.address, "error", err)
		return false
	}
	m.mu.Lock()
	m.endpointID = registered.EndpointID
	m.mu.Unlock()
	return true
}

// wakeHandler serves the mirrors' webhooks.
type wakeHandler struct{ f *Federation }

func (h wakeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f := h.f
	key := r.PathValue("key")
	var m *mirror
	f.mu.Lock()
	for _, p := range f.peers {
		if p.mirror != nil && p.mirror.token != "" && p.mirror.wakeKey() == key {
			m = p.mirror
		}
	}
	f.mu.Unlock()
	if m == nil {
		// A URL this server no longer serves, such as one of a mirror
		// whose token /remote revoke forgot, which removes the
		// registration (§4.9.1).
		w.WriteHeader(http.StatusGone)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	endpointID, keys := m.webhookKeys(r.Context(), r.Header.Get("webhook-challenge") != "")
	if len(keys) == 0 || endpointID == "" {
		// Registered on a connection before a restart: a call still
		// wakes the mirror, which registers again.
		m.wakeUp()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	timestamp, _ := strconv.ParseInt(r.Header.Get("webhook-timestamp"), 10, 64)
	if webhook.Verify(r.Header.Get("webhook-signature"), keys, endpointID, r.Header.Get("webhook-id"), timestamp, body) != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if challenge := r.Header.Get("webhook-challenge"); challenge != "" {
		w.Header().Set("webhook-challenge-response", webhook.ChallengeResponse(keys[0], endpointID, challenge))
		w.WriteHeader(http.StatusOK)
		return
	}
	// A connected mirror has the record live, or will have it: the call
	// keeps it from closing meanwhile. One that sleeps connects.
	m.mu.Lock()
	connected := m.conn != nil
	m.active = time.Now()
	m.mu.Unlock()
	if !connected {
		m.wakeUp()
	}
	w.WriteHeader(http.StatusNoContent)
}

// webhookKeys are the endpoint ID and the owner's keys of the mirror's
// webhook; for a verification, which may come before the push_register
// result does, it waits for them a moment.
func (m *mirror) webhookKeys(ctx context.Context, verifying bool) (string, []ed25519.PublicKey) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		m.mu.Lock()
		endpointID, keys := m.endpointID, m.keys
		m.mu.Unlock()
		if endpointID != "" || !verifying || time.Now().After(deadline) {
			return endpointID, keys
		}
		select {
		case <-ctx.Done():
			return endpointID, keys
		case <-time.After(20 * time.Millisecond):
		}
	}
}
