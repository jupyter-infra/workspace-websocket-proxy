/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	forwardedHost = "hub.example.test"
	forwardedURI  = "/workspaces/team-a/ws1/ssh-ws"
)

// fakeMiddleware answers like the auth middleware's /bearer-auth: by token,
// recording the headers of the last request.
type fakeMiddleware struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  int
	last   http.Header
}

func newFakeMiddleware(t *testing.T) *fakeMiddleware {
	t.Helper()
	f := &fakeMiddleware{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls++
		f.last = r.Header.Clone()
		f.mu.Unlock()
		switch strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
		case "good":
			w.WriteHeader(http.StatusOK)
		case "other-workspace":
			http.Error(w, "Token path mismatch", http.StatusForbidden)
		case "review-down":
			http.Error(w, "Token verification failed", http.StatusInternalServerError)
		default:
			http.Error(w, "Invalid token", http.StatusUnauthorized)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeMiddleware) lastHeaders() (int, http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.last
}

// checkedServer starts the proxy in front of targetAddr with the token check
// pointed at authURL and a hand-advanced clock.
func checkedServer(t *testing.T, targetAddr, authURL string) (*httptest.Server, *Server, *fakeClock) {
	t.Helper()
	_, portStr, _ := net.SplitHostPort(targetAddr)
	port, _ := strconv.Atoi(portStr)
	config := testConfig()
	config.TargetPort = port
	config.AuthURL = authURL
	config.AuthForwardedHost = forwardedHost
	config.AuthForwardedURI = forwardedURI
	config.AuthTimeout = time.Second

	server := NewServer(config, testLogger())
	clock := newFakeClock()
	server.activity = newActivityTracker(clock.now)
	ts := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(ts.Close)
	return ts, server, clock
}

func wsURL(ts *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + path
}

func TestTokenCheckIsOffWithoutAMiddlewareAddress(t *testing.T) {
	if newAuthCheck(testConfig()) != nil {
		t.Error("a config without AUTH_URL must not check tokens")
	}
}

func TestTokenCheckAsksTheMiddlewareForThisWorkspace(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeMiddleware(t)
	ts, _, _ := checkedServer(t, tcpAddr, middleware.server.URL)

	// The client names another workspace's path; the check must not repeat it.
	header := http.Header{"Authorization": {"Bearer good"}}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL(ts, "/workspaces/team-b/ws9/ssh-ws"), header)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, got, err := ws.ReadMessage(); err != nil || string(got) != "ping" {
		t.Fatalf("echo = %q, %v", got, err)
	}

	calls, seen := middleware.lastHeaders()
	if calls != 1 {
		t.Errorf("middleware called %d times, want once per connection", calls)
	}
	if seen.Get("Authorization") != "Bearer good" {
		t.Errorf("Authorization = %q", seen.Get("Authorization"))
	}
	if seen.Get("X-Forwarded-Uri") != forwardedURI || seen.Get("X-Forwarded-Host") != forwardedHost {
		t.Errorf("forwarded URI/host = %q/%q, want the configured %q/%q",
			seen.Get("X-Forwarded-Uri"), seen.Get("X-Forwarded-Host"), forwardedURI, forwardedHost)
	}
}

