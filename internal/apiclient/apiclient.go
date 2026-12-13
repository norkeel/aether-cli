// Package apiclient builds the generated Norkeel API client with the token and
// endpoint checks the CLI needs, and turns error responses into readable errors.
package apiclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/norkeel/aether-cli/internal/client"
)

// New returns a client for endpoint that sends token as a bearer token.
//
// The token goes on every request, so the endpoint must be https, or plain http
// to a loopback host only (a local API under test). Anything else is refused
// before a request is made, rather than sending the token in cleartext.
func New(endpoint, token, userAgent string) (*client.ClientWithResponses, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("endpoint %q is not a valid URL: %w", endpoint, err)
	}
	if !EndpointIsSafe(u) {
		return nil, fmt.Errorf("endpoint %q would send the API token in cleartext or has no host; use https (plain http is accepted for localhost only)", endpoint)
	}
	hc := &http.Client{
		Timeout: 60 * time.Second,
		// A redirect must meet the same bar, or an https endpoint that
		// redirects to plain http would carry the token in cleartext.
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if !EndpointIsSafe(r.URL) {
				return fmt.Errorf("refusing a redirect to %s: it would send the API token in cleartext", r.URL.Redacted())
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
	}
	return client.NewClientWithResponses(strings.TrimRight(endpoint, "/"),
		client.WithHTTPClient(hc),
		client.WithRequestEditorFn(func(_ context.Context, r *http.Request) error {
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			r.Header.Set("User-Agent", userAgent)
			return nil
		}),
	)
}

// EndpointIsSafe reports whether a bearer token may be sent to u.
func EndpointIsSafe(u *url.URL) bool {
	host := u.Hostname()
	if host == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		if host == "localhost" {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	return false
}

// Error is an API error response.
type Error struct {
	Status    int
	Code      string
	Message   string
	Fields    []client.ValidationError
	RequestID string
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(cmp.Or(e.Message, http.StatusText(e.Status)))
	if e.Code != "" {
		fmt.Fprintf(&b, " (%d %s)", e.Status, e.Code)
	} else {
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	}
	for _, f := range e.Fields {
		fmt.Fprintf(&b, "\n  %s: %s", f.Field, f.Message)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, "\n  request id: %s", e.RequestID)
	}
	switch e.Status {
	case http.StatusUnauthorized:
		b.WriteString("\n  The API token is missing, expired or revoked: check NORKEEL_API_TOKEN if it is set, or sign in with `norkeel auth login`.")
	case http.StatusForbidden:
		b.WriteString("\n  The token's role does not allow this, or it belongs to another organization.")
	}
	return b.String()
}

// IsNotFound reports whether err is an API 404.
func IsNotFound(err error) bool { return IsStatus(err, http.StatusNotFound) }

// IsStatus reports whether err is an API error response with this status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// Check returns nil when the response status is one of want, and an *Error
// built from the body otherwise.
func Check(hr *http.Response, body []byte, want ...int) error {
	if hr == nil {
		return errors.New("no response from the API")
	}
	for _, w := range want {
		if hr.StatusCode == w {
			return nil
		}
	}
	e := &Error{Status: hr.StatusCode, RequestID: hr.Header.Get("X-Request-ID")}
	var er client.ErrorResponse
	if json.Unmarshal(body, &er) == nil {
		e.Code, e.Message = er.Error.Code, er.Error.Message
		if er.Error.Details != nil {
			e.Fields = *er.Error.Details
		}
	}
	if e.Message == "" && e.Code == "" && len(body) > 0 && len(body) < 300 && !strings.Contains(string(body), "<") {
		e.Message = strings.TrimSpace(string(body))
	}
	return e
}
