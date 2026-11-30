/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigDefaults(t *testing.T) {
	clearTokenCheckEnv(t)
	config, err := LoadConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if config.ListenAddr != ":8080" {
		t.Errorf("expected :8080, got %s", config.ListenAddr)
	}
	if config.TargetHost != "127.0.0.1" {
		t.Errorf("expected 127.0.0.1, got %s", config.TargetHost)
	}
	if config.TargetPort != 2222 {
		t.Errorf("expected 2222, got %d", config.TargetPort)
	}
	if config.MaxSessionDuration != 12*time.Hour {
		t.Errorf("expected 12h, got %s", config.MaxSessionDuration)
	}
	if config.MaxConnections != 10 {
		t.Errorf("expected 10, got %d", config.MaxConnections)
	}
	if config.ReadLimit != 65536 {
		t.Errorf("expected 65536, got %d", config.ReadLimit)
	}
	if config.TargetHealthBannerPrefix != "SSH-2.0-" {
		t.Errorf("expected SSH-2.0-, got %q", config.TargetHealthBannerPrefix)
	}
	if config.TargetHealthInterval != defaultTargetHealthInterval {
		t.Errorf("expected %s, got %s", defaultTargetHealthInterval, config.TargetHealthInterval)
	}
}

// clearTokenCheckEnv makes a test independent of AUTH_* and WORKSPACE_* variables
// exported in the developer's shell; LoadConfig reads an empty value as unset.
func clearTokenCheckEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"AUTH_URL", "AUTH_FORWARDED_HOST", "AUTH_FORWARDED_URI", "AUTH_TIMEOUT", "AUTH_CA_FILE",
		"WORKSPACE_NAMESPACE", "WORKSPACE_NAME",
	} {
		t.Setenv(key, "")
	}
}

func TestConfigLeavesTheTokenCheckOffByDefault(t *testing.T) {
	clearTokenCheckEnv(t)
	config, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.AuthURL != "" || config.AuthForwardedURI != "" {
		t.Errorf("AuthURL/AuthForwardedURI = %q/%q, want both empty", config.AuthURL, config.AuthForwardedURI)
	}
}

func TestConfigBuildsTheWorkspacePathForTheTokenCheck(t *testing.T) {
	clearTokenCheckEnv(t)
	t.Setenv("AUTH_URL", "http://authmiddleware.jupyter-k8s:8080/bearer-auth")
	t.Setenv("AUTH_FORWARDED_HOST", "hub.example.test")
	t.Setenv("WORKSPACE_NAMESPACE", "team-a")
	t.Setenv("WORKSPACE_NAME", "ws1")

	config, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.AuthForwardedURI != "/workspaces/team-a/ws1/ssh-ws" {
		t.Errorf("AuthForwardedURI = %q", config.AuthForwardedURI)
	}
	if config.AuthTimeout != defaultAuthTimeout {
		t.Errorf("AuthTimeout = %s, want %s", config.AuthTimeout, defaultAuthTimeout)
	}

	t.Setenv("AUTH_FORWARDED_URI", "/remote/team-a/ws1")
	config, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.AuthForwardedURI != "/remote/team-a/ws1" {
		t.Errorf("AuthForwardedURI = %q, want the explicit value to win", config.AuthForwardedURI)
	}
}

func TestConfigLoadsTheTokenCheckCA(t *testing.T) {
	clearTokenCheckEnv(t)
	issuer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(issuer.Close)
	cert := issuer.Certificate()
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AUTH_URL", "https://authmiddleware:8443/bearer-auth")
	t.Setenv("AUTH_FORWARDED_HOST", "hub.example.test")
	t.Setenv("AUTH_FORWARDED_URI", "/workspaces/a/b/ssh-ws")
	t.Setenv("AUTH_CA_FILE", caFile)

	config, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := x509.NewCertPool()
	want.AddCert(cert)
	if config.AuthRootCAs == nil || !config.AuthRootCAs.Equal(want) {
		t.Errorf("AuthRootCAs does not hold the certificate from %s", caFile)
	}

	for name, contents := range map[string]string{"not a certificate": "hello", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ca.crt")
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AUTH_CA_FILE", path)
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "AUTH_CA_FILE") {
				t.Errorf("error = %v, want it to name AUTH_CA_FILE", err)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		t.Setenv("AUTH_CA_FILE", filepath.Join(t.TempDir(), "absent.crt"))
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "AUTH_CA_FILE") {
			t.Errorf("error = %v, want it to name AUTH_CA_FILE", err)
		}
	})
}

func TestConfigRefusesATokenCheckSettingWithoutAnAddress(t *testing.T) {
	clearTokenCheckEnv(t)
	values := map[string]string{
		"AUTH_FORWARDED_HOST": "hub.example.test", "AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws",
		"AUTH_TIMEOUT": "7s", "AUTH_CA_FILE": "/etc/ws-proxy/ca.crt",
	}
	for key, value := range values {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			_, err := LoadConfig()
			if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "AUTH_URL") {
				t.Errorf("error = %v, want it to name %s and AUTH_URL", err, key)
			}
		})
	}
}

