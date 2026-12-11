package apiclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestEndpointIsSafe(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://api.norkeel.com":   true,
		"http://localhost:8080":     true,
		"http://127.0.0.1:8080":     true,
		"http://[::1]:8080":         true,
		"http://api.norkeel.com":    false,
		"http://10.0.0.1":           false,
		"ftp://api.norkeel.com":     false,
		"https://":                  false,
		"http://localhost.evil.com": false,
	} {
		u, _ := url.Parse(raw)
		if got := EndpointIsSafe(u); got != want {
			t.Errorf("EndpointIsSafe(%s) = %v, want %v", raw, got, want)
		}
	}
	if _, err := New("http://api.norkeel.com", "t", "ua"); err == nil {
		t.Error("New accepted a cleartext endpoint")
	}
}

func TestRedirectToCleartextRefused(t *testing.T) {
	var leaked bool
	// Plain http on loopback is "safe" for the test server itself, so point
	// the redirect at a non-loopback http URL and check it is never followed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/regions" {
			http.Redirect(w, r, "http://example.invalid/api/v1/regions", http.StatusFound)
			return
		}
		leaked = true
	}))
	defer srv.Close()
	c, err := New(srv.URL, "secret", "ua")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ListRegionsWithResponse(t.Context())
	if err == nil || !strings.Contains(err.Error(), "cleartext") {
		t.Fatalf("err = %v", err)
	}
	if leaked {
		t.Error("redirect was followed")
	}
}

func TestCheckParsesErrorBody(t *testing.T) {
	hr := &http.Response{StatusCode: 422, Header: http.Header{"X-Request-Id": {"r1"}}}
	body := []byte(`{"error":{"code":"validation_error","message":"bad input","details":[{"field":"name","code":"invalid","message":"too long"}]}}`)
	err := Check(hr, body, 200)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"bad input", "422 validation_error", "name: too long", "request id: r1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing %q", err, want)
		}
	}
	if Check(&http.Response{StatusCode: 202}, nil, 200, 202) != nil {
		t.Error("wanted status reported as error")
	}
}

func TestNewRejectsBadURL(t *testing.T) {
	for _, raw := range []string{"://no-scheme", "https://", "api.norkeel.com"} {
		if _, err := New(raw, "t", "ua"); err == nil {
			t.Errorf("New(%q) accepted", raw)
		}
	}
}

func TestNewSendsTokenAndUserAgent(t *testing.T) {
	var auth, ua []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, ua = append(auth, r.Header.Get("Authorization")), append(ua, r.Header.Get("User-Agent"))
		if r.URL.Path != "/api/v1/k8s-versions" {
			t.Errorf("path %s: the trailing slash of the endpoint was kept", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	for _, token := range []string{"secret", ""} {
		c, err := New(srv.URL+"/", token, "norkeel-cli/test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.ListK8sVersionsWithResponse(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if auth[0] != "Bearer secret" || auth[1] != "" {
		t.Errorf("Authorization = %q, want the token, then none", auth)
	}
	if ua[0] != "norkeel-cli/test" {
		t.Errorf("User-Agent = %q", ua[0])
	}
}

func TestRedirectsFollowedWithinLimit(t *testing.T) {
	hops := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/regions" {
			http.Redirect(w, r, srv.URL+"/hop", http.StatusFound)
			return
		}
		// 1 + 8 redirects: 9, the most a request may follow (10 requests).
		if hops++; hops < 9 {
			http.Redirect(w, r, srv.URL+"/hop", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, "t", "ua")
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.ListRegionsWithResponse(t.Context())
	if err != nil || r.StatusCode() != 200 {
		t.Fatalf("safe redirects: %v", err)
	}
	// An endless loop stops after 10 requests.
	served := 0
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer loop.Close()
	c, _ = New(loop.URL, "t", "ua")
	if _, err := c.ListRegionsWithResponse(t.Context()); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("loop: %v", err)
	}
	if served != 10 {
		t.Errorf("loop served %d requests, want 10", served)
	}
}

func TestErrorMessages(t *testing.T) {
	for _, c := range []struct {
		err  Error
		want []string
	}{
		{Error{Status: 401, Code: "unauthorized", Message: "invalid token"}, []string{"invalid token (401 unauthorized)", "norkeel auth login"}},
		{Error{Status: 403, Code: "forbidden"}, []string{"Forbidden (403 forbidden)", "token's role does not allow this"}},
		{Error{Status: 502}, []string{"Bad Gateway (HTTP 502)"}},
		{Error{Status: 409, Message: "busy", RequestID: "r9"}, []string{"busy (HTTP 409)", "request id: r9"}},
	} {
		got := c.err.Error()
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v: %q missing %q", c.err, got, w)
			}
		}
		if c.err.Status != 401 && strings.Contains(got, "auth login") {
			t.Errorf("%d carries the 401 hint: %q", c.err.Status, got)
		}
	}
}

func TestIsNotFound(t *testing.T) {
	if !IsNotFound(fmt.Errorf("wrapped: %w", &Error{Status: 404})) {
		t.Error("wrapped 404 not recognised")
	}
	if IsNotFound(&Error{Status: 410}) || IsNotFound(errors.New("404")) || IsNotFound(nil) {
		t.Error("non-404 recognised as 404")
	}
}

func TestCheckBodies(t *testing.T) {
	if err := Check(nil, nil, 200); err == nil || err.Error() != "no response from the API" {
		t.Errorf("nil response: %v", err)
	}
	hr := &http.Response{StatusCode: 500, Header: http.Header{}}
	for body, want := range map[string]string{
		"  upstream timeout \n":                 "upstream timeout (HTTP 500)",
		"<html><body>Bad gateway</body></html>": "Internal Server Error (HTTP 500)",
		strings.Repeat("x", 300):                "Internal Server Error (HTTP 500)",
		"":                                      "Internal Server Error (HTTP 500)",
		`{"error":{"code":"internal","message":""}}`: "Internal Server Error (500 internal)",
	} {
		if err := Check(hr, []byte(body), 200); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("body %.20q: %v, want %q", body, err, want)
		}
	}
}
