/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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
	f.server = httptest.NewServer(f.handler())
	t.Cleanup(f.server.Close)
	return f
}

// newFakeTLSMiddleware serves the fake over TLS from httptest's own certificate.
func newFakeTLSMiddleware(t *testing.T) *fakeMiddleware {
	t.Helper()
	f := &fakeMiddleware{}
	f.server = httptest.NewTLSServer(f.handler())
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeMiddleware) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls++
		f.last = r.Header.Clone()
		f.mu.Unlock()
		switch strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
		case "good":
			w.WriteHeader(http.StatusOK)
		case "other-workspace":
			http.Error(w, "Token path mismatch", http.StatusForbidden)
		case "no-content":
			w.WriteHeader(http.StatusNoContent)
		case "silent-refusal":
			w.WriteHeader(http.StatusUnauthorized)
		case "review-down":
			http.Error(w, "Token verification failed", http.StatusInternalServerError)
		default:
			http.Error(w, "Invalid token", http.StatusUnauthorized)
		}
	})
}

func (f *fakeMiddleware) lastHeaders() (int, http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.last
}

func TestTokenCheckIsOffWithoutAMiddlewareAddress(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	ts, _, _ := startProxy(t, tcpAddr, "")

	echoFrame(t, dialWebSocket(t, ts, "/", nil))
}

// The operator's idle probe carries no token, so the activity endpoint answers
// without one even with the check on.
func TestActivityEndpointNeedsNoTokenWithTheCheckOn(t *testing.T) {
	middleware := newFakeMiddleware(t)
	ts, _, clock := startProxy(t, "127.0.0.1:1", middleware.server.URL)
	start := clock.now()

	for _, path := range []string{activityPath, "/workspaces/team-a/ws1" + activityPath} {
		if got := readActivity(t, ts.URL+path); !got.Equal(start) {
			t.Errorf("lastActiveTimestamp at %s = %v, want the start time %v", path, got, start)
		}
	}
	if calls, _ := middleware.lastHeaders(); calls != 0 {
		t.Errorf("the middleware was asked %d times for an idle probe", calls)
	}
}

func TestTokenCheckAsksTheMiddlewareForThisWorkspace(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeMiddleware(t)
	ts, _, _ := startProxy(t, tcpAddr, middleware.server.URL)

	// The client names another workspace's path.
	header := http.Header{"Authorization": {"Bearer good"}}
	ws := dialWebSocket(t, ts, "/workspaces/team-b/ws9/ssh-ws", header)
	echoFrame(t, ws)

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
	ts, _, _ := startProxy(t, tcpAddr, middleware.server.URL)

	dialWebSocket(t, ts, "/?token=good", nil)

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
			name: "refusal without a body", header: http.Header{"Authorization": {"Bearer silent-refusal"}}, path: "/",
			wantStatus: http.StatusUnauthorized, wantBody: http.StatusText(http.StatusUnauthorized), wantCalls: 1,
			wantReason: "unauthorized",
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
		{
			name: "middleware answers 204", header: http.Header{"Authorization": {"Bearer no-content"}}, path: "/",
			wantStatus: http.StatusServiceUnavailable, wantBody: "Token check failed (HTTP 204)", wantCalls: 1,
			wantReason: "auth_unavailable",
		},
		{
			name: "a non-bearer header wins over the query", header: http.Header{"Authorization": {"Basic Zm9v"}},
			path: "/?token=good", wantStatus: http.StatusUnauthorized, wantBody: messageMissingToken, wantCalls: 0,
			wantReason: "unauthorized",
		},
		{
			name: "control byte in the query token", path: "/?token=%0Agood",
			wantStatus: http.StatusUnauthorized, wantBody: messageMalformedToken, wantCalls: 0, wantReason: "unauthorized",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tcpAddr, cleanupTCP := startEchoTCPServer(t)
			defer cleanupTCP()
			middleware := newFakeMiddleware(t)
			ts, server, clock := startProxy(t, tcpAddr, middleware.server.URL)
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
			if got := readActivity(t, ts.URL+activityPath); !got.Equal(start) {
				t.Errorf("lastActiveTimestamp = %v, want the start %v: a refused connection is not activity", got, start)
			}
			assertMetricPresent(t, server, `ws_proxy_connection_errors_total{reason="`+tt.wantReason+`"} 1`)
		})
	}
}

// The client's message stays generic; the cause the log carries is what tells a
// middleware outage, a wrong address and a rejected token apart.
func TestTokenCheckNamesTheCauseOfARefusal(t *testing.T) {
	middleware := newFakeMiddleware(t)
	tests := []struct {
		name      string
		authURL   string
		token     string
		wantCause string
	}{
		{name: "middleware unreachable", authURL: "http://127.0.0.1:1/bearer-auth", token: "good", wantCause: "connection refused"},
		{name: "middleware cannot verify", authURL: middleware.server.URL, token: "review-down", wantCause: "HTTP 500: Token verification failed"},
		{name: "invalid token", authURL: middleware.server.URL, token: "bad", wantCause: "Invalid token"},
		{name: "missing token", authURL: middleware.server.URL, wantCause: causeMissingToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := testConfig()
			config.AuthURL, config.AuthForwardedHost, config.AuthForwardedURI = tt.authURL, forwardedHost, forwardedURI
			config.AuthTimeout = time.Second
			check := newAuthCheck(config)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}

			failure := check.check(context.Background(), req)
			if failure == nil {
				t.Fatal("expected a refusal")
			}
			if !strings.Contains(failure.cause, tt.wantCause) {
				t.Errorf("cause = %q, want it to name %q", failure.cause, tt.wantCause)
			}
		})
	}
}

