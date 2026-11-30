/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// defaultTargetHealthBannerPrefix is the SSH identification string prefix from
// RFC 4253 section 4.2 and the target is the remote access server
const defaultTargetHealthBannerPrefix = "SSH-2.0-"

// defaultTargetHealthInterval is frequent enough for alerting to be timely and
// infrequent enough that the connections are negligible to the target.
const defaultTargetHealthInterval = 30 * time.Second

// The token check's variables; validateAuth refuses any of the others without the first.
const (
	envAuthURL           = "AUTH_URL"
	envAuthForwardedHost = "AUTH_FORWARDED_HOST"
	envAuthForwardedURI  = "AUTH_FORWARDED_URI"
	envAuthTimeout       = "AUTH_TIMEOUT"
	envAuthCAFile        = "AUTH_CA_FILE"
)

// defaultAuthTimeout is ample for a request inside the cluster and short enough
// that a middleware outage fails the connection inside the client's handshake
// timeout.
const defaultAuthTimeout = 5 * time.Second

// Config holds all configuration for the WebSocket proxy.
type Config struct {
	// ListenAddr is the address the HTTP server listens on.
	ListenAddr string

	// TargetHost is the TCP host to proxy to.
	TargetHost string

	// TargetPort is the TCP port to proxy to.
	TargetPort int

	// MaxSessionDuration is the maximum lifetime of a single connection.
	// After this duration, the connection is closed regardless of activity.
	MaxSessionDuration time.Duration

	// PingInterval is how often to send WebSocket ping frames.
	PingInterval time.Duration

	// PingTimeout is how long to wait for a pong response before closing.
	PingTimeout time.Duration

	// MaxConnections is the maximum number of concurrent WebSocket connections.
	// New connections are rejected with 429 when at capacity.
	MaxConnections int

	// ReadLimit is the maximum size in bytes of incoming WebSocket messages.
	ReadLimit int64

	// RevalidationInterval is how often to re-validate the session (future use).
	RevalidationInterval time.Duration

	// RevalidationEndpoint is the URL to call for re-validation (future use).
	RevalidationEndpoint string

	// TargetHealthBannerPrefix is the greeting the probe expects on connect, empty to disable.
	TargetHealthBannerPrefix string

	// TargetHealthInterval is how often the background prober checks the target.
	TargetHealthInterval time.Duration

	// AuthURL is the auth middleware's bearer-auth address. Set, every
	// connection's token is checked there before any byte is relayed; empty
	// leaves connections unchecked.
	AuthURL string

	// AuthForwardedHost is the ingress host the token was issued for.
	AuthForwardedHost string

	// AuthForwardedURI is this workspace's WebSocket path, which the token must match.
	AuthForwardedURI string

	// AuthTimeout bounds one token check.
	AuthTimeout time.Duration

	// AuthCAFile is a PEM bundle the middleware's certificate must chain to, for a
	// middleware serving TLS from a private CA. Empty trusts the system roots.
	AuthCAFile string

	// AuthRootCAs is the pool loaded from AuthCAFile.
	AuthRootCAs *x509.CertPool
}

// LoadConfig reads configuration from environment variables with sensible defaults.
// Returns an error if any value is invalid.
func LoadConfig() (*Config, error) {
	authTimeout, err := parseDurationEnv(envAuthTimeout, defaultAuthTimeout)
	if err != nil {
		return nil, err
	}
	config := &Config{
		ListenAddr:           getEnv("LISTEN_ADDR", ":8080"),
		TargetHost:           getEnv("TARGET_HOST", "127.0.0.1"),
		TargetPort:           getIntEnv("TARGET_PORT", 2222),
		MaxSessionDuration:   getDurationEnv("MAX_SESSION_DURATION", 12*time.Hour),
		PingInterval:         getDurationEnv("PING_INTERVAL", 30*time.Second),
		PingTimeout:          getDurationEnv("PING_TIMEOUT", 60*time.Second),
		MaxConnections:       getIntEnv("MAX_CONNECTIONS", 10),
		ReadLimit:            int64(getIntEnv("READ_LIMIT", 65536)),
		RevalidationInterval: getDurationEnv("REVALIDATION_INTERVAL", 5*time.Minute),
		RevalidationEndpoint: getEnv("REVALIDATION_ENDPOINT", ""),

		TargetHealthBannerPrefix: getEnvAllowEmpty(
			"TARGET_HEALTH_BANNER_PREFIX", defaultTargetHealthBannerPrefix),
		TargetHealthInterval: getDurationEnv(
			"TARGET_HEALTH_INTERVAL", defaultTargetHealthInterval),

		AuthURL:           getEnv(envAuthURL, ""),
		AuthForwardedHost: getEnv(envAuthForwardedHost, ""),
		AuthForwardedURI:  getEnv(envAuthForwardedURI, workspaceWebSocketPath()),
		AuthTimeout:       authTimeout,
		AuthCAFile:        getEnv(envAuthCAFile, ""),
	}

	if config.TargetPort < 1 || config.TargetPort > 65535 {
		return nil, fmt.Errorf("TARGET_PORT must be between 1 and 65535, got: %d", config.TargetPort)
	}

	if config.PingInterval >= config.PingTimeout {
		return nil, fmt.Errorf(
			"PING_INTERVAL (%s) must be less than PING_TIMEOUT (%s)",
			config.PingInterval, config.PingTimeout,
		)
	}

	if config.MaxConnections < 1 {
		return nil, fmt.Errorf("MAX_CONNECTIONS must be at least 1, got: %d", config.MaxConnections)
	}

	if config.ReadLimit < 1024 || config.ReadLimit > 10*1024*1024 {
		return nil, fmt.Errorf("READ_LIMIT must be between 1024 and 10485760, got: %d", config.ReadLimit)
	}

	if config.TargetHealthInterval <= targetHealthDialTimeout {
		return nil, fmt.Errorf(
			"TARGET_HEALTH_INTERVAL (%s) must be greater than the probe timeout (%s)",
			config.TargetHealthInterval, targetHealthDialTimeout,
		)
	}

	if err := config.validateAuth(); err != nil {
		return nil, err
	}
	if config.AuthURL != "" && config.AuthCAFile != "" {
		pool, err := loadCertPool(config.AuthCAFile)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", envAuthCAFile, err)
		}
		config.AuthRootCAs = pool
	}

	return config, nil
}

