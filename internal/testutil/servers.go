/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

// Package testutil starts the real proxy and SSH server in process for tests that
// drive a session through both. Each helper binds the listener its server serves on,
// so the port is never free for another process between being chosen and being
// served on.
package testutil

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"go.uber.org/zap"

	"github.com/jupyter-infra/workspace-websocket-proxy/internal/proxy"
	"github.com/jupyter-infra/workspace-websocket-proxy/internal/sshserver"
)

func logger() logr.Logger {
	zapLog, _ := zap.NewDevelopment()
	return zapr.NewLogger(zapLog)
}

// loopbackListener binds a free loopback port.
func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on loopback: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// StartSSHServer runs the real remote access server on loopback and returns its
// address. The host key lives in a temporary directory.
func StartSSHServer(t *testing.T) string {
	t.Helper()
	listener := loopbackListener(t)
	config := &sshserver.Config{
		ListenAddr:  listener.Addr().String(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_key"),
		MaxSessions: 5,
	}
	server, err := sshserver.New(config, logger())
	if err != nil {
		t.Fatalf("failed to create SSH server: %v", err)
	}
	go func() { _ = server.Serve(listener) }()
	// A bounded drain: a session a failing test leaves open would otherwise hold
	// the cleanup until the go test timeout.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
	awaitGreeting(t, config.ListenAddr)
	return config.ListenAddr
}

// awaitGreeting reads the SSH server's version line, which it writes only once
// Serve has accepted. gliderlabs registers the listener inside Serve, and a Shutdown
// that runs first either returns without closing the listener or blocks on it
// forever.
func awaitGreeting(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("failed to dial the SSH server: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		t.Fatalf("no greeting from the SSH server: %v", err)
	}
}

// StartProxy runs the real sidecar on loopback in front of target and returns its
// address. The target is expected to greet with an SSH banner.
func StartProxy(t *testing.T, target string) string {
	t.Helper()
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatalf("invalid target %q: %v", target, err)
	}
	targetPort, err := net.LookupPort("tcp", portStr)
	if err != nil {
		t.Fatalf("invalid target port %q: %v", portStr, err)
	}
	listener := loopbackListener(t)
	config := &proxy.Config{
		ListenAddr:               listener.Addr().String(),
		TargetHost:               host,
		TargetPort:               targetPort,
		MaxSessionDuration:       time.Minute,
		PingInterval:             time.Second,
		PingTimeout:              2 * time.Second,
		MaxConnections:           5,
		ReadLimit:                65536,
		TargetHealthBannerPrefix: "SSH-2.0-",
		TargetHealthInterval:     100 * time.Millisecond,
	}
	server := proxy.NewServer(config, logger())
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	return config.ListenAddr
}
