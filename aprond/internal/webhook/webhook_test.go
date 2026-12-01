package webhook

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The examples of Standard Webhooks (spec/standard-webhooks.md, asymmetric
// signatures) and its endpoint verification (spec/extensions/
// endpoint-verification.md).
const (
	exampleSecret     = "whsk_4uKPjji/dhB8w6GW3YYDnIMYvXcdHrvH6lidTr4Z+EY="
	examplePublic     = "whpk_uWKK13PfwqyOgrqT0OrWKcS2uVD7e89+oUKnkoPjx7w="
	exampleEndpoint   = "ep_2fVZdC8Kx9TR4ZoCqHWt3NnLgRb"
	exampleMsgID      = "msg_2KWPBgLlAfxdpx2AI54pPJ85f4W"
	exampleTimestamp  = 1674087231
	exampleBody       = `{"type":"contact.created","timestamp":"2022-11-03T20:26:10.344522Z","data":{"id":"1f81eb52-5198-4599-803e-771906343485"}}`
	exampleSignature  = "v2a,kG9XaxZjAEpKB8KeQQb5G1Xp73YH5Rf5gxoWe7cg1kYMiyspdtZXe9w+dAwKeOurAwxfqmlOG/QR4m9s37DzAg=="
	exampleChallenge  = "0njH7N3kV5eXPB+/eh+eoA2Ahvz2JgNp0iC/BLOl6yM="
	exampleWEVAnswer  = "v2a,t0RDFhzk7OtVzgvMsjuXnodSWuby2BVX+zPqw2/ksUk="
	exampleWEVSymOnly = "v1,2WoO4Z1kjgoudcvk4PX/8LDD6FNJDEUHMtYqZpNx/FA="
)

func TestStandardWebhooksExamples(t *testing.T) {
	key, err := ParseKey(exampleSecret)
	if err != nil {
		t.Fatal(err)
	}
	if key.String() != exampleSecret || key.Public() != examplePublic {
		t.Fatalf("key %s, public %s", key.String(), key.Public())
	}
	signature := Sign([]*Key{key}, exampleEndpoint, exampleMsgID, exampleTimestamp, []byte(exampleBody))
	if signature != exampleSignature {
		t.Fatalf("signature %s, want %s", signature, exampleSignature)
	}
	public, err := ParsePublic(examplePublic)
	if err != nil {
		t.Fatal(err)
	}
	trusted := []ed25519.PublicKey{public}
	if err := Verify(exampleSignature, trusted, exampleEndpoint, exampleMsgID, exampleTimestamp, []byte(exampleBody)); err != nil {
		t.Fatal(err)
	}
	// The endpoint ID is signed: the same call for another endpoint fails.
	if Verify(exampleSignature, trusted, "ep_other", exampleMsgID, exampleTimestamp, []byte(exampleBody)) == nil {
		t.Fatal("a signature for another endpoint verified")
	}
	if Verify(exampleSignature, trusted, exampleEndpoint, exampleMsgID, exampleTimestamp+1, []byte(exampleBody)) == nil {
		t.Fatal("a signature for another timestamp verified")
	}
	// A header of several signatures, of other schemes too, verifies by
	// any of them.
	if err := Verify("v1,K5oZfzN95Z9UVu1EsfQmfVNQhnkZ2pj9o9NDN/H/pI4= "+exampleSignature, trusted, exampleEndpoint, exampleMsgID, exampleTimestamp, []byte(exampleBody)); err != nil {
		t.Fatal(err)
	}

	if got := ChallengeResponse(public, exampleEndpoint, exampleChallenge); got != exampleWEVAnswer {
		t.Fatalf("challenge response %s, want %s", got, exampleWEVAnswer)
	}
	if !CheckChallengeResponse(exampleWEVAnswer, []*Key{key}, exampleEndpoint, exampleChallenge) {
		t.Fatal("the example answer does not check")
	}
	for _, wrong := range []string{exampleWEVSymOnly, exampleWEVAnswer + " " + exampleWEVAnswer, strings.TrimPrefix(exampleWEVAnswer, "v2a,"), ""} {
		if CheckChallengeResponse(wrong, []*Key{key}, exampleEndpoint, exampleChallenge) {
			t.Fatalf("%q checks", wrong)
		}
	}
	other, _ := NewKey()
	if !CheckChallengeResponse(exampleWEVAnswer, []*Key{other, key}, exampleEndpoint, exampleChallenge) {
		t.Fatal("an answer with the second key does not check")
	}
	if CheckChallengeResponse(exampleWEVAnswer, []*Key{key}, exampleEndpoint+"x", exampleChallenge) {
		t.Fatal("an answer for another endpoint checks")
	}
}

func TestSignWithSeveralKeys(t *testing.T) {
	a, _ := NewKey()
	b, _ := NewKey()
	header := Sign([]*Key{a, b}, "wh_1", "msg_1", 5, []byte("{}"))
	if parts := strings.Fields(header); len(parts) != 2 {
		t.Fatalf("header %q", header)
	}
	for _, k := range []*Key{a, b} {
		public, err := ParsePublic(k.Public())
		if err != nil {
			t.Fatal(err)
		}
		if err := Verify(header, []ed25519.PublicKey{public}, "wh_1", "msg_1", 5, []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", "whsk_", "whsk_AAAA", "whpk_" + strings.Repeat("A", 44)} {
		if _, err := ParseKey(bad); err == nil {
			t.Fatalf("ParseKey(%q) succeeded", bad)
		}
	}
}

func TestTokens(t *testing.T) {
	tokens := NewTokens()
	now := time.UnixMilli(1724803200000)
	grant := Grant{User: "bot_ada", Endpoint: "wh_1", Expires: now.Add(15 * time.Minute)}
	token := tokens.Mint(grant)
	if !strings.HasPrefix(token, TokenPrefix) {
		t.Fatal(token)
	}
	got, ok := tokens.Parse(token, now)
	if !ok || got.User != grant.User || got.Endpoint != grant.Endpoint || !got.Expires.Equal(grant.Expires) {
		t.Fatalf("parsed %+v %v", got, ok)
	}
	if _, ok := tokens.Parse(token, grant.Expires); ok {
		t.Fatal("an expired token parsed")
	}
	if _, ok := NewTokens().Parse(token, now); ok {
		t.Fatal("another secret's token parsed")
	}
	tampered := strings.Replace(token, TokenPrefix, TokenPrefix+"x", 1)
	if _, ok := tokens.Parse(tampered, now); ok {
		t.Fatal("a tampered token parsed")
	}
	if got.Rooms != nil || tokens.NamesRoom(got, "general") {
		t.Fatalf("a token without rooms names one: %+v", got)
	}
}

// A token names the rooms its call listed, as tags of its secret: each
// once, at most MaxRooms, and no other.
func TestTokenRooms(t *testing.T) {
	tokens := NewTokens()
	now := time.UnixMilli(1724803200000)
	rooms := []string{"general", "1724803312001", "general"}
	for i := range MaxRooms + 10 {
		rooms = append(rooms, "room-"+strconv.Itoa(i))
	}
	token := tokens.Mint(Grant{User: "bot_ada", Endpoint: "wh_1", Expires: now.Add(time.Minute), Rooms: rooms})
	got, ok := tokens.Parse(token, now)
	if !ok {
		t.Fatal("did not parse")
	}
	for _, id := range []string{"general", "1724803312001", "room-0", "room-" + strconv.Itoa(MaxRooms-3)} {
		if !tokens.NamesRoom(got, id) {
			t.Errorf("does not name %s", id)
		}
	}
	for _, id := range []string{"ops", "room-" + strconv.Itoa(MaxRooms-2), ""} {
		if tokens.NamesRoom(got, id) {
			t.Errorf("names %s", id)
		}
	}
	if NewTokens().NamesRoom(got, "general") {
		t.Error("another secret names the room")
	}
	if len(token) > 3000 {
		t.Errorf("a token of %d rooms is %d characters", MaxRooms, len(token))
	}
}

func TestClientSendsStandardHeaders(t *testing.T) {
	key, _ := NewKey()
	public, _ := ParsePublic(key.Public())
	var seen http.Header
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		body = make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		if challenge := r.Header.Get("webhook-challenge"); challenge != "" {
			w.Header().Set("webhook-challenge-response", ChallengeResponse(public, "wh_1", challenge))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/busy") {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/jsonl")
		_, _ = w.Write([]byte(`{"method":"activity","params":{}}` + "\n"))
	}))
	defer server.Close()
	client := NewClient(true)
	now := time.Unix(1724803201, 0)
	response := client.Send(context.Background(), Request{URL: server.URL + "/apron", Keys: []*Key{key}, EndpointID: "wh_1", MsgID: "msg_1", Body: []byte(`{"method":"webhook"}`), Now: now})
	if !response.OK() || string(response.Body) != `{"method":"activity","params":{}}`+"\n" {
		t.Fatalf("response %+v", response)
	}
	timestamp, _ := strconv.ParseInt(seen.Get("webhook-timestamp"), 10, 64)
	if seen.Get("Content-Type") != "application/json" || seen.Get("webhook-id") != "msg_1" || timestamp != now.Unix() {
		t.Fatalf("headers %v", seen)
	}
	if err := Verify(seen.Get("webhook-signature"), []ed25519.PublicKey{public}, "wh_1", "msg_1", timestamp, body); err != nil {
		t.Fatal(err)
	}
	challenge := NewChallenge()
	response = client.Send(context.Background(), Request{URL: server.URL + "/apron", Keys: []*Key{key}, EndpointID: "wh_1", MsgID: "verify_1", Body: []byte(`{}`), Challenge: challenge, Now: now})
	if response.Status != http.StatusNoContent || !CheckChallengeResponse(response.ChallengeResponse, []*Key{key}, "wh_1", challenge) {
		t.Fatalf("verification %+v", response)
	}
	response = client.Send(context.Background(), Request{URL: server.URL + "/busy", Keys: []*Key{key}, EndpointID: "wh_1", MsgID: "msg_2", Body: []byte(`{}`), Now: now})
	if response.Status != http.StatusServiceUnavailable || response.RetryAfter != 7*time.Second {
		t.Fatalf("busy %+v", response)
	}
	// Internal addresses are refused unless allowed.
	if response := NewClient(false).Send(context.Background(), Request{URL: server.URL, Keys: []*Key{key}, EndpointID: "wh_1", MsgID: "m", Body: []byte(`{}`), Now: now}); response.Err == nil {
		t.Fatalf("internal address reached: %+v", response)
	}
}

