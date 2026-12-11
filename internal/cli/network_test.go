package cli

import (
	"net/netip"
	"slices"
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

	// The API refuses a write that keeps an entry it cannot parse, naming
	// it; removing that entry by its listed text, beside the unmasked one,
	// is what gets the cluster unstuck.
	if _, errOut, code := h.run("network", "deny", "web", "10.9.9.9/8"); code == 0 || !strings.Contains(errOut, "legacy-entry") {
		t.Fatalf("deny keeping legacy-entry: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; len(got) != 2 {
		t.Fatalf("a refused write changed the list: %v", got)
	}
	if _, errOut, code := h.run("network", "deny", "web", "10.9.9.9/8", "legacy-entry", "--allow-any"); code != 0 {
		t.Fatalf("deny alias: exit %d: %s", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; len(got) != 0 {
		t.Errorf("after remove --allow-any: %v", got)
	}
}

func TestNormalizeCIDRs(t *testing.T) {
	for in, want := range map[string]string{
		"10.1.2.3/8":     "10.0.0.0/8",
		" 192.0.2.7 ":    "192.0.2.7/32",
		"2001:db8::5/32": "2001:db8::/32",
		"2001:DB8::1":    "2001:db8::1/128",
		"::1":            "::1/128",
		"0.0.0.0/0":      "0.0.0.0/0",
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
}

// Entries that reduce to the same CIDR are sent once by allow and set, and a
// set naming the current list in the same order (each entry in any form that
// reduces to it) changes nothing.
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

// The refusal of a short mapped prefix names the IPv6 network the input is
// and the IPv4 network to give instead: the same length for /8 to /32, the
// bare address for /33 to /96. One bit longer than /96 is accepted as its
// IPv4 equivalent.
func TestShortMappedPrefixNamesTheIPv4Network(t *testing.T) {
	for in, want := range map[string]struct{ net, example string }{
		"::ffff:203.0.113.9/8":  {"::/8", "such as 203.0.0.0/8"},
		"::ffff:203.0.113.9/24": {"::/24", "such as 203.0.113.0/24"},
		"::ffff:203.0.113.9/31": {"::/31", "such as 203.0.113.8/31"},
		"::ffff:203.0.113.9/32": {"::/32", "such as 203.0.113.9/32"},
		"::ffff:203.0.113.9/33": {"::/33", "such as 203.0.113.9"},
		"::ffff:203.0.113.9/80": {"::/80", "such as 203.0.113.9"},
		"::ffff:203.0.113.9/96": {"::ffff:0.0.0.0/96", "such as 203.0.113.9"},
	} {
		_, err := parseCIDR(" " + in + " ")
		if err == nil || !strings.HasSuffix(err.Error(), want.example) || !strings.Contains(err.Error(), `"`+in+`"`) || !strings.Contains(err.Error(), "the network "+want.net+",") {
			t.Errorf("parseCIDR(%q) err = %v, want the trimmed input, the network %s and %q", in, err, want.net, want.example)
		}
	}
	if got, err := parseCIDR("::ffff:203.0.113.9/97"); err != nil || got != "128.0.0.0/1" {
		t.Errorf("parseCIDR(/97) = %q, %v", got, err)
	}
}

// allow and set send what the user typed in a mapped form as the IPv4
// network, and send nothing, nor warn about a broad network, when one entry
// is refused.
func TestNetworkMappedInputIsSentAsIPv4(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	if _, errOut, code := h.run("network", "set", "web", "::ffff:10.0.0.0/120", "::FFFF:192.0.2.7", "2001:db8::1"); code != 0 {
		t.Fatalf("set: exit %d: %s", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"10.0.0.0/24", "192.0.2.7/32", "2001:db8::1/128"}) {
		t.Errorf("after set: %v", got)
	}
	path := "/clusters/" + c.Id.String() + "/network"
	before := h.api.body("PUT", path)
	// The mapped spelling of an entry already there is no change.
	if _, errOut, code := h.run("network", "allow", "web", "::ffff:10.0.0.77/120"); code != 0 || !strings.Contains(errOut, "No change.") {
		t.Fatalf("allow existing: exit %d, stderr %q", code, errOut)
	}
	for _, args := range [][]string{
		{"network", "allow", "web", "128.0.0.0/1", "::ffff:198.51.100.0/24"},
		{"network", "set", "web", "::/1", "::ffff:0:0/96"},
	} {
		if _, errOut, code := h.run(args...); code == 0 || !strings.Contains(errOut, "not an IPv4 network") || strings.Contains(errOut, "Warning") {
			t.Fatalf("%v: exit %d, stderr %q", args, code, errOut)
		}
	}
	if b := h.api.body("PUT", path); string(b) != string(before) {
		t.Errorf("no change or a refused entry still sent an update: %s", b)
	}
}

// Stored entries are compared by their masked form only, never unmapped.
func TestCanonicalCIDR(t *testing.T) {
	for in, want := range map[string]string{
		"::ffff:10.0.0.1/128": "::ffff:10.0.0.1/128",
		"::ffff:10.0.0.9/120": "::ffff:10.0.0.0/120",
		"::ffff:0:0/96":       "::ffff:0.0.0.0/96",
		"10.0.0.9/24":         "10.0.0.0/24",
		"not a cidr":          "not a cidr",
	} {
		if got := canonicalCIDR(in); got != want {
			t.Errorf("canonicalCIDR(%q) = %q, want %q", in, got, want)
		}
	}
}

// allow of the mapped spelling adds the working IPv4 entry next to a dead
// stored mapped one, and keeps the dead one.
func TestNetworkAllowMappedNextToStoredMapped(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"::ffff:10.0.0.1/128"}
	if _, errOut, code := h.run("network", "allow", "web", "::ffff:10.0.0.1"); code != 0 {
		t.Fatalf("allow: exit %d: %s", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"::ffff:10.0.0.1/128", "10.0.0.1/32"}) {
		t.Errorf("after allow: %v", got)
	}
}

// remove takes entries as stored: an IPv4 network also drops a stored mapped
// prefix that unmaps to it, and a dead short mapped prefix that allow would
// refuse can still be removed by its own spelling.
func TestNetworkRemoveMappedPrefixes(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	for _, tc := range []struct {
		stored []string
		remove []string
		want   []string
	}{
		{[]string{"::ffff:10.0.0.0/104", "10.0.0.0/8", "192.0.2.0/24"}, []string{"10.0.0.0/8"}, []string{"192.0.2.0/24"}},
		{[]string{"::ffff:10.0.0.0/104", "10.0.0.0/8", "192.0.2.0/24"}, []string{"::ffff:10.0.0.0/104"}, []string{"10.0.0.0/8", "192.0.2.0/24"}},
		{[]string{"::ffff:0:0/96", "192.0.2.0/24"}, []string{"::ffff:0.0.0.0/96"}, []string{"192.0.2.0/24"}},
		{[]string{"::ffff:0:0/96", "192.0.2.0/24"}, []string{"0.0.0.0/0"}, []string{"::ffff:0:0/96", "192.0.2.0/24"}},
	} {
		h.api.networks[c.Id].AuthorizedCidrs = slices.Clone(tc.stored)
		_, errOut, code := h.run(append([]string{"network", "remove", "web"}, tc.remove...)...)
		if code != 0 {
			t.Fatalf("remove %v from %v: exit %d: %s", tc.remove, tc.stored, code, errOut)
		}
		if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, tc.want) {
			t.Errorf("remove %v from %v: stored %v, want %v", tc.remove, tc.stored, got, tc.want)
		}
		if slices.Equal(tc.stored, tc.want) && !strings.Contains(errOut, "No change.") {
			t.Errorf("remove %v from %v: stderr %q, want No change.", tc.remove, tc.stored, errOut)
		}
	}
	// One bad entry fails the whole command: the valid entry before it is
	// not removed either.
	stored := []string{"10.0.0.0/8", "192.0.2.0/24"}
	h.api.networks[c.Id].AuthorizedCidrs = slices.Clone(stored)
	if _, errOut, code := h.run("network", "remove", "web", "10.0.0.0/8", "nope"); code == 0 || !strings.Contains(errOut, `"nope" is neither a CIDR`) {
		t.Fatalf("bad entry: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, stored) {
		t.Errorf("bad entry: stored %v, want %v", got, stored)
	}
}

// "No change." compares sorted canonical lists with duplicates kept.
func TestSameCIDRSet(t *testing.T) {
	for _, tc := range []struct {
		a, b []string
		want bool
	}{
		{[]string{"10.0.0.0/24", "192.0.2.7/32"}, []string{"192.0.2.7/32", "10.0.0.9/24"}, true},
		{nil, []string{}, true},
		{[]string{"legacy"}, []string{"legacy"}, true},
		{[]string{"10.0.0.0/24"}, []string{"10.0.0.0/24", "10.0.0.1/24"}, false},
		{[]string{"10.0.0.0/24", "10.0.0.0/24"}, []string{"10.0.0.0/24", "10.0.0.0/24"}, true},
		{[]string{"10.0.0.1/32"}, []string{"::ffff:10.0.0.1/128"}, false},
		{[]string{"10.0.0.0/24"}, []string{"10.0.0.0/25"}, false},
	} {
		if got := sameCIDRSet(tc.a, tc.b); got != tc.want {
			t.Errorf("sameCIDRSet(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := sameCIDRSet(tc.b, tc.a); got != tc.want {
			t.Errorf("sameCIDRSet(%v, %v) = %v, want %v (not symmetric)", tc.b, tc.a, got, tc.want)
		}
	}

}

// allow of a network a stored list already holds twice is no change: the
// list is left as stored (set rewrites it once; see
// TestNetworkSetSameEntriesIsNoChange).
func TestNetworkAllowOverStoredDuplicateIsNoChange(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/24", "10.0.0.5/24"}
	if _, errOut, code := h.run("network", "allow", "web", "10.0.0.0/24"); code != 0 || !strings.Contains(errOut, "No change.") {
		t.Fatalf("allow: exit %d, stderr %q", code, errOut)
	}
	if b := h.api.body("PUT", "/clusters/"+c.Id.String()+"/network"); b != nil {
		t.Errorf("allow wrote the list: %s", b)
	}
}

// broadNetwork owns the boundaries: IPv4 below /8, IPv6 below /16. It only
// ever sees IPv4 or IPv6 prefixes, never a mapped one.
func TestBroadNetwork(t *testing.T) {
	for in, want := range map[string]bool{
		"0.0.0.0/0":      true,
		"128.0.0.0/1":    true,
		"254.0.0.0/7":    true,
		"10.0.0.0/8":     false,
		"203.0.113.7/32": false,
		"::/0":           true,
		"2000::/3":       true,
		"2000::/15":      true,
		"2001::/16":      false,
		"2001:db8::/32":  false,
	} {
		if got := broadNetwork(netip.MustParsePrefix(in)); got != want {
			t.Errorf("broadNetwork(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestOpensToAll(t *testing.T) {
	const empty = "leaves no authorized networks, which opens the API to every address"
	const allIPv6Opens = "adds networks that together cover every IPv6 address a client connects from (::/0), which opens the API to all of them"
	for _, tc := range []struct {
		name      string
		cur, next []string
		want      string
	}{
		{"open stays open", nil, nil, ""},
		{"a /0 on an open cluster narrows it", nil, []string{"0.0.0.0/0"}, ""},
		{"emptying", []string{"10.0.0.0/8"}, nil, empty},
		{"emptying a stored /0", []string{"0.0.0.0/0"}, []string{}, empty},
		{"unchanged", []string{"10.0.0.0/8"}, []string{"10.0.0.0/8"}, ""},
		{"adds IPv4 /0", []string{"10.0.0.0/8"}, []string{"10.0.0.0/8", "0.0.0.0/0"}, "adds 0.0.0.0/0, which opens the API to every IPv4 address"},
		{"adds IPv6 /0", []string{"10.0.0.0/8"}, []string{"::/0"}, "adds ::/0, which opens the API to every IPv6 address"},
		{"stored /0 kept", []string{"0.0.0.0/0"}, []string{"192.0.2.0/24", "0.0.0.0/0"}, ""},
		{"stored unmasked /0 kept", []string{"10.1.2.3/0"}, []string{"0.0.0.0/0"}, ""},
		{"the other family's /0 is new", []string{"0.0.0.0/0"}, []string{"0.0.0.0/0", "::/0"}, "adds ::/0, which opens the API to every IPv6 address"},
		{"unparsable entries are no /0", []string{"legacy-entry"}, []string{"legacy-entry", "0.0.0.0/0"}, "adds 0.0.0.0/0, which opens the API to every IPv4 address"},
		{"an unparsable entry alone", []string{"10.0.0.0/8"}, []string{"legacy-entry"}, ""},
		{"IPv4 halves", []string{"10.0.0.0/8"}, []string{"0.0.0.0/1", "128.0.0.0/1"}, "adds networks that together cover every IPv4 address a client connects from (0.0.0.0/0), which opens the API to all of them"},
		{"both families", []string{"10.0.0.0/8"}, []string{"::/0", "0.0.0.0/1", "128.0.0.0/1"}, "adds networks that together cover every IPv4 address a client connects from (0.0.0.0/0), which opens the API to all of them, and adds ::/0, which opens the API to every IPv6 address"},
		{"halves already stored", []string{"0.0.0.0/1", "128.0.0.0/1"}, []string{"0.0.0.0/1", "128.0.0.0/1", "::/1"}, ""},
		{"a stored /0 covers the halves", []string{"0.0.0.0/0"}, []string{"0.0.0.0/1", "128.0.0.0/1"}, ""},
		{"dropping a half narrows", []string{"0.0.0.0/1", "128.0.0.0/1"}, []string{"0.0.0.0/1"}, ""},
		{"all but 0.0.0.0/8 already stored", []string{"1.0.0.0/8", "2.0.0.0/7", "4.0.0.0/6", "8.0.0.0/5", "16.0.0.0/4", "32.0.0.0/3", "64.0.0.0/2", "128.0.0.0/1"}, []string{"0.0.0.0/0"}, ""},
		{"all IPv6 but the mapped range", []string{"10.0.0.0/8"}, coverExcept(allIPv6, ipv4Mapped), allIPv6Opens},
		{"all IPv6 but one more /96", []string{"10.0.0.0/8"}, coverExcept(allIPv6, netip.MustParsePrefix("::fffe:0:0/96")), ""},
		{"all IPv6 but both no-client /96s", []string{"10.0.0.0/8"}, coverExcept(allIPv6, ipv4Compatible, ipv4Mapped), allIPv6Opens},
		{"and a real hole", []string{"10.0.0.0/8"}, coverExcept(allIPv6, ipv4Compatible, ipv4Mapped, netip.MustParsePrefix("2001:db8::/32")), ""},
		{"stored padded /0 kept", []string{" 0.0.0.0/0 "}, []string{"0.0.0.0/0", "192.0.2.0/24"}, ""},
	} {
		if got := opensToAll(tc.cur, tc.next); got != tc.want {
			t.Errorf("%s: opensToAll(%q, %q) = %q, want %q", tc.name, tc.cur, tc.next, got, tc.want)
		}
	}
}

// The refusal names the cluster and why; emptying keeps its own reason, and
// a /0 already stored needs no flag to stay or to have others removed.
func TestSlashZeroGuardMessages(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
	for args, want := range map[string]string{
		"allow web 1.2.3.4/0":   "this change to cluster web adds 0.0.0.0/0, which opens the API to every IPv4 address; pass --allow-any if that is what you want",
		"set web ::/0":          "this change to cluster web adds ::/0, which opens the API to every IPv6 address; pass --allow-any if that is what you want",
		"remove web 10.0.0.0/8": "this change to cluster web leaves no authorized networks, which opens the API to every address; pass --allow-any if that is what you want",
	} {
		if _, errOut, code := h.run(append([]string{"network"}, strings.Fields(args)...)...); code == 0 || !strings.Contains(errOut, want) {
			t.Errorf("%s: exit %d, stderr %q, want %q", args, code, errOut, want)
		}
	}
	if b := h.api.body("PUT", "/clusters/"+c.Id.String()+"/network"); b != nil {
		t.Fatalf("a refused change was sent: %s", b)
	}

	// --allow-any on allow lets the /0 through, with no warning.
	if _, errOut, code := h.run("network", "allow", "web", "0.0.0.0/0", "--allow-any"); code != 0 || errOut != "" {
		t.Fatalf("allow --allow-any: exit %d, stderr %q", code, errOut)
	}
	// With the /0 stored: the same list is no change, and removing another
	// entry needs no flag.
	if _, errOut, code := h.run("network", "set", "web", "0.0.0.0/0", "10.0.0.0/8"); code != 0 || errOut != "No change.\n" {
		t.Errorf("set unchanged: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("network", "remove", "web", "10.0.0.0/8"); code != 0 {
		t.Errorf("remove beside a stored /0: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"0.0.0.0/0"}) {
		t.Errorf("stored %v", got)
	}
}

// The IPv6 warning gives the share of the IPv6 space at the boundary.
func TestBroadIPv6WarningText(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	if _, errOut, code := h.run("network", "set", "web", "2001:db8::/15", "::/1"); code != 0 || errOut != "Warning: 2000::/15 admits 1/32768 of all IPv6 addresses.\nWarning: ::/1 admits 1/2 of all IPv6 addresses.\n" {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// The warning names a broad network once, in its canonical form, on stderr
// only, and only for allow and set.
func TestBroadIPv4WarningText(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	out, errOut, code := h.run("network", "set", "web", "1.2.3.4/7", "0.0.0.0/7", "-o", "json")
	if code != 0 {
		t.Fatalf("set: exit %d: %s", code, errOut)
	}
	if want := "Warning: 0.0.0.0/7 admits 1/128 of all IPv4 addresses.\n"; errOut != want {
		t.Errorf("stderr %q, want %q", errOut, want)
	}
	if strings.Contains(out, "Warning") || !strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Errorf("stdout %q: the warning must stay off the JSON on stdout", out)
	}
	if _, errOut, code := h.run("network", "allow", "web", "200.1.2.3/6"); code != 0 || errOut != "Warning: 200.0.0.0/6 admits 1/64 of all IPv4 addresses.\n" {
		t.Errorf("allow: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("network", "remove", "web", "0.0.0.0/7", "200.0.0.0/6", "--allow-any"); code != 0 || strings.Contains(errOut, "Warning") {
		t.Errorf("remove: exit %d, stderr %q", code, errOut)
	}
}

func TestHalves(t *testing.T) {
	for in, want := range map[string]string{
		"0.0.0.0/0":      "0.0.0.0/1 128.0.0.0/1",
		"10.0.0.0/8":     "10.0.0.0/9 10.128.0.0/9",
		"10.0.0.0/31":    "10.0.0.0/32 10.0.0.1/32",
		"::/0":           "::/1 8000::/1",
		"2001:db8::/127": "2001:db8::/128 2001:db8::1/128",
	} {
		lo, hi := halves(netip.MustParsePrefix(in))
		if got := lo.String() + " " + hi.String(); got != want {
			t.Errorf("halves(%s) = %s, want %s", in, got, want)
		}
	}
}

// covers splits down to single addresses, across byte boundaries.
func TestCoversHosts(t *testing.T) {
	var hosts []netip.Prefix
	for i := range 256 {
		hosts = append(hosts, netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}), 32))
	}
	net24 := netip.MustParsePrefix("10.0.0.0/24")
	if !covers(hosts, net24) {
		t.Error("256 hosts do not cover their /24")
	}
	if covers(slices.Delete(slices.Clone(hosts), 77, 78), net24) {
		t.Error("255 hosts cover a /24")
	}
	if !covers(prefixes([]string{"::", "::1"}), netip.MustParsePrefix("::/127")) {
		t.Error("two /128s do not cover their /127")
	}
}

func TestRepairStored(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stored   []string
		out      []string
		repaired [][2]string
	}{
		{"empty", nil, nil, nil},
		{"bare before its /32 merges into it", []string{"192.0.2.1", "192.0.2.1/32"}, []string{"192.0.2.1/32"}, [][2]string{{"192.0.2.1", "192.0.2.1/32"}}},
		{"bare after its /32 is merged, not rewritten", []string{"192.0.2.1/32", "192.0.2.1"}, []string{"192.0.2.1/32"}, nil},
		{"padding is masked too", []string{" 10.1.2.3/8 "}, []string{"10.0.0.0/8"}, [][2]string{{" 10.1.2.3/8 ", "10.0.0.0/8"}}},
		{"an unmasked entry the API accepts stays", []string{"10.1.2.3/8", " 10.0.0.0/8 "}, []string{"10.1.2.3/8", "10.0.0.0/8"}, [][2]string{{" 10.0.0.0/8 ", "10.0.0.0/8"}}},
		{"a stored mapped address is not unmapped", []string{"::ffff:10.0.0.1"}, []string{"::ffff:10.0.0.1/128"}, [][2]string{{"::ffff:10.0.0.1", "::ffff:10.0.0.1/128"}}},
		{"a zone is dropped", []string{"fe80::1%eth0"}, []string{"fe80::1/128"}, [][2]string{{"fe80::1%eth0", "fe80::1/128"}}},
		{"unrepairable entries stay, once", []string{"office-vpn", "office-vpn"}, []string{"office-vpn"}, nil},
	} {
		out, repaired := repairStored(tc.stored)
		if !slices.Equal(out, tc.out) || !slices.Equal(repaired, tc.repaired) {
			t.Errorf("%s: repairStored(%q) = %q, %q, want %q, %q", tc.name, tc.stored, out, repaired, tc.out, tc.repaired)
		}
	}
}

// A repaired entry is no addition: a broad one is not warned about, and the
// Note goes to stderr after the write, leaving JSON on stdout clean.
func TestRepairNoteAndWarnings(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{" 128.0.0.0/1 ", "10.0.0.0/8"}
	out, errOut, code := h.run("network", "allow", "web", "192.0.2.0/24", "-o", "json")
	if code != 0 || strings.Contains(errOut, "Warning") || !strings.Contains(errOut, `rewrote the stored entry " 128.0.0.0/1 " as 128.0.0.0/1`) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if strings.Contains(out, "rewrote") || !strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Errorf("stdout %q", out)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"128.0.0.0/1", "10.0.0.0/8", "192.0.2.0/24"}) {
		t.Errorf("stored %v", got)
	}
}

// A failed write rewrote nothing, so it notes nothing; a write that keeps an
// unrepairable entry is refused by the API, also without a Note.
func TestRepairNoteOnlyAfterAWrite(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"192.0.2.1", "10.0.0.0/8"}
	h.api.fail["PUT /api/v1/organizations/*/clusters/*/network"] = 500
	if _, errOut, code := h.run("network", "allow", "web", "203.0.113.0/24"); code == 0 || strings.Contains(errOut, "rewrote") {
		t.Errorf("failed write: exit %d, stderr %q", code, errOut)
	}
	h.api.networks[c.Id].AuthorizedCidrs = []string{"192.0.2.1", "office-vpn"}
	_, errOut, code := h.run("network", "allow", "web", "203.0.113.0/24")
	if code == 0 || strings.Contains(errOut, "rewrote") || !strings.Contains(errOut, "office-vpn") {
		t.Errorf("unrepairable: exit %d, stderr %q", code, errOut)
	}
	// The refused write still carried the repaired form.
	if b := string(h.api.body("PUT", "/clusters/"+c.Id.String()+"/network")); !strings.Contains(b, `"192.0.2.1/32"`) || strings.Contains(b, `"192.0.2.1"`) {
		t.Errorf("sent %s", b)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"192.0.2.1", "office-vpn"}) {
		t.Errorf("a refused write changed the list: %v", got)
	}
}

// coverExcept lists networks that together cover the masked prefix t except
// the holes. A hole holding all of t (equal, shorter or unmasked) leaves
// nothing to cover, so the split stops there and never halves a /128.
func coverExcept(t netip.Prefix, holes ...netip.Prefix) []string {
	if slices.ContainsFunc(holes, func(h netip.Prefix) bool { return h.Bits() <= t.Bits() && h.Contains(t.Addr()) }) {
		return nil
	}
	if !slices.ContainsFunc(holes, t.Overlaps) {
		return []string{t.String()}
	}
	lo, hi := halves(t)
	return append(coverExcept(lo, holes...), coverExcept(hi, holes...)...)
}

// The IPv6 cover that skips both no-client /96s is made only of networks
// allow accepts and sends as given, so it is a list a user can actually send.
func TestIPv6NoClientCoverIsAccepted(t *testing.T) {
	for _, s := range coverExcept(allIPv6, ipv4Compatible, ipv4Mapped) {
		if got, err := parseCIDR(s); err != nil || got != s {
			t.Errorf("the cover holds %s, which allow takes as %q, %v", s, got, err)
		}
	}
}

// A hole that holds all of the prefix to cover, or is unmasked, leaves
// nothing to list rather than splitting down to a /128.
func TestCoverExceptEnclosingHole(t *testing.T) {
	for _, tc := range []struct {
		t, hole string
		want    []string
	}{
		{"2001:db8::/120", "2001:db8::/32", nil},
		{"2001:db8::/32", "2001:db8::1/32", nil},
		{"2001:db8::/31", "2001:db8::1/32", []string{"2001:db9::/32"}},
	} {
		if got := coverExcept(netip.MustParsePrefix(tc.t), netip.MustParsePrefix(tc.hole)); !slices.Equal(got, tc.want) {
			t.Errorf("coverExcept(%s, %s) = %v, want %v", tc.t, tc.hole, got, tc.want)
		}
	}
}
