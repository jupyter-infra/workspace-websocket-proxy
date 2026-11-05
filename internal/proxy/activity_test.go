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
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// readActivity calls /activity and parses the timestamp the operator's probe reads.
func readActivity(t *testing.T, handler http.Handler) time.Time {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/activity", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d (%s)", w.Code, w.Body.String())
	}
	var body struct {
		LastActiveTimestamp string `json:"lastActiveTimestamp"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid JSON %q: %v", w.Body.String(), err)
	}
	ts, err := time.Parse(time.RFC3339, body.LastActiveTimestamp)
	if err != nil {
		t.Fatalf("lastActiveTimestamp %q is not RFC3339: %v", body.LastActiveTimestamp, err)
	}
	return ts
}

func TestActivityEndpointReportsTheStartTimeBeforeAnySession(t *testing.T) {
	before := time.Now().Truncate(time.Second)
	server := NewServer(testConfig(), testLogger())

	got := readActivity(t, server.httpServer.Handler)

	if got.Before(before) || got.After(time.Now()) {
		t.Errorf("lastActiveTimestamp = %v, want the start time between %v and now", got, before)
	}
	if !server.activity.lastActive().Equal(server.activity.lastActive()) {
		t.Error("lastActive changed between two reads with no session")
	}
}

func TestActivityIsNowWhileASessionIsOpenAndFreezesWhenItCloses(t *testing.T) {
	tcpAddr, cleanupTCP := startEchoTCPServer(t)
	defer cleanupTCP()
	_, portStr, _ := net.SplitHostPort(tcpAddr)
	port, _ := strconv.Atoi(portStr)

	config := testConfig()
	config.TargetHost = "127.0.0.1"
	config.TargetPort = port
	server := NewServer(config, testLogger())
	ts := httptest.NewServer(server.httpServer.Handler)
	defer ts.Close()
	start := server.activity.lastActive()

	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return server.activity.open.Load() == 1 })

	during := server.activity.lastActive()
	if !during.After(start) {
		t.Errorf("lastActive while a session is open = %v, want later than the start %v", during, start)
	}
	time.Sleep(10 * time.Millisecond)
	if !server.activity.lastActive().After(during) {
		t.Error("lastActive stopped advancing while the session was still open")
	}

	_ = ws.Close()
	waitFor(t, func() bool { return server.activity.open.Load() == 0 })

	closed := server.activity.lastActive()
	if closed.Before(during) {
		t.Errorf("lastActive after the close = %v, want no earlier than %v", closed, during)
	}
	time.Sleep(20 * time.Millisecond)
	if !server.activity.lastActive().Equal(closed) {
		t.Error("lastActive kept advancing after the session closed")
	}
}

func TestActivityIgnoresARequestThatFailsTheUpgrade(t *testing.T) {
	server := NewServer(testConfig(), testLogger())
	start := server.activity.lastActive()
	time.Sleep(10 * time.Millisecond)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("precondition: a plain GET must fail the upgrade, got %d", w.Code)
	}
	if !server.activity.lastActive().Equal(start) {
		t.Error("a request that never became a session counted as activity")
	}
}
