/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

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

// readActivity returns the lastActiveTimestamp the proxy reports at url.
func readActivity(t *testing.T, url string) time.Time {
	t.Helper()
	resp, err := http.Get(url)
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

func TestActivityEndpointReportsTheStartTimeBeforeAnySession(t *testing.T) {
	ts, _, clock := startProxy(t, "127.0.0.1:1", "")
	start := clock.now()
	clock.advance(time.Hour)

	if got := readActivity(t, ts.URL+activityPath); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp = %v, want the start time %v", got, start)
	}
}

// The operator prefixes the workspace's application base path to the idle probe
// path, so the probe arrives under a prefix the sidecar does not know.
func TestActivityEndpointAnswersUnderAnyBasePath(t *testing.T) {
	ts, _, clock := startProxy(t, "127.0.0.1:1", "")
	start := clock.now()
	clock.advance(time.Hour)

	if got := readActivity(t, ts.URL+"/workspaces/team-a/ws1"+activityPath); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp under the base path = %v, want the start time %v", got, start)
	}
}

func TestActivityEndpointFollowsTheSession(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	ts, _, clock := startProxy(t, tcpAddr, "")

	ws := dialWebSocket(t, ts, "/", nil)
	echoFrame(t, ws)

	open := clock.advance(time.Minute)
	if got := readActivity(t, ts.URL+activityPath); !got.Equal(open) {
		t.Errorf("lastActiveTimestamp with a session open = %v, want now %v", got, open)
	}
	closed := clock.advance(time.Minute)
	if got := readActivity(t, ts.URL+activityPath); !got.Equal(closed) {
		t.Errorf("lastActiveTimestamp = %v, want it to follow the clock to %v while the session is open", got, closed)
	}

	_ = ws.Close()
	waitFor(t, func() bool { return activeConnections(t, ts.URL) == 0 })
	clock.advance(time.Hour)
	if got := readActivity(t, ts.URL+activityPath); !got.Equal(closed) {
		t.Errorf("lastActiveTimestamp after the close = %v, want the close time %v", got, closed)
	}
}

func TestActivityIgnoresASessionWhoseTargetDialFails(t *testing.T) {
	ts, _, clock := startProxy(t, "127.0.0.1:1", "")
	start := clock.now()
	clock.advance(time.Minute)

	ws := dialWebSocket(t, ts, "/", nil)
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("precondition: the proxy must close a connection whose target dial failed")
	}
	waitFor(t, func() bool { return activeConnections(t, ts.URL) == 0 })

	if got := readActivity(t, ts.URL+activityPath); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp = %v, want the start %v: a tunnel that never opened is not activity",
			got, start)
	}
}

func TestActivityIgnoresARequestThatFailsTheUpgrade(t *testing.T) {
	ts, _, clock := startProxy(t, "127.0.0.1:1", "")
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

	if got := readActivity(t, ts.URL+activityPath); !got.Equal(start) {
		t.Errorf("lastActiveTimestamp = %v, want the start %v: a request that never became a session is not activity",
			got, start)
	}
}
