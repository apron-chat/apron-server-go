package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/coder/websocket"
)

// A browser that opens the server's address goes where Browser says; a
// WebSocket still opens there, and without Browser, or where it says
// nothing, a browser is refused as before.
func TestBrowser(t *testing.T) {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(t *testing.T, method, url string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	mux := http.NewServeMux()
	mux.Handle("/ws", wired(&backend{}, server.Config{CheckOrigin: server.AnyOrigin, Browser: server.BrowserLink(apron.LinkPage)}))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	address := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		resp := get(t, method, ts.URL+"/ws")
		if want := "https://link.apron.chat/#server=" + address; resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
			t.Errorf("%s: %d to %q, want 302 to %q", method, resp.StatusCode, resp.Header.Get("Location"), want)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", method, got)
		}
	}
	if resp := get(t, http.MethodPost, ts.URL+"/ws"); resp.StatusCode == http.StatusFound {
		t.Errorf("POST was redirected")
	}
	ws, _, err := websocket.Dial(wait(t), address, nil)
	if err != nil {
		t.Fatalf("a WebSocket did not open beside Browser: %v", err)
	}
	ws.CloseNow()

	for name, config := range map[string]server.Config{
		"without Browser":      {CheckOrigin: server.AnyOrigin},
		"Browser says nothing": {CheckOrigin: server.AnyOrigin, Browser: func(*http.Request) string { return "" }},
	} {
		ts := httptest.NewServer(wired(&backend{}, config))
		if resp := get(t, http.MethodGet, ts.URL); resp.StatusCode != http.StatusUpgradeRequired {
			t.Errorf("%s: %d, want 426", name, resp.StatusCode)
		}
		ts.Close()
	}
}

// BrowserLink names the address the request came to, wss over TLS.
func TestBrowserLink(t *testing.T) {
	link := server.BrowserLink(apron.LinkPage)
	r := httptest.NewRequest(http.MethodGet, "http://chat.example/ws", nil)
	if got, want := link(r), "https://link.apron.chat/#server=ws://chat.example/ws"; got != want {
		t.Errorf("BrowserLink = %q, want %q", got, want)
	}
	r = httptest.NewRequest(http.MethodGet, "https://chat.example:8443/", nil)
	if got, want := link(r), "https://link.apron.chat/#server=wss://chat.example:8443/"; got != want {
		t.Errorf("BrowserLink over TLS = %q, want %q", got, want)
	}
}
