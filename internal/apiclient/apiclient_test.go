package apiclient

import (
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
	err := Check(hr, body, nil, 200)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"bad input", "422 validation_error", "name: too long", "request id: r1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing %q", err, want)
		}
	}
	if Check(&http.Response{StatusCode: 202}, nil, nil, 200, 202) != nil {
		t.Error("wanted status reported as error")
	}
}