func TestTokenCheckReadsTheTokenFromTheQuery(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeMiddleware(t)
	ts, _, _ := checkedServer(t, tcpAddr, middleware.server.URL)

	ws, _, err := websocket.DefaultDialer.Dial(wsURL(ts, "/?token=good"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	if _, seen := middleware.lastHeaders(); seen.Get("Authorization") != "Bearer good" {
		t.Errorf("the middleware saw Authorization %q, want the query token as a bearer header",
			seen.Get("Authorization"))
	}
}

func TestTokenCheckRefusesBeforeTheUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		header     http.Header
		path       string
		wantStatus int
		wantBody   string
		wantCalls  int
		wantReason string
	}{
		{
			name: "invalid token", header: http.Header{"Authorization": {"Bearer bad"}}, path: "/",
			wantStatus: http.StatusUnauthorized, wantBody: "Invalid token", wantCalls: 1, wantReason: "unauthorized",
		},
		{
			name: "another workspace's token", header: http.Header{"Authorization": {"Bearer other-workspace"}}, path: "/",
			wantStatus: http.StatusForbidden, wantBody: "Token path mismatch", wantCalls: 1, wantReason: "unauthorized",
		},
		{
			name: "no token", path: "/",
			wantStatus: http.StatusUnauthorized, wantBody: messageMissingToken, wantCalls: 0, wantReason: "unauthorized",
		},
		{
			name: "basic auth is not a token", header: http.Header{"Authorization": {"Basic Zm9v"}}, path: "/",
			wantStatus: http.StatusUnauthorized, wantBody: messageMissingToken, wantCalls: 0, wantReason: "unauthorized",
		},
		{
			name: "middleware cannot verify", header: http.Header{"Authorization": {"Bearer review-down"}}, path: "/",
			wantStatus: http.StatusServiceUnavailable, wantBody: "Token check failed (HTTP 500)", wantCalls: 1,
			wantReason: "auth_unavailable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tcpAddr, cleanupTCP := startEchoTCPServer(t)
			defer cleanupTCP()
			middleware := newFakeMiddleware(t)
			ts, server, clock := checkedServer(t, tcpAddr, middleware.server.URL)
			start := clock.now()
			clock.advance(time.Minute)

			ws, resp, err := websocket.DefaultDialer.Dial(wsURL(ts, tt.path), tt.header)
			if err == nil {
				_ = ws.Close()
				t.Fatal("the connection was upgraded")
			}
			if resp == nil || resp.StatusCode != tt.wantStatus {
				t.Fatalf("response = %v, want status %d", resp, tt.wantStatus)
			}
			body, _ := io.ReadAll(resp.Body)
			if !strings.Contains(string(body), tt.wantBody) {
				t.Errorf("body = %q, want %q", body, tt.wantBody)
			}
			if calls, _ := middleware.lastHeaders(); calls != tt.wantCalls {
				t.Errorf("middleware called %d times, want %d", calls, tt.wantCalls)
			}
			if got := readActivity(t, ts.URL); !got.Equal(start) {
				t.Errorf("lastActiveTimestamp = %v, want the start %v: a refused connection is not activity", got, start)
			}
			assertMetricPresent(t, server, `ws_proxy_connection_errors_total{reason="`+tt.wantReason+`"} 1`)
		})
	}
}

func TestTokenCheckDoesNotFollowARedirect(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeMiddleware(t)
	redirecting := httptest.NewServer(http.RedirectHandler(middleware.server.URL, http.StatusFound))
	defer redirecting.Close()
	ts, server, _ := checkedServer(t, tcpAddr, redirecting.URL)

	header := http.Header{"Authorization": {"Bearer good"}}
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL(ts, "/"), header)
	if err == nil {
		_ = ws.Close()
		t.Fatal("a redirect to an accepting page let the connection through")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("response = %v, want 503 for a redirecting middleware address", resp)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Token check failed (HTTP 302)") {
		t.Errorf("body = %q", body)
	}
	if calls, _ := middleware.lastHeaders(); calls != 0 {
		t.Errorf("the redirect target was called %d times, want never", calls)
	}
	assertMetricPresent(t, server, `ws_proxy_connection_errors_total{reason="auth_unavailable"} 1`)
}

func TestTokenCheckIgnoresAClientThatLeftDuringTheCheck(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	started := make(chan struct{}, 1)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	ts, server, _ := checkedServer(t, tcpAddr, slow.URL)

	// A raw client sends the upgrade request and hangs up while the check is in flight.
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: sidecar\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer good\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the token check never reached the middleware")
	}
	_ = conn.Close()

	waitFor(t, func() bool { return activeConnections(t, ts.URL) == 0 })
	time.Sleep(100 * time.Millisecond)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), `ws_proxy_connection_errors_total{reason="auth_unavailable"}`) {
		t.Error("a client that hung up during the check was counted as a middleware outage")
	}
}

func TestTokenCheckRefusesWhenTheMiddlewareIsUnreachable(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	ts, _, _ := checkedServer(t, tcpAddr, "http://127.0.0.1:1/bearer-auth")

	header := http.Header{"Authorization": {"Bearer good"}}
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL(ts, "/"), header)
	if err == nil {
		_ = ws.Close()
		t.Fatal("the connection was upgraded without a token check")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("response = %v, want 503 when the middleware cannot be reached", resp)
	}
}
