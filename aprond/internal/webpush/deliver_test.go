package webpush

import (
	"crypto/ecdh"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRefusesInternalAddresses(t *testing.T) {
	var hits atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer relay.Close()
	deliverer := NewDeliverer(false)
	called := false
	deliverer.Deliver(testTarget(t, "u", relay.URL), []byte("{}"), "normal", func(status int) { called = status != 0 })
	deliverer.Wait()
	if hits.Load() != 0 || called {
		t.Fatalf("delivered to a loopback address: hits=%d called=%v", hits.Load(), called)
	}
	if _, problem := CheckURL("http://relay.example/p", false); problem == "" {
		t.Fatal("http push URL accepted unless insecure")
	}
	// Internal address literals, localhost, and hosts ending in a dot are
	// refused at registration.
	for _, endpoint := range []string{"https://10.0.0.1/p", "https://[::1]/p", "https://[fd00::1]:8443/p", "https://169.254.169.254/p", "https://localhost/p", "https://push.localhost/p", "https://192.0.2.1/p", "https://push.example.net./p", "mailto:a@b.example"} {
		if _, problem := CheckURL(endpoint, false); problem == "" {
			t.Errorf("%s accepted", endpoint)
		}
	}
	// Endpoints are kept in one form: scheme and host lowercased, no
	// default port.
	for endpoint, want := range map[string]string{
		"https://93.184.215.14/p":                   "https://93.184.215.14/p",
		"https://fcm.googleapis.com/fcm/send/x":     "https://fcm.googleapis.com/fcm/send/x",
		"HTTPS://FCM.GoogleAPIs.com:443/fcm/send/x": "https://fcm.googleapis.com/fcm/send/x",
		"https://push.example.net:8443/A?b=C":       "https://push.example.net:8443/A?b=C",
		"https://[2606:4700::1111]:443/p":           "https://[2606:4700::1111]/p",
	} {
		if got, problem := CheckURL(endpoint, false); got != want {
			t.Errorf("%s normalized to %q (%s), want %q", endpoint, got, problem, want)
		}
	}
}

// testDeliverer is a deliverer with a VAPID key, and testTarget a
// subscription of its own, so that deliveries reach their endpoint.
func testDeliverer(t *testing.T) *Deliverer {
	t.Helper()
	deliverer := NewDeliverer(true)
	key, err := NewVAPIDKey()
	if err != nil {
		t.Fatal(err)
	}
	deliverer.VAPID = key
	return deliverer
}

func testTarget(t *testing.T, userID, url string) Target {
	t.Helper()
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, authSecretBytes)
	_, _ = rand.Read(auth)
	return Target{UserID: userID, URL: url, Keys: &Keys{P256DH: private.PublicKey().Bytes(), Auth: auth}}
}

// Lanes are per host, ignoring case.
func TestLanesIgnoreCase(t *testing.T) {
	release := make(chan struct{})
	var count atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		count.Add(1)
		<-release
	}))
	defer relay.Close()
	deliverer := testDeliverer(t)
	// Fill the host's lane so later deliveries wait.
	local := strings.Replace(relay.URL, "127.0.0.1", "localhost", 1)
	for range maxPushPerHost {
		deliverer.Deliver(testTarget(t, "filler", local+"/busy"), []byte("{}"), "normal", func(int) {})
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && count.Load() < maxPushPerHost; time.Sleep(5 * time.Millisecond) {
	}
	upper := strings.Replace(relay.URL, "127.0.0.1", "LocalHost", 1)
	deliverer.Deliver(testTarget(t, "u", upper+"/other"), []byte("{}"), "high", func(int) {})
	deliverer.mu.Lock()
	lanes := len(deliverer.hosts)
	deliverer.mu.Unlock()
	close(release)
	deliverer.Wait()
	if lanes != 1 || count.Load() != maxPushPerHost+1 {
		t.Fatalf("lanes %d, deliveries %d", lanes, count.Load())
	}
}

func TestLanesIsolateStalledRelays(t *testing.T) {
	release := make(chan struct{})
	var stalled atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stalled.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	delivered := make(chan struct{}, 1)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer fast.Close()
	deliverer := testDeliverer(t)
	defer func() {
		close(release)
		deliverer.Wait()
	}()

	// One user queues at most maxPushQueuedPerUser deliveries; done hears
	// of each one past that as Dropped.
	dropped := make(chan int, 5)
	for i := range maxPushQueuedPerUser + 5 {
		done := func(int) {}
		if i >= maxPushQueuedPerUser {
			done = func(status int) { dropped <- status }
		}
		deliverer.Deliver(testTarget(t, "spammer", slow.URL+"/slow"), []byte("{}"), "normal", done)
	}
	for range 5 {
		if status := <-dropped; status != Dropped {
			t.Fatalf("a dropped delivery's status: %d", status)
		}
	}
	deliverer.mu.Lock()
	queued := deliverer.users["spammer"]
	deliverer.mu.Unlock()
	if queued != maxPushQueuedPerUser {
		t.Fatalf("queued deliveries for one user: %d", queued)
	}
	for i := range maxConcurrentPushPOST {
		deliverer.Deliver(testTarget(t, "user"+strconv.Itoa(i), slow.URL+"/slow"), []byte("{}"), "normal", func(int) {})
	}
	deadline := time.Now().Add(time.Second)
	for stalled.Load() < maxPushPerHost && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := stalled.Load(); got != maxPushPerHost {
		t.Fatalf("concurrent deliveries to one host: %d", got)
	}
	// Another push host has its own lane.
	deliverer.Deliver(testTarget(t, "victim", fast.URL+"/fast"), []byte("{}"), "normal", func(int) {})
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("a stalled push host blocked delivery to another host")
	}
}

func TestRefusesNonPublicRanges(t *testing.T) {
	for host, want := range map[string]bool{
		"93.184.215.14":     true,
		"2606:4700::1111":   true,
		"127.0.0.1":         false,
		"10.1.2.3":          false,
		"169.254.169.254":   false,
		"100.64.0.1":        false,
		"100.100.100.200":   false,
		"198.18.0.1":        false,
		"192.0.0.1":         false,
		"240.0.0.1":         false,
		"::ffff:100.64.0.1": false,
		"64:ff9b::a00:1":    false,
		"2002:a00:1::1":     false,
		"fd00::1":           false,
		"192.0.2.1":         false,
		"198.51.100.1":      false,
		"203.0.113.1":       false,
		"::a00:1":           false,
		"100::1":            false,
		"2001:db8::1":       false,
		"fec0::1":           false,
		"3fff::1":           false,
		"::1":               false,
	} {
		if got := PublicAddress(host); got != want {
			t.Errorf("PublicAddress(%s) = %v, want %v", host, got, want)
		}
	}
}
