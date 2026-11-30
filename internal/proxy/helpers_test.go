/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

// The workspace the token check is configured for in tests.
const (
	forwardedHost = "hub.example.test"
	forwardedURI  = "/workspaces/team-a/ws1/ssh-ws"
)

func testLogger() logr.Logger {
	zapLog, _ := zap.NewDevelopment()
	return zapr.NewLogger(zapLog)
}

func testConfig() *Config {
	return &Config{
		ListenAddr:           ":0",
		TargetHost:           "127.0.0.1",
		TargetPort:           0,
		MaxSessionDuration:   5 * time.Second,
		PingInterval:         1 * time.Second,
		PingTimeout:          2 * time.Second,
		MaxConnections:       2,
		ReadLimit:            65536,
		TargetHealthInterval: 50 * time.Millisecond,
	}
}

var (
	connectionCountsMu sync.Mutex
	connectionCounts   = map[string]int{}
)

// startCountingTCPServer starts a TCP server that counts accepted connections.
func startCountingTCPServer(t *testing.T) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			connectionCountsMu.Lock()
			connectionCounts[addr]++
			connectionCountsMu.Unlock()

			_ = conn.Close()
		}
	}()

	return addr, func() { _ = listener.Close() }
}

func connectionCount(addr string) int {
	connectionCountsMu.Lock()
	defer connectionCountsMu.Unlock()
	return connectionCounts[addr]
}

// startBannerTCPServer starts a TCP server that writes banner on connect and
// then echoes, standing in for the remote access server's SSH greeting.
func startBannerTCPServer(t *testing.T, banner string) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if _, err := c.Write([]byte(banner)); err != nil {
					return
				}
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					if _, err := c.Write(buf[:n]); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	return listener.Addr().String(), func() { _ = listener.Close() }
}

// startWedgedTCPServer starts a listener that never calls Accept, reproducing a
// target process that is deadlocked. The kernel still completes the TCP
// handshake from the listen backlog, so a dial succeeds and only a read
// detects it.
func startWedgedTCPServer(t *testing.T) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return listener.Addr().String(), func() { _ = listener.Close() }
}

// startEchoTCPServer starts a TCP server that echoes received data back.
func startEchoTCPServer(t *testing.T) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if err != nil {
						return
					}
					if _, err := c.Write(buf[:n]); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	return listener.Addr().String(), func() { _ = listener.Close() }
}

// waitFor polls cond until it holds or the test fails after a few seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

// fakeClock is advanced by hand. It holds whole seconds, so a timestamp survives
// the RFC 3339 round trip through /activity unchanged.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t
}

// targetConfig is testConfig pointed at the TCP server on addr.
func targetConfig(t *testing.T, addr string) *Config {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	config := testConfig()
	config.TargetHost = "127.0.0.1"
	config.TargetPort = port
	return config
}

// newProxy builds the proxy in front of targetAddr on a hand-advanced clock, with
// the token check pointed at authURL when it is not empty. Options edit the
// configuration before the server is built.
func newProxy(t *testing.T, targetAddr, authURL string, options ...func(*Config)) (*Server, *fakeClock) {
	t.Helper()
	config := targetConfig(t, targetAddr)
	if authURL != "" {
		config.AuthURL = authURL
		config.AuthForwardedHost = forwardedHost
		config.AuthForwardedURI = forwardedURI
		config.AuthTimeout = time.Second
	}
	for _, option := range options {
		option(config)
	}
	server := NewServer(config, testLogger())
	clock := newFakeClock()
	server.activity = newActivityTracker(clock.now)
	return server, clock
}

// startProxy is newProxy served over HTTP.
func startProxy(t *testing.T, targetAddr, authURL string, options ...func(*Config)) (*httptest.Server, *Server, *fakeClock) {
	t.Helper()
	server, clock := newProxy(t, targetAddr, authURL, options...)
	ts := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(ts.Close)
	return ts, server, clock
}

func wsURL(ts *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + path
}

// dialWebSocket opens a WebSocket to path on ts and fails the test when the
// upgrade is refused.
func dialWebSocket(t *testing.T, ts *httptest.Server, path string, header http.Header) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(wsURL(ts, path), header)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

// echoFrame sends one frame and reads it back, which proves the tunnel to the echo
// target is open.
func echoFrame(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, got, err := ws.ReadMessage(); err != nil || string(got) != "ping" {
		t.Fatalf("echo = %q, %v", got, err)
	}
}
