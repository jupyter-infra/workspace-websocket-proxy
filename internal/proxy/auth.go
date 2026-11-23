/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// authFailureBodyLimit bounds how much of the middleware's answer reaches the client.
const authFailureBodyLimit = 256

// Reasons on the connection error metric for a refused token check.
const (
	reasonUnauthorized    = "unauthorized"
	reasonAuthUnavailable = "auth_unavailable"
)

// A request that carries no token at all: the client's message and the log's cause.
const (
	messageMissingToken = "Missing connection token"
	causeMissingToken   = "no token"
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
}

// newAuthCheck returns nil when no middleware address is configured.
func newAuthCheck(config *Config) *authCheck {
	if config.AuthURL == "" {
		return nil
	}
	return &authCheck{
		url:           config.AuthURL,
		forwardedHost: config.AuthForwardedHost,
		forwardedURI:  config.AuthForwardedURI,
		client: &http.Client{
			Timeout: config.AuthTimeout,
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