// loadCertPool reads a PEM bundle into a pool, refusing a file with no certificate.
func loadCertPool(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("%s holds no PEM certificate", path)
	}
	return pool, nil
}

// validateAuth checks the token check's settings once an address is given, and
// refuses any of them without the address, so a misnamed AUTH_URL cannot leave the
// check off unnoticed.
func (c *Config) validateAuth() error {
	if c.AuthURL == "" {
		for _, key := range []string{envAuthForwardedHost, envAuthForwardedURI, envAuthTimeout, envAuthCAFile} {
			if os.Getenv(key) != "" {
				return fmt.Errorf("%s is set but %s is not, so the token check would stay off", key, envAuthURL)
			}
		}
		return nil
	}
	u, err := url.Parse(c.AuthURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("AUTH_URL must be an http or https URL, got: %q", c.AuthURL)
	}
	// The middleware serves /health on the same listener, and a 200 from any other
	// route would pass every connection.
	if !strings.HasSuffix(u.Path, "/bearer-auth") {
		return fmt.Errorf("%s must name the middleware's /bearer-auth route, got path: %q", envAuthURL, u.Path)
	}
	if c.AuthCAFile != "" && u.Scheme != "https" {
		return fmt.Errorf("%s is set but %s is not https, so it would have no effect", envAuthCAFile, envAuthURL)
	}
	if c.AuthForwardedHost == "" {
		return errors.New("AUTH_FORWARDED_HOST is required when AUTH_URL is set")
	}
	if !strings.HasPrefix(c.AuthForwardedURI, "/") {
		return fmt.Errorf("AUTH_FORWARDED_URI, or WORKSPACE_NAMESPACE and WORKSPACE_NAME, must give this "+
			"workspace's path when AUTH_URL is set, got: %q", c.AuthForwardedURI)
	}
	if c.AuthTimeout <= 0 {
		return fmt.Errorf("AUTH_TIMEOUT must be positive, got: %s", c.AuthTimeout)
	}
	// net/http refuses a header value holding a control byte at request time, so a value with a
	// trailing newline would pass startup and fail every check as a middleware outage.
	for _, v := range []struct{ key, value string }{
		{envAuthForwardedHost, c.AuthForwardedHost}, {envAuthForwardedURI, c.AuthForwardedURI},
	} {
		if hasControlByte(v.value) {
			return fmt.Errorf("%s holds a control character, got: %q", v.key, v.value)
		}
	}
	return nil
}

// hasControlByte reports whether s holds a byte net/http refuses in a header value.
func hasControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// parseDurationEnv reads a duration variable and returns the parse error rather
// than the default, for a setting that must not degrade silently.
func parseDurationEnv(key string, defaultValue time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration such as 5s, got: %q", key, value)
	}
	return d, nil
}

// workspaceWebSocketPath is this workspace's route as the aws-oidc chart defines
// it, from the namespace and workspace name the pod's downward API provides.
// Empty when either is unset.
func workspaceWebSocketPath() string {
	namespace, name := os.Getenv("WORKSPACE_NAMESPACE"), os.Getenv("WORKSPACE_NAME")
	if namespace == "" || name == "" {
		return ""
	}
	return fmt.Sprintf("/workspaces/%s/%s/ssh-ws", namespace, name)
}

// TargetAddr returns the full target address in host:port format.
func (c *Config) TargetAddr() string {
	return fmt.Sprintf("%s:%d", c.TargetHost, c.TargetPort)
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// getEnvAllowEmpty is getEnv for settings where an explicitly empty value is
// meaningful rather than absent.
func getEnvAllowEmpty(key, defaultValue string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return defaultValue
}

func getDurationEnv(key string, defaultValue time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil {
			return defaultValue
		}
		return d
	}
	return defaultValue
}

func getIntEnv(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil {
			return defaultValue
		}
		return n
	}
	return defaultValue
}