func TestConfigRejectsAnIncompleteTokenCheck(t *testing.T) {
	clearTokenCheckEnv(t)
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{name: "no host", env: map[string]string{"AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws"}, wantErr: "AUTH_FORWARDED_HOST"},
		{name: "no path", env: map[string]string{"AUTH_FORWARDED_HOST": "hub.example.test"}, wantErr: "AUTH_FORWARDED_URI"},
		{
			name:    "relative path",
			env:     map[string]string{"AUTH_FORWARDED_HOST": "hub.example.test", "AUTH_FORWARDED_URI": "workspaces/a/b"},
			wantErr: "AUTH_FORWARDED_URI",
		},
		{
			name: "wrong route",
			env: map[string]string{
				"AUTH_URL": "http://authmiddleware:8080/health", "AUTH_FORWARDED_HOST": "hub.example.test",
				"AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws",
			},
			wantErr: "AUTH_URL",
		},
		{
			name: "CA file on a plaintext address",
			env: map[string]string{
				"AUTH_FORWARDED_HOST": "hub.example.test", "AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws",
				"AUTH_CA_FILE": "/etc/ws-proxy/ca.crt",
			},
			wantErr: "AUTH_CA_FILE",
		},
		{
			name: "host with a trailing newline",
			env: map[string]string{
				"AUTH_FORWARDED_HOST": "hub.example.test\n", "AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws",
			},
			wantErr: "AUTH_FORWARDED_HOST",
		},
		{
			name: "path with a trailing newline",
			env: map[string]string{
				"AUTH_FORWARDED_HOST": "hub.example.test", "AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws\n",
			},
			wantErr: "AUTH_FORWARDED_URI",
		},
		{
			name: "unparseable timeout",
			env: map[string]string{
				"AUTH_FORWARDED_HOST": "hub.example.test", "AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws", "AUTH_TIMEOUT": "five",
			},
			wantErr: "AUTH_TIMEOUT",
		},
		{
			name: "zero timeout",
			env: map[string]string{
				"AUTH_FORWARDED_HOST": "hub.example.test", "AUTH_FORWARDED_URI": "/workspaces/a/b/ssh-ws", "AUTH_TIMEOUT": "0s",
			},
			wantErr: "AUTH_TIMEOUT",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AUTH_URL", "http://authmiddleware:8080/bearer-auth")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			_, err := LoadConfig()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to name %s", err, tt.wantErr)
			}
		})
	}
	t.Run("not a URL", func(t *testing.T) {
		t.Setenv("AUTH_URL", "authmiddleware:8080")
		t.Setenv("AUTH_FORWARDED_HOST", "hub.example.test")
		t.Setenv("AUTH_FORWARDED_URI", "/workspaces/a/b/ssh-ws")
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "AUTH_URL") {
			t.Errorf("error = %v, want it to name AUTH_URL", err)
		}
	})
}

func TestConfigRejectsTargetHealthIntervalBelowProbeTimeout(t *testing.T) {
	clearTokenCheckEnv(t)
	t.Setenv("TARGET_HEALTH_INTERVAL", "1s")

	if _, err := LoadConfig(); err == nil {
		t.Error("expected an interval shorter than the probe timeout to be rejected")
	}
}

func TestConfigAcceptsTargetHealthInterval(t *testing.T) {
	clearTokenCheckEnv(t)
	t.Setenv("TARGET_HEALTH_INTERVAL", "5m")

	config, err := LoadConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := 5 * time.Minute; config.TargetHealthInterval != want {
		t.Errorf("expected %s, got %s", want, config.TargetHealthInterval)
	}
}

func TestConfigBannerPrefixHonoursExplicitEmpty(t *testing.T) {
	clearTokenCheckEnv(t)
	t.Setenv("TARGET_HEALTH_BANNER_PREFIX", "")

	config, err := LoadConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if config.TargetHealthBannerPrefix != "" {
		t.Errorf("expected the banner check to be disabled, got %q", config.TargetHealthBannerPrefix)
	}
}

func TestConfigTargetAddr(t *testing.T) {
	config := &Config{TargetHost: "localhost", TargetPort: 3333}
	expected := "localhost:3333"
	if config.TargetAddr() != expected {
		t.Errorf("expected %s, got %s", expected, config.TargetAddr())
	}
}

func TestConfigInvalidPort(t *testing.T) {
	t.Setenv("TARGET_PORT", "99999")
	_, err := LoadConfig()
	if err == nil {
		t.Error("expected error for invalid port")
	}
}

func TestConfigRejectsANonPositiveConnectionCap(t *testing.T) {
	clearTokenCheckEnv(t)
	for _, value := range []string{"0", "-1"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("MAX_CONNECTIONS", value)
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "MAX_CONNECTIONS") {
				t.Errorf("error = %v, want it to name MAX_CONNECTIONS", err)
			}
		})
	}
}

func TestConfigPingIntervalExceedsTimeout(t *testing.T) {
	t.Setenv("PING_INTERVAL", "60s")
	t.Setenv("PING_TIMEOUT", "30s")
	_, err := LoadConfig()
	if err == nil {
		t.Error("expected error when ping interval >= ping timeout")
	}
}

func TestConfigInvalidReadLimit(t *testing.T) {
	t.Setenv("READ_LIMIT", "-1")
	_, err := LoadConfig()
	if err == nil {
		t.Error("expected error for invalid read limit")
	}
}
