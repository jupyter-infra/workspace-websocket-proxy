/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"encoding/json"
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

func TestActivityTrackerReportsNowWhileOpenAndTheCloseTimeAfter(t *testing.T) {
	clock := newFakeClock()
	start := clock.now()
	tracker := newActivityTracker(clock.now)

	if got := tracker.lastActive(); !got.Equal(start) {
		t.Errorf("lastActive before any session = %v, want the start %v", got, start)
	}

	tracker.begin()
	open := clock.advance(time.Minute)
	if got := tracker.lastActive(); !got.Equal(open) {
		t.Errorf("lastActive with a session open = %v, want now %v", got, open)
	}

	tracker.begin()
	tracker.end()
	oneLeft := clock.advance(time.Minute)
	if got := tracker.lastActive(); !got.Equal(oneLeft) {
		t.Errorf("lastActive with one of two sessions closed = %v, want now %v", got, oneLeft)
	}

	tracker.end()
	clock.advance(time.Minute)
	if got := tracker.lastActive(); !got.Equal(oneLeft) {
		t.Errorf("lastActive after the last close = %v, want the close time %v", got, oneLeft)
	}
}

// activityServer starts the proxy in front of targetAddr with a hand-advanced clock.
func activityServer(t *testing.T, targetAddr string) (*httptest.Server, *fakeClock) {
	t.Helper()
	_, portStr, _ := net.SplitHostPort(targetAddr)
	port, _ := strconv.Atoi(portStr)
	config := testConfig()
	config.TargetPort = port

	server := NewServer(config, testLogger())
	clock := newFakeClock()
	server.activity = newActivityTracker(clock.now)
	ts := httptest.NewServer(server.httpServer.Handler)
	t.Cleanup(ts.Close)
	return ts, clock
}

// readActivity returns the lastActiveTimestamp the proxy reports.
func readActivity(t *testing.T, baseURL string) time.Time {
	t.Helper()
	resp, err := http.Get(baseURL + activityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}
	var body struct {
		LastActiveTimestamp string `json:"lastActiveTimestamp"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("invalid activity JSON: %v", err)
	}
	ts, err := time.Parse(time.RFC3339, body.LastActiveTimestamp)
	if err != nil {
		t.Fatalf("lastActiveTimestamp %q is not RFC3339: %v", body.LastActiveTimestamp, err)
	}
	return ts
}

// activeConnections returns the open-session count /health reports.
func activeConnections(t *testing.T, baseURL string) int {
	t.Helper()
	resp, err := http.Get(baseURL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		ActiveConnections int `json:"activeConnections"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("invalid health JSON: %v", err)
	}
	return body.ActiveConnections
}

func dialWebSocket(t *testing.T, ts *httptest.Server) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

func TestActivityEndpointReportsTheStartTimeBeforeAnySession(t *testing.T) {
	ts, clock := activityServer(t, "127.0.0.1:1")
	start := clock.now()
	clock.advance(time.Hour)

	if got := readActivity(t, ts.URL); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp = %v, want the start time %v", got, start)
	}
}

func TestActivityEndpointFollowsTheSession(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	ts, clock := activityServer(t, tcpAddr)

	ws := dialWebSocket(t, ts)
	// An echoed frame proves the tunnel to the target is open.
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.ReadMessage(); err != nil {
		t.Fatal(err)
	}

	open := clock.advance(time.Minute)
	if got := readActivity(t, ts.URL); !got.Equal(open) {
		t.Errorf("lastActiveTimestamp with a session open = %v, want now %v", got, open)
	}
	closed := clock.advance(time.Minute)
	if got := readActivity(t, ts.URL); !got.Equal(closed) {
		t.Errorf("lastActiveTimestamp = %v, want it to follow the clock to %v while the session is open", got, closed)
	}

	_ = ws.Close()
	waitFor(t, func() bool { return activeConnections(t, ts.URL) == 0 })
	clock.advance(time.Hour)
	if got := readActivity(t, ts.URL); !got.Equal(closed) {
		t.Errorf("lastActiveTimestamp after the close = %v, want the close time %v", got, closed)
	}
}

func TestActivityIgnoresASessionWhoseTargetDialFails(t *testing.T) {
	ts, clock := activityServer(t, "127.0.0.1:1")
	start := clock.now()
	clock.advance(time.Minute)

	ws := dialWebSocket(t, ts)
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("precondition: the proxy must close a connection whose target dial failed")
	}
	waitFor(t, func() bool { return activeConnections(t, ts.URL) == 0 })

	if got := readActivity(t, ts.URL); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp = %v, want the start %v: a tunnel that never opened is not activity",
			got, start)
	}
}

func TestActivityIgnoresARequestThatFailsTheUpgrade(t *testing.T) {
	ts, clock := activityServer(t, "127.0.0.1:1")
	start := clock.now()
	clock.advance(time.Minute)

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("precondition: a plain GET must fail the upgrade, got %d", resp.StatusCode)
	}

	if got := readActivity(t, ts.URL); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp = %v, want the start %v: a request that never became a session is not activity",
			got, start)
	}
}
