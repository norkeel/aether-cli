package cli

import (
	"strings"
	"testing"
)

// TestErrorsStopCommands checks that each command step's failure ends the
// command with the API's error (or the local one), rather than being
// dropped.
func TestErrorsStopCommands(t *testing.T) {
	const (
		org      = "/api/v1/organizations/*"
		cluster  = org + "/clusters/*"
		injected = "injected failure (500 injected)"
	)
	for _, tc := range []struct {
		name     string
		signedIn bool
		fail     string
		args     []string
		want     string
	}{
		{"versions", false, "GET /api/v1/k8s-versions", []string{"versions"}, injected},
		{"orgs list without token", false, "", []string{"orgs", "list"}, "not signed in"},
		{"orgs use list fails", true, "GET /api/v1/organizations", []string{"orgs", "use", "acme"}, injected},
		{"org lookup fails", true, "GET /api/v1/organizations", []string{"clusters", "list"}, injected},
		{"cluster lookup without token", false, "", []string{"clusters", "get", "web"}, "not signed in"},
		{"cluster list fails", true, "GET " + org + "/clusters", []string{"clusters", "get", "web"}, injected},
		{"create without token", false, "", []string{"clusters", "create", "x", "--region", "hel1", "--version", "1.33"}, "not signed in"},
		{"create fails", true, "POST " + org + "/clusters", []string{"clusters", "create", "x", "--region", "hel1", "--version", "1.33"}, injected},
		{"create wait read fails", true, "GET " + cluster, []string{"clusters", "create", "x", "--region", "hel1", "--version", "1.33", "--wait"}, injected},
		{"delete unknown", true, "", []string{"clusters", "delete", "nope", "--yes"}, `no cluster named "nope"`},
		{"delete fails", true, "DELETE " + cluster, []string{"clusters", "delete", "web", "--yes"}, injected},
		{"delete wait read fails", true, "GET " + cluster, []string{"clusters", "delete", "web", "--yes", "--wait"}, injected},
		{"network show fails", true, "GET " + cluster + "/network", []string{"network", "show", "web"}, injected},
		{"network read fails", true, "GET " + cluster + "/network", []string{"network", "allow", "web", "192.0.2.1"}, injected},
		{"network write fails", true, "PUT " + cluster + "/network", []string{"network", "allow", "web", "192.0.2.1"}, injected},
		{"network unknown cluster", true, "", []string{"network", "allow", "nope", "192.0.2.1"}, `no cluster named "nope"`},
		{"network show unknown cluster", true, "", []string{"network", "show", "nope"}, `no cluster named "nope"`},
		{"kubeconfig unknown cluster", true, "", []string{"kubeconfig", "nope"}, `no cluster named "nope"`},
		{"pools list unknown cluster", true, "", []string{"nodepools", "list", "-c", "nope"}, `no cluster named "nope"`},
		{"network remove bad cidr", true, "", []string{"network", "remove", "web", "nope"}, "neither a CIDR"},
		{"pools list fails", true, "GET " + cluster + "/nodepools", []string{"nodepools", "list", "-c", "web"}, injected},
		{"pool lookup fails", true, "GET " + cluster + "/nodepools", []string{"nodepools", "get", "default", "-c", "web"}, injected},
		{"pool lookup unknown cluster", true, "", []string{"nodepools", "get", "default", "-c", "nope"}, `no cluster named "nope"`},
		{"pool create unknown cluster", true, "", append([]string{"nodepools", "create", "p", "-c", "nope"}, poolSizeFlags...), `no cluster named "nope"`},
		{"pool create fails", true, "POST " + cluster + "/nodepools", append([]string{"nodepools", "create", "p", "-c", "web"}, poolSizeFlags...), injected},
		{"pool create wait read fails", true, "GET " + cluster + "/nodepools/*", append([]string{"nodepools", "create", "p", "-c", "web", "--wait"}, poolSizeFlags...), injected},
		{"pool scale unknown pool", true, "", []string{"nodepools", "scale", "nope", "-c", "web", "--nodes", "1"}, `no node pool "nope"`},
		{"pool scale wait read fails", true, "GET " + cluster + "/nodepools/*", []string{"nodepools", "scale", "default", "-c", "web", "--nodes", "1", "--wait"}, injected},
		{"pool delete unknown pool", true, "", []string{"nodepools", "delete", "nope", "-c", "web", "-y"}, `no node pool "nope"`},
		{"pool delete fails", true, "DELETE " + cluster + "/nodepools/*", []string{"nodepools", "delete", "default", "-c", "web", "-y"}, injected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.signedIn {
				h.signedIn()
			}
			c := h.api.addCluster("web", false)
			h.api.addPool(c, "default", 2, 2, 2)
			if tc.fail != "" {
				h.api.fail[tc.fail] = 500
			}
			_, errOut, code := h.run(tc.args...)
			if code == 0 || !strings.Contains(errOut, tc.want) {
				t.Fatalf("exit %d, stderr %q, want %q", code, errOut, tc.want)
			}
		})
	}
}
