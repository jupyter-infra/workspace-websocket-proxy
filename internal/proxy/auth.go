/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// authFailureBodyLimit bounds how much of the middleware's answer reaches the client.
const authFailureBodyLimit = 256

// Reasons on the connection error metric for a refused connection.
const (
	reasonUnauthorized     = "unauthorized"
	reasonAuthUnavailable  = "auth_unavailable"
	reasonChecksAtCap      = "auth_checks_at_cap"
	reasonCapacityExceeded = "capacity_exceeded"
)

// Refusals answered before the middleware is asked: the client's message and the
// log's cause.
const (
	messageMissingToken   = "Missing connection token"
	causeMissingToken     = "no token"
	messageMalformedToken = "Malformed connection token"
	causeMalformedToken   = "token has bytes outside the bearer token alphabet"
	messageChecksAtCap    = "Too many connection attempts"
	causeChecksAtCap      = "token checks in flight at the connection cap"
)

// authCheck asks the auth middleware whether a connection's token is valid for
// this workspace, the question Traefik asks it at the ingress. The forwarded URI
// and host come from configuration, never from the request: a token is bound to
// one workspace's path, and a client able to name the path could present a token
// for a workspace of its own.
type authCheck struct {
	url           string
	forwardedHost string
	forwardedURI  string
	client        *http.Client
	// inFlight caps concurrent checks at the connection cap, so attempts on the
	// sidecar's port cannot fan out to the middleware without bound.
	inFlight chan struct{}
}

// newAuthCheck returns nil when no middleware address is configured.
func newAuthCheck(config *Config) *authCheck {
	if config.AuthURL == "" {
		return nil
	}
	// The middleware is a cluster service: no proxy from the environment, and the
	// configured CA when it serves TLS from a private one.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if config.AuthRootCAs != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: config.AuthRootCAs, MinVersion: tls.VersionTLS12}
	}
	return &authCheck{
		url:           config.AuthURL,
		forwardedHost: config.AuthForwardedHost,
		forwardedURI:  config.AuthForwardedURI,
		inFlight:      make(chan struct{}, config.MaxConnections),
		client: &http.Client{
			Timeout:   config.AuthTimeout,
			Transport: transport,
			// A redirect to a page that answers 200 would accept any token; the 3xx
			// itself lands in the refusing branch of check instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// authFailure is the refusal sent to a client whose connection may not be relayed.
// cause is for the sidecar's log: the middleware's answer or the transport error,
// which the client's message does not carry.
type authFailure struct {
	status  int
	reason  string
	message string
	cause   string
}

// check returns nil when the middleware accepts the request's token for this
// workspace. A 401 or 403 from the middleware is passed through; any other answer,
// or none, refuses with 503, so a middleware outage closes the door.
func (a *authCheck) check(ctx context.Context, r *http.Request) *authFailure {
	token := bearerToken(r)
	if token == "" {
		return &authFailure{
			status: http.StatusUnauthorized, reason: reasonUnauthorized, message: messageMissingToken, cause: causeMissingToken,
		}
	}
	if !isToken68(token) {
		return &authFailure{
			status: http.StatusUnauthorized, reason: reasonUnauthorized,
			message: messageMalformedToken, cause: causeMalformedToken,
		}
	}
	select {
	case a.inFlight <- struct{}{}:
		defer func() { <-a.inFlight }()
	default:
		return &authFailure{
			status: http.StatusTooManyRequests, reason: reasonChecksAtCap,
			message: messageChecksAtCap, cause: causeChecksAtCap,
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return unavailable("Token check unavailable", err.Error())
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Forwarded-Uri", a.forwardedURI)
	req.Header.Set("X-Forwarded-Host", a.forwardedHost)
	resp, err := a.client.Do(req)
	if err != nil {
		return unavailable("Token check unavailable", err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, authFailureBodyLimit))
	answer := strings.TrimSpace(string(body))

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		if answer == "" {
			answer = http.StatusText(resp.StatusCode)
		}
		return &authFailure{status: resp.StatusCode, reason: reasonUnauthorized, message: answer, cause: answer}
	default:
		return unavailable(fmt.Sprintf("Token check failed (HTTP %d)", resp.StatusCode),
			fmt.Sprintf("HTTP %d: %s", resp.StatusCode, answer))
	}
}

func unavailable(message, cause string) *authFailure {
	return &authFailure{
		status: http.StatusServiceUnavailable, reason: reasonAuthUnavailable, message: message, cause: cause,
	}
}

// bearerToken returns the connection token from the Authorization header, or
// from the token query parameter the operator's connection URL carries.
func bearerToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, token, _ := strings.Cut(auth, " ")
		if strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(token)
		}
		return ""
	}
	return r.URL.Query().Get("token")
}

// isToken68 reports whether s uses only the bearer token alphabet of RFC 6750. A
// control byte from the query would make the transport refuse the outbound header,
// which would count as a middleware outage.
func isToken68(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		case c == '-', c == '.', c == '_', c == '~', c == '+', c == '/', c == '=':
		default:
			return false
		}
	}
	return true
}