func TestTokenCheckDoesNotFollowARedirect(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeMiddleware(t)
	redirecting := httptest.NewServer(http.RedirectHandler(middleware.server.URL, http.StatusFound))
	defer redirecting.Close()
	ts, server, _ := startProxy(t, tcpAddr, redirecting.URL)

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
	server, _ := newProxy(t, tcpAddr, slow.URL)
	returned := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.httpServer.Handler.ServeHTTP(w, r)
		close(returned)
	}))
	defer ts.Close()

	// The WebSocket dialer waits for the handshake answer, so only a raw client can
	// hang up while the check is in flight.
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

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not return after the client left")
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)
	if strings.Contains(w.Body.String(), `ws_proxy_connection_errors_total{reason="auth_unavailable"}`) {
		t.Error("a client that hung up during the check was counted as a middleware outage")
	}
}

// The aws-oidc chart serves the middleware over TLS from a CA of its own.
func TestTokenCheckTrustsTheConfiguredCA(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeTLSMiddleware(t)
	pool := x509.NewCertPool()
	pool.AddCert(middleware.server.Certificate())
	ts, _, _ := startProxy(t, tcpAddr, middleware.server.URL, func(c *Config) { c.AuthRootCAs = pool })

	echoFrame(t, dialWebSocket(t, ts, "/", http.Header{"Authorization": {"Bearer good"}}))
}

func TestTokenCheckRefusesAMiddlewareCertificateItCannotVerify(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	middleware := newFakeTLSMiddleware(t)
	ts, _, _ := startProxy(t, tcpAddr, middleware.server.URL)

	header := http.Header{"Authorization": {"Bearer good"}}
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL(ts, "/"), header)
	if err == nil {
		_ = ws.Close()
		t.Fatal("the connection was relayed on a certificate the sidecar cannot verify")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("response = %v, want 503 for an unverifiable middleware certificate", resp)
	}
	if calls, _ := middleware.lastHeaders(); calls != 0 {
		t.Errorf("the middleware answered %d calls over a connection the sidecar should not have completed", calls)
	}
}

// Checks in flight are capped at the connection cap, so a flood of attempts on the
// sidecar's port cannot fan out to the middleware without bound.
func TestTokenCheckCapsTheChecksInFlight(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	ts, server, _ := startProxy(t, tcpAddr, slow.URL, func(c *Config) { c.MaxConnections = 2 })
	header := http.Header{"Authorization": {"Bearer good"}}

	dialed := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			ws, _, err := websocket.DefaultDialer.Dial(wsURL(ts, "/"), header)
			if err == nil {
				_ = ws.Close()
			}
			dialed <- err
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the checks never reached the middleware")
		}
	}

	ws, resp, err := websocket.DefaultDialer.Dial(wsURL(ts, "/"), header)
	if err == nil {
		_ = ws.Close()
		t.Fatal("a third attempt was checked beyond the cap")
	}
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("response = %v, want 429 while two checks are in flight", resp)
	}
	if got := resp.Header.Get("Retry-After"); got != capacityRetryAfterSeconds {
		t.Errorf("Retry-After = %q, want %q", got, capacityRetryAfterSeconds)
	}
	assertMetricPresent(t, server, `ws_proxy_connection_errors_total{reason="auth_checks_at_cap"} 1`)

	close(release)
	for i := 0; i < 2; i++ {
		if err := <-dialed; err != nil {
			t.Errorf("an attempt within the cap was refused: %v", err)
		}
	}
	waitFor(t, func() bool { return activeConnections(t, ts.URL) == 0 })
	echoFrame(t, dialWebSocket(t, ts, "/", header))
}

// A middleware that accepts the request and never answers is refused at
// AUTH_TIMEOUT, and the slot its check held is released.
func TestTokenCheckTimesOutASilentMiddleware(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	var answers atomic.Bool
	middleware := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answers.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		<-r.Context().Done()
	}))
	defer middleware.Close()
	ts, server, _ := startProxy(t, tcpAddr, middleware.URL, func(c *Config) {
		c.AuthTimeout = 100 * time.Millisecond
		c.MaxConnections = 1
	})
	header := http.Header{"Authorization": {"Bearer good"}}

	ws, resp, err := websocket.DefaultDialer.Dial(wsURL(ts, "/"), header)
	if err == nil {
		_ = ws.Close()
		t.Fatal("the connection was relayed without an answer from the middleware")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("response = %v, want 503 after the check timed out", resp)
	}
	assertMetricPresent(t, server, `ws_proxy_connection_errors_total{reason="auth_unavailable"} 1`)

	answers.Store(true)
	echoFrame(t, dialWebSocket(t, ts, "/", header))
}

func TestTokenCheckRefusesWhenTheMiddlewareIsUnreachable(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	ts, _, _ := startProxy(t, tcpAddr, "http://127.0.0.1:1/bearer-auth")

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
