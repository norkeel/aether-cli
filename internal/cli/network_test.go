package cli

import (
	"strings"
	"testing"
)

func TestNetworkShow(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	out, errOut, code := h.run("network", "show", "web")
	if code != 0 || !strings.Contains(squash(out), "Authorized networks: any address (no restriction)") ||
		!strings.Contains(squash(out), "Rate limit: 10 connections/s, burst 20") || !strings.Contains(out, c.Id.String()) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	out, _, code = h.run("network", "show", "web", "-o", "json")
	if code != 0 || !strings.Contains(out, `"authorized_cidrs": []`) || !strings.Contains(out, `"burst": 20`) {
		t.Fatalf("json: exit %d, stdout %q", code, out)
	}
}

func TestNetworkSet(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)

	out, errOut, code := h.run("network", "set", "web", "198.51.100.0/24", "2001:db8::1")
	if code != 0 || !strings.Contains(out, "198.51.100.0/24, 2001:db8::1/128") {
		t.Fatalf("set: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	n := h.api.network(c.Id)
	if strings.Join(n.AuthorizedCidrs, ",") != "198.51.100.0/24,2001:db8::1/128" || n.ApiServerRateLimit == nil || n.ApiServerRateLimit.MaxConnectionsPerSecond != 10 {
		t.Errorf("network = %+v", n)
	}

	if _, errOut, code := h.run("network", "set", "web"); code == 0 || !strings.Contains(errOut, "give at least one network, or --allow-any") {
		t.Fatalf("empty set: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("network", "set", "web", "300.1.1.1"); code == 0 || !strings.Contains(errOut, "neither a CIDR nor an IP") {
		t.Fatalf("bad cidr: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; len(got) != 2 {
		t.Fatalf("rejected sets changed the list: %v", got)
	}

	out, errOut, code = h.run("network", "set", "web", "--allow-any")
	if code != 0 || !strings.Contains(out, "any address") {
		t.Fatalf("--allow-any: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; len(got) != 0 {
		t.Errorf("after --allow-any: %v", got)
	}
}

func TestNetworkNoChangeSkipsWrite(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	// Entries the API stored unmasked still match what the user types.
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.1.2.3/8", "legacy-entry"}
	path := "/clusters/" + c.Id.String() + "/network"

	out, errOut, code := h.run("network", "allow", "web", "10.0.0.0/8")
	if code != 0 || !strings.Contains(errOut, "No change.") || !strings.Contains(out, "10.1.2.3/8, legacy-entry") {
		t.Fatalf("allow existing: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if b := h.api.body("PUT", path); b != nil {
		t.Errorf("an unchanged list was written: %s", b)
	}

	if _, errOut, code := h.run("network", "deny", "web", "10.9.9.9/8"); code != 0 {
		t.Fatalf("deny alias: exit %d: %s", code, errOut)
	}
	if got := strings.Join(h.api.network(c.Id).AuthorizedCidrs, ","); got != "legacy-entry" {
		t.Errorf("after remove: %s", got)
	}

	// Removing the last entry with --allow-any opens the API.
	h.api.networks[c.Id].AuthorizedCidrs = []string{"192.0.2.1/32"}
	if _, errOut, code := h.run("network", "remove", "web", "192.0.2.1", "--allow-any"); code != 0 {
		t.Fatalf("remove last --allow-any: exit %d: %s", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; len(got) != 0 {
		t.Errorf("after remove --allow-any: %v", got)
	}
}

func TestNormalizeCIDRs(t *testing.T) {
	for in, want := range map[string]string{
		"10.1.2.3/8":      "10.0.0.0/8",
		" 192.0.2.7 ":     "192.0.2.7/32",
		"2001:db8::5/32":  "2001:db8::/32",
		"2001:DB8::1":     "2001:db8::1/128",
		"::1":             "::1/128",
		"0.0.0.0/0":       "0.0.0.0/0",
		"::ffff:10.0.0.1": "::ffff:10.0.0.1/128",
	} {
		if got, err := parseCIDR(in); err != nil || got != want {
			t.Errorf("parseCIDR(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "10.0.0.0/33", "10.0.0", "host.example", "10.0.0.0/8/8"} {
		if _, err := parseCIDR(bad); err == nil || !strings.Contains(err.Error(), "neither a CIDR nor an IP") {
			t.Errorf("parseCIDR(%q) err = %v", bad, err)
		}
	}
	// The list keeps the given order, drops entries that reduce to one
	// already in it, and fails whole on a bad entry.
	got, err := normalizeCIDRs([]string{"10.0.0.9/24", "192.0.2.7", "10.0.0.1/24", "192.0.2.7/32"})
	if err != nil || strings.Join(got, ",") != "10.0.0.0/24,192.0.2.7/32" {
		t.Errorf("normalizeCIDRs = %v, %v", got, err)
	}
	if got, err := normalizeCIDRs([]string{"10.0.0.0/8", "bad", "192.0.2.1"}); err == nil || got != nil {
		t.Errorf("normalizeCIDRs with a bad entry = %v, %v", got, err)
	}
	if canonicalCIDR("not a cidr") != "not a cidr" || canonicalCIDR("10.0.0.1/8") != "10.0.0.0/8" {
		t.Error("canonicalCIDR")
	}
}

// Entries that reduce to the same CIDR are sent once by allow and set, and a
// set that only repeats the current list in another form changes nothing.
func TestNetworkDuplicates(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	cidrs := func() string { return strings.Join(h.api.network(c.Id).AuthorizedCidrs, ",") }

	if _, errOut, code := h.run("network", "set", "web", "10.0.0.1/24", "10.0.0.9/24", "203.0.113.7", "203.0.113.7/32"); code != 0 {
		t.Fatalf("set: exit %d: %s", code, errOut)
	}
	if got := cidrs(); got != "10.0.0.0/24,203.0.113.7/32" {
		t.Errorf("after set: %s", got)
	}

	if _, errOut, code := h.run("network", "allow", "web", "192.0.2.1", "192.0.2.1/32", " 192.0.2.1 ", "10.0.0.5/24"); code != 0 {
		t.Fatalf("allow: exit %d: %s", code, errOut)
	}
	if got := cidrs(); got != "10.0.0.0/24,203.0.113.7/32,192.0.2.1/32" {
		t.Errorf("after allow: %s", got)
	}

	out, errOut, code := h.run("network", "set", "web", "10.0.0.3/24", "203.0.113.7", "192.0.2.1", "10.0.0.0/24")
	if code != 0 || !strings.Contains(errOut, "No change.") || !strings.Contains(out, "10.0.0.0/24, 203.0.113.7/32, 192.0.2.1/32") {
		t.Fatalf("set same list: exit %d, stdout %q, stderr %q", code, out, errOut)
	}

	if _, errOut, code := h.run("network", "remove", "web", "10.0.0.0/24", "10.0.0.200/24", "203.0.113.7"); code != 0 {
		t.Fatalf("remove: exit %d: %s", code, errOut)
	}
	if got := cidrs(); got != "192.0.2.1/32" {
		t.Errorf("after remove: %s", got)
	}
}