// A redirect is never followed, for a call or a verification: its status
// is the answer, which is no 2xx, so the call fails, and the location it
// names gets nothing.
func TestClientFollowsNoRedirect(t *testing.T) {
	key, _ := NewKey()
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Store(true)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := NewClient(true)
	for _, challenge := range []string{"", NewChallenge()} {
		response := client.Send(context.Background(), Request{URL: server.URL + "/apron", Keys: []*Key{key}, EndpointID: "wh_1", MsgID: "msg_1", Body: []byte(`{}`), Challenge: challenge, Now: time.Now()})
		if response.Status != http.StatusTemporaryRedirect || response.OK() || followed.Load() {
			t.Fatalf("challenge %q: %+v, followed %v", challenge, response, followed.Load())
		}
	}
}

// The example call of PROTOCOL.md §4.9.4 is signed with the key that the
// example server frame of §4.9 lists, over its body exactly as shown, for
// the endpoint_id of the example push_register result.
func TestProtocolExampleCall(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/apron/PROTOCOL.md")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no testdata/apron: run git submodule update --init testdata/apron")
	}
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	start := strings.Index(doc, "```http\nPOST /apron HTTP/1.1\n")
	if start < 0 {
		t.Fatal("no example call in PROTOCOL.md")
	}
	request := doc[start+len("```http\n"):]
	request = request[:strings.Index(request, "\n```")]
	head, body, ok := strings.Cut(request, "\n\n")
	if !ok {
		t.Fatal("the example call has no body")
	}
	headers := map[string]string{}
	for line := range strings.SplitSeq(head, "\n") {
		if name, value, ok := strings.Cut(line, ": "); ok {
			headers[strings.ToLower(name)] = value
		}
	}
	key := regexp.MustCompile(`"signature_keys": \["(whpk_[^"]+)"\]`).FindStringSubmatch(doc)
	endpoint := regexp.MustCompile(`"result": \{"endpoint_id": "([^"]+)", "state": "verifying"\}`).FindStringSubmatch(doc)
	if key == nil || endpoint == nil {
		t.Fatal("no signature key or endpoint_id in PROTOCOL.md's examples")
	}
	public, err := ParsePublic(key[1])
	if err != nil {
		t.Fatal(err)
	}
	timestamp, _ := strconv.ParseInt(headers["webhook-timestamp"], 10, 64)
	if err := Verify(headers["webhook-signature"], []ed25519.PublicKey{public}, endpoint[1], headers["webhook-id"], timestamp, []byte(body)); err != nil {
		t.Fatalf("the example call (endpoint %s, id %s, timestamp %d): %v", endpoint[1], headers["webhook-id"], timestamp, err)
	}
}
