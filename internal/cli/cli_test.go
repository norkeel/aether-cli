package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norkeel/aether-cli/internal/apiclient"
	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/config"
)

func TestAuthLoginSavesTokenAndOnlyOrg(t *testing.T) {
	h := newHarness(t)
	h.stdin = testToken + "\n"
	out, errOut, code := h.run("auth", "login", "--with-token")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "Organization: Acme (acme)") {
		t.Errorf("stdout = %q", out)
	}
	path := h.env["NORKEEL_CONFIG"]
	f, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if f.Token != testToken || f.OrganizationID != h.api.org.Id.String() {
		t.Errorf("saved %+v", f)
	}
	requirePrivate(t, path)
	// The saved token now works without the environment variable.
	if _, errOut, code := h.run("clusters", "list"); code != 0 {
		t.Fatalf("clusters list after login: exit %d: %s", code, errOut)
	}
}

func TestAuthLoginRejectsBadToken(t *testing.T) {
	h := newHarness(t)
	h.stdin = "wrong\n"
	_, errOut, code := h.run("auth", "login")
	if code == 0 || !strings.Contains(errOut, "not accepted") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if _, err := os.Stat(h.env["NORKEEL_CONFIG"]); !os.IsNotExist(err) {
		t.Errorf("a rejected token was saved")
	}
}

func TestNotSignedIn(t *testing.T) {
	h := newHarness(t)
	_, errOut, code := h.run("clusters", "list")
	if code == 0 || !strings.Contains(errOut, "norkeel auth login") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestAPIErrorShowsRequestIDAndHint(t *testing.T) {
	h := newHarness(t)
	h.env["NORKEEL_API_TOKEN"] = "revoked"
	_, errOut, code := h.run("regions")
	if code == 0 || !strings.Contains(errOut, "request id: req-123") || !strings.Contains(errOut, "expired or revoked") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestVersionsNeedNoToken(t *testing.T) {
	h := newHarness(t)
	out, errOut, code := h.run("versions")
	if code != 0 || !strings.Contains(out, "1.33.4") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestClustersListJSON(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	out, errOut, code := h.run("clusters", "list", "-o", "json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var cs []client.Cluster
	if err := json.Unmarshal([]byte(out), &cs); err != nil || len(cs) != 1 || cs[0].Name != "web" {
		t.Fatalf("json = %q (%v)", out, err)
	}
}

func TestClustersGetByName(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", true)
	out, _, code := h.run("clusters", "get", "web")
	if code != 0 || !strings.Contains(out, c.Id.String()) || !strings.Contains(out, "public") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if _, errOut, code := h.run("clusters", "get", "nope"); code == 0 || !strings.Contains(errOut, `no cluster named "nope"`) {
		t.Fatalf("missing cluster: exit %d, stderr %q", code, errOut)
	}
}

func TestClustersCreateWait(t *testing.T) {
	h := newHarness(t).signedIn()
	out, errOut, code := h.run("clusters", "create", "api", "--region", "hel1", "--version", "1.33", "--wait")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "cluster api: running") || !strings.Contains(out, "running") {
		t.Errorf("stdout %q, stderr %q", out, errOut)
	}
	var req client.CreateClusterRequest
	if err := json.Unmarshal(h.api.body("POST", "/clusters"), &req); err != nil {
		t.Fatalf("create request body: %v", err)
	}
	if req.PublicEndpoint != nil || req.Plan != nil {
		t.Errorf("create sent public_endpoint/plan unasked: %+v", req)
	}
}

func TestClustersDeleteNeedsConfirmation(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)

	_, errOut, code := h.run("clusters", "delete", "web")
	if got, _ := h.api.cluster(c.Id); code == 0 || !strings.Contains(errOut, "--yes") || got.Status != client.ClusterStatusRunning {
		t.Fatalf("delete without --yes and without a terminal: exit %d, stderr %q", code, errOut)
	}

	h.terminal, h.stdin = true, "wrong\n"
	if _, errOut, code := h.run("clusters", "delete", "web"); code == 0 || !strings.Contains(errOut, "did not match") {
		t.Fatalf("wrong name typed: exit %d, stderr %q", code, errOut)
	}

	h.stdin = "web\n"
	if _, errOut, code := h.run("clusters", "delete", "web", "--wait"); code != 0 || !strings.Contains(errOut, "deleted") {
		t.Fatalf("typed name: exit %d, stderr %q", code, errOut)
	}
	if _, ok := h.api.cluster(c.Id); ok {
		t.Errorf("cluster still present")
	}
}

func TestNetworkAllowRemoveKeepsRateLimit(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)

	if _, errOut, code := h.run("network", "allow", "web", "203.0.113.7", "10.0.0.1/8"); code != 0 {
		t.Fatalf("allow: exit %d: %s", code, errOut)
	}
	n := h.api.network(c.Id)
	if got := strings.Join(n.AuthorizedCidrs, ","); got != "203.0.113.7/32,10.0.0.0/8" {
		t.Errorf("cidrs = %s", got)
	}
	if n.ApiServerRateLimit == nil || n.ApiServerRateLimit.Burst != 20 {
		t.Errorf("rate limit lost: %+v", n.ApiServerRateLimit)
	}

	if _, errOut, code := h.run("network", "remove", "web", "10.0.0.0/8"); code != 0 {
		t.Fatalf("remove: exit %d: %s", code, errOut)
	}
	// Removing the last entry would open the API to everyone.
	if _, errOut, code := h.run("network", "remove", "web", "203.0.113.7/32"); code == 0 || !strings.Contains(errOut, "--allow-any") {
		t.Fatalf("remove last: exit %d, stderr %q", code, errOut)
	}
	if len(h.api.network(c.Id).AuthorizedCidrs) != 1 {
		t.Errorf("last entry was removed without --allow-any")
	}
	if _, errOut, code := h.run("network", "allow", "web", "not-an-ip"); code == 0 || !strings.Contains(errOut, "neither a CIDR") {
		t.Fatalf("bad cidr: exit %d, stderr %q", code, errOut)
	}
}

func TestKubeconfigPrivateGoesThroughAPI(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("priv", false)
	h.api.addCluster("pub", true)

	out, _, code := h.run("kubeconfig", "pub")
	if code != 0 || !strings.Contains(out, "# admin") {
		t.Fatalf("public: exit %d, stdout %q", code, out)
	}
	out, _, code = h.run("kubeconfig", "pub", "--via-api")
	if code != 0 || !strings.Contains(out, "# proxy") {
		t.Fatalf("public --via-api: exit %d, stdout %q", code, out)
	}

	path := filepath.Join(t.TempDir(), "kc.yaml")
	_, errOut, code := h.run("kubeconfig", "priv", "-f", path)
	if code != 0 || !strings.Contains(errOut, "tok-1") {
		t.Fatalf("private: exit %d, stderr %q", code, errOut)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "# proxy") {
		t.Errorf("file = %q", b)
	}
	requirePrivate(t, path)
}

func TestNodePoolScaleFixedPoolMovesRange(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 2, 2, 2)
	h.api.addPool(c, "burst", 1, 2, 5)

	if _, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--nodes", "4"); code != 0 {
		t.Fatalf("fixed: exit %d: %s", code, errOut)
	}
	if fixed := mustPool(t, h, c.Id, "default"); fixed.MinNodes != 4 || fixed.DesiredNodes != 4 || fixed.MaxNodes != 4 {
		t.Errorf("fixed pool = %d/%d/%d, want 4/4/4", fixed.MinNodes, fixed.DesiredNodes, fixed.MaxNodes)
	}
	if _, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web", "--nodes", "3"); code != 0 {
		t.Fatalf("autoscaling: exit %d: %s", code, errOut)
	}
	if auto := mustPool(t, h, c.Id, "burst"); auto.MinNodes != 1 || auto.DesiredNodes != 3 || auto.MaxNodes != 5 {
		t.Errorf("autoscaling pool = %d/%d/%d, want 1/3/5", auto.MinNodes, auto.DesiredNodes, auto.MaxNodes)
	}
	if _, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web"); code == 0 || !strings.Contains(errOut, "min-nodes") {
		t.Fatalf("no count: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("nodepools", "list"); code == 0 || !strings.Contains(errOut, "cluster") {
		t.Fatalf("no --cluster: exit %d, stderr %q", code, errOut)
	}
}

func TestParseTaint(t *testing.T) {
	for in, want := range map[string]string{
		"dedicated=gpu:NoSchedule":   "dedicated=gpu:NoSchedule",
		"example.com/spot:NoExecute": "example.com/spot:NoExecute",
		"k=a:b:PreferNoSchedule":     "k=a:b:PreferNoSchedule",
		"example.com/x=y:NoSchedule": "example.com/x=y:NoSchedule",
		"empty=:NoSchedule":          "empty=:NoSchedule",
	} {
		got, err := parseTaint(in)
		if err != nil || formatTaint(got) != want {
			t.Errorf("parseTaint(%q) = %q, %v", in, formatTaint(got), err)
		}
	}
	for _, in := range []string{"novalue", "k=v:Sometimes", ":NoSchedule"} {
		if _, err := parseTaint(in); err == nil {
			t.Errorf("parseTaint(%q) accepted", in)
		}
	}
}

func TestOutputFormatValidated(t *testing.T) {
	h := newHarness(t).signedIn()
	if _, errOut, code := h.run("regions", "-o", "xml"); code == 0 || !strings.Contains(errOut, "--output") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestAuthStatusWithOrgID(t *testing.T) {
	h := newHarness(t).signedIn()
	h.env["NORKEEL_ORGANIZATION_ID"] = h.api.org.Id.String()
	out, errOut, code := h.run("auth", "status")
	if code != 0 || !strings.Contains(out, "Acme (acme") || strings.Contains(out, testToken) ||
		!strings.Contains(out, maskedTestToken+" from ") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	out, _, code = h.run("auth", "status", "-o", "json")
	var st map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil || st["organization"] == nil {
		t.Fatalf("json status: exit %d, %q", code, out)
	}
}

func TestSavedTokenStaysWithItsEndpoint(t *testing.T) {
	h := newHarness(t)
	h.stdin = testToken + "\n"
	if _, errOut, code := h.run("auth", "login", "--with-token"); code != 0 {
		t.Fatalf("login: exit %d: %s", code, errOut)
	}
	// Another endpoint must not receive the saved token.
	other := newFakeAPI(t)
	h.env["NORKEEL_ENDPOINT"] = other.srv.URL
	_, errOut, code := h.run("clusters", "list")
	if code == 0 || !strings.Contains(errOut, "the saved token is for "+h.api.srv.URL) {
		t.Fatalf("other endpoint: exit %d, stderr %q", code, errOut)
	}
	if other.requestCount() != 0 {
		t.Errorf("requests reached the other endpoint")
	}
}

func TestVersionReached(t *testing.T) {
	for _, c := range []struct {
		observed, target string
		want             bool
	}{
		{"v1.34.2", "1.34", true}, {"1.34.2", "1.34.2", true}, {"v1.33.9", "1.34", false},
		{"v1.340.0", "1.34", false}, {"", "1.34", false}, {"1.34", "1.34", true},
		{"v1.34.0", "1.34.0", true}, {"v1.34.1", "1.34.2", false}, {"v", "1.34", false},
	} {
		if got := versionReached(c.observed, c.target); got != c.want {
			t.Errorf("versionReached(%q, %q) = %v", c.observed, c.target, got)
		}
	}
}

func TestEmptyListIsJSONArray(t *testing.T) {
	h := newHarness(t).signedIn()
	out, errOut, code := h.run("clusters", "list", "-o", "json")
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestNonJSONSuccessIsAnErrorNotAPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>a web app</html>")
	}))
	defer srv.Close()
	h := newHarness(t).signedIn()
	h.env["NORKEEL_ENDPOINT"] = srv.URL
	_, errOut, code := h.run("orgs", "list")
	if code == 0 || !strings.Contains(errOut, "without a JSON body") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestUpgradeWaitBareMinorWaitsForTheChange(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	old := "v1.33.2"
	c.ObservedKubernetesVersion = &old
	var errOut bytes.Buffer
	a := &app{errOut: &errOut, pollInterval: time.Millisecond}
	cl, err := apiclient.New(h.api.srv.URL, testToken, "test")
	if err != nil {
		t.Fatal(err)
	}
	// A patch upgrade asked for as "1.33" has not happened while the cluster
	// still runs the old patch, so the wait must not report it done.
	_, err = a.waitCluster(t.Context(), target{cl, h.api.org.Id, *c}, 50*time.Millisecond, "1.33")
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("err = %v", err)
	}
}

func TestConfirmGivesUpOnInterrupt(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	var errOut bytes.Buffer
	a := &app{in: pr, errOut: &errOut, isTerminal: func() bool { return true }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.confirm(ctx, false, "cluster", "web"); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitTimeoutMustBePositive(t *testing.T) {
	h := newHarness(t).signedIn()
	_, errOut, code := h.run("clusters", "create", "api", "--region", "hel1", "--version", "1.33", "--wait", "--timeout", "0s")
	if requests := h.api.requestCount(); code == 0 || !strings.Contains(errOut, "--timeout must be positive") || requests != 0 {
		t.Fatalf("exit %d, stderr %q, %d requests made", code, errOut, requests)
	}
}

func TestMaskTokenShowsLittleOfShortTokens(t *testing.T) {
	for tok, want := range map[string]string{
		"short":                                 "****",
		"norkeel_abcdefgh":                      "****",
		strings.Repeat("x", 80):                 "****",
		"norkeel_" + strings.Repeat("ab12", 16): "norkeel_ab12ab12…",
		"aether_" + strings.Repeat("0f", 32):    "aether_0f0f0f0f…",
		// Not the minted form: a secret before the first underscore, or
		// non-hex after it (a JWT's base64url can hold "_").
		strings.Repeat("s", 40) + "_" + strings.Repeat("ab", 20):             "****",
		"eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0_" + strings.Repeat("Zz-9", 10): "****",
		"norkeel_" + strings.Repeat("é", 32):                                 "****",
	} {
		if got := maskToken(tok); got != want {
			t.Errorf("maskToken(%q) = %q, want %q", tok, got, want)
		}
	}
}

func TestSuspendedPool(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	p := h.api.addPool(c, "default", 1, 1, 1)
	now := time.Now().UTC()
	p.SuspendedAt = &now

	// scale refuses up front, as the API would with 409 pool_suspended.
	_, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--nodes", "2")
	pool := mustPool(t, h, c.Id, "default")
	if code == 0 || !strings.Contains(errOut, "suspended for an unpaid invoice") || pool.DesiredNodes != 1 {
		t.Fatalf("scale: exit %d, stderr %q, desired %d", code, errOut, pool.DesiredNodes)
	}

	// A pool suspended while a --wait runs ends the wait at once.
	var errBuf bytes.Buffer
	a := &app{errOut: &errBuf, pollInterval: time.Millisecond}
	cl, err := apiclient.New(h.api.srv.URL, testToken, "test")
	if err != nil {
		t.Fatal(err)
	}
	cluster, _ := h.api.cluster(c.Id)
	_, err = a.waitPool(t.Context(), poolRef{target{cl, h.api.org.Id, cluster}, pool}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "suspended for an unpaid invoice") {
		t.Fatalf("waitPool err = %v", err)
	}
}

func TestParseCIDRUnmapsIPv4MappedForms(t *testing.T) {
	for in, want := range map[string]string{
		"::ffff:10.0.0.1":     "10.0.0.1/32",
		"::ffff:10.0.0.1/128": "10.0.0.1/32",
		"::ffff:10.0.0.0/120": "10.0.0.0/24",
		"2001:db8::1":         "2001:db8::1/128",
	} {
		if got, err := parseCIDR(in); err != nil || got != want {
			t.Errorf("parseCIDR(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	got, err := normalizeCIDRs([]string{"::ffff:10.0.0.1", "10.0.0.1/32"})
	if err != nil || len(got) != 1 {
		t.Errorf("normalizeCIDRs = %v, %v; want one entry", got, err)
	}
}

func TestNetworkSetSameEntriesIsNoChange(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.1/24", "203.0.113.7/32"}
	_, errOut, code := h.run("network", "set", "web", "203.0.113.7", "10.0.0.0/24")
	if code != 0 || !strings.Contains(errOut, "No change.") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	path := "/clusters/" + c.Id.String() + "/network"
	if b := h.api.body("PUT", path); b != nil {
		t.Errorf("an unchanged allowlist was sent to the API: %s", b)
	}
	// Broad networks already stored are not warned about again.
	h.api.networks[c.Id].AuthorizedCidrs = []string{"128.0.0.0/1", "10.0.0.0/8", "2000::/3"}
	if _, errOut, code := h.run("network", "set", "web", "2000::/3", "10.0.0.0/8", "128.1.2.3/1"); code != 0 || errOut != "No change.\n" {
		t.Errorf("reordered broad set: exit %d, stderr %q", code, errOut)
	}
	// A set that writes, adding only a narrow network, still warns about
	// none of the broad ones it keeps.
	if _, errOut, code := h.run("network", "set", "web", "2000::/3", "10.0.0.0/8", "128.0.0.0/1", "192.0.2.0/24"); code != 0 || errOut != "" {
		t.Errorf("set adding a narrow network: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; len(got) != 4 {
		t.Errorf("after set: %v", got)
	}

	// A stored list holding one network twice is not the list set sends:
	// set writes it once.
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/24", "10.0.0.1/24"}
	if _, errOut, code := h.run("network", "set", "web", "10.0.0.0/24"); code != 0 || strings.Contains(errOut, "No change.") {
		t.Fatalf("set over duplicates: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"10.0.0.0/24"}) {
		t.Errorf("after set over duplicates: %v", got)
	}
}

// A stored IPv4-mapped entry matches no client, so it is not the IPv4 network
// it spells: set and allow of the IPv4 form must still write, and remove of
// either spelling drops it.
func TestStoredMappedEntryIsNotItsIPv4Form(t *testing.T) {
	for _, args := range [][]string{
		{"network", "set", "web", "10.0.0.1"},
		{"network", "allow", "web", "10.0.0.1"},
	} {
		h := newHarness(t).signedIn()
		c := h.api.addCluster("web", false)
		h.api.networks[c.Id].AuthorizedCidrs = []string{"::ffff:10.0.0.1/128"}
		_, errOut, code := h.run(args...)
		if code != 0 || strings.Contains(errOut, "No change.") {
			t.Fatalf("%v: exit %d, stderr %q", args, code, errOut)
		}
		if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Contains(got, "10.0.0.1/32") {
			t.Errorf("%v: stored %v, want 10.0.0.1/32 in it", args, got)
		}
	}
	// Removing the IPv4 spelling drops the dead mapped entry too; removing
	// the mapped spelling drops only that entry, never the working one.
	for spelling, want := range map[string][]string{
		"10.0.0.1":            {"192.0.2.0/24"},
		"::ffff:10.0.0.1":     {"10.0.0.1/32", "192.0.2.0/24"},
		"::ffff:10.0.0.1/128": {"10.0.0.1/32", "192.0.2.0/24"},
	} {
		h := newHarness(t).signedIn()
		c := h.api.addCluster("web", false)
		h.api.networks[c.Id].AuthorizedCidrs = []string{"::ffff:10.0.0.1/128", "10.0.0.1/32", "192.0.2.0/24"}
		if _, errOut, code := h.run("network", "remove", "web", spelling); code != 0 {
			t.Fatalf("remove %s: exit %d, stderr %q", spelling, code, errOut)
		}
		if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, want) {
			t.Errorf("remove %s: stored %v, want %v", spelling, got, want)
		}
	}
}

// A mapped prefix of /96 or shorter is no IPv4 network (as IPv6, /2 and
// shorter even admit real IPv6 clients), so it is refused.
func TestShortMappedPrefixIsRefused(t *testing.T) {
	for _, in := range []string{"::ffff:203.0.113.0/24", "::ffff:0:0/80", "::ffff:203.0.113.7/96"} {
		if got, err := parseCIDR(in); err == nil || !strings.Contains(err.Error(), "give the IPv4 network") {
			t.Errorf("parseCIDR(%q) = %q, %v; want a refusal", in, got, err)
		}
	}
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	if _, errOut, code := h.run("network", "allow", "web", "::ffff:203.0.113.7/96"); code == 0 || len(h.api.network(c.Id).AuthorizedCidrs) != 0 {
		t.Fatalf("exit %d, stderr %q, stored %v", code, errOut, h.api.network(c.Id).AuthorizedCidrs)
	}
}

// A mapped prefix of /0 to /2 is a real IPv6 network: the refusal must not
// say it matches no client, and must never suggest 0.0.0.0/0. Up to /7 it
// suggests no IPv4 network at all, since every one would be broader than /8.
func TestVeryShortMappedPrefixRefusal(t *testing.T) {
	for in, net := range map[string]string{
		"::ffff:203.0.113.7/0": "::/0",
		"::ffff:203.0.113.7/1": "::/1",
		"::ffff:203.0.113.7/2": "::/2",
		"::ffff:203.0.113.7/7": "::/7",
	} {
		_, err := parseCIDR(in)
		if err == nil {
			t.Fatalf("parseCIDR(%q) accepted", in)
		}
		msg := err.Error()
		if !strings.Contains(msg, "the network "+net) || strings.Contains(msg, "matches no client") || strings.Contains(msg, "0.0.0.0/") || strings.Contains(msg, "such as") {
			t.Errorf("parseCIDR(%q) error %q", in, msg)
		}
	}
	if _, err := parseCIDR("::ffff:203.0.113.9/24"); err == nil || !strings.Contains(err.Error(), "such as 203.0.113.0/24") {
		t.Errorf("/24 error = %v", err)
	}
}

func TestBroadIPv4NetworkWarns(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	_, errOut, code := h.run("network", "allow", "web", "::ffff:203.0.113.7/97", "10.0.0.0/8")
	if code != 0 || !strings.Contains(errOut, "Warning: 128.0.0.0/1 admits 1/2 of all IPv4 addresses.") || strings.Contains(errOut, "10.0.0.0/8 admits") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Contains(got, "128.0.0.0/1") {
		t.Errorf("stored %v", got)
	}
	if _, errOut, code := h.run("network", "set", "web", "0.0.0.0/0", "--allow-any"); code != 0 || strings.Contains(errOut, "Warning:") {
		t.Errorf("set 0.0.0.0/0: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"0.0.0.0/0"}) {
		t.Errorf("after set: stored %v", got)
	}
}

// 0.0.0.0/0 and ::/0 open the API to a whole address family, like an empty
// list, so allow and set refuse them without --allow-any and send nothing.
func TestSlashZeroNeedsAllowAny(t *testing.T) {
	for _, args := range [][]string{
		{"network", "allow", "web", "0.0.0.0/0"},
		{"network", "allow", "web", "192.0.2.0/24", "::/0"},
		{"network", "set", "web", "10.0.0.0/8", "0.0.0.0/0"},
	} {
		h := newHarness(t).signedIn()
		c := h.api.addCluster("web", false)
		h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
		_, errOut, code := h.run(args...)
		if code == 0 || strings.Contains(errOut, "Warning:") || !strings.Contains(errOut, "--allow-any") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
		if b := h.api.body("PUT", "/clusters/"+c.Id.String()+"/network"); b != nil {
			t.Errorf("%v: sent %s", args, b)
		}
	}
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
	if _, errOut, code := h.run("network", "allow", "web", "::/0", "--allow-any"); code != 0 {
		t.Fatalf("allow ::/0 --allow-any: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"10.0.0.0/8", "::/0"}) {
		t.Errorf("stored %v", got)
	}
	// A /0 already stored opens nothing new, so keeping it needs no flag.
	if _, errOut, code := h.run("network", "set", "web", "::/0", "192.0.2.0/24"); code != 0 {
		t.Errorf("set keeping ::/0: exit %d, stderr %q", code, errOut)
	}
	// An empty list already admits every address, so a /0 only narrows it.
	h = newHarness(t).signedIn()
	c = h.api.addCluster("web", false)
	if _, errOut, code := h.run("network", "allow", "web", "0.0.0.0/0"); code != 0 {
		t.Fatalf("allow 0.0.0.0/0 on an open cluster: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"0.0.0.0/0"}) {
		t.Errorf("open cluster: stored %v", got)
	}
}

func TestBroadIPv6NetworkWarns(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	_, errOut, code := h.run("network", "allow", "web", "2000::/3", "2001:db8::/16", "2001:db8::/32")
	if code != 0 || !strings.Contains(errOut, "Warning: 2000::/3 admits 1/8 of all IPv6 addresses.") || strings.Contains(errOut, "/16 admits") || strings.Contains(errOut, "/32 admits") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

// An entry the API stored that does not parse can be removed by the name show
// lists; an unparsable argument that names no entry is still an error.
func TestRemoveUnparsableStoredEntry(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8", "office-vpn", "192.0.2.0/24"}
	if _, errOut, code := h.run("network", "remove", "web", "office-vpn", "192.0.2.0/24"); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"10.0.0.0/8"}) {
		t.Errorf("stored %v", got)
	}
	path := "/clusters/" + c.Id.String() + "/network"
	before := h.api.body("PUT", path)
	_, errOut, code := h.run("network", "remove", "web", "not-there")
	if code == 0 || !strings.Contains(errOut, `"not-there" is neither a CIDR, an IP address nor an entry`) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if b := h.api.body("PUT", path); string(b) != string(before) {
		t.Errorf("a refused remove sent %s", b)
	}

	// Mixed with arguments that parse, a missing entry still fails the whole
	// command. Stored entries compare trimmed, and every copy goes.
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8", " office-vpn ", "legacy", "legacy"}
	if _, errOut, code := h.run("network", "remove", "web", "office-vpn", "missing", "10.0.0.0/8"); code == 0 || !strings.Contains(errOut, `"missing" is neither a CIDR`) {
		t.Fatalf("mixed: exit %d, stderr %q", code, errOut)
	}
	if b := h.api.body("PUT", path); string(b) != string(before) {
		t.Errorf("a refused mixed remove sent %s", b)
	}
	if _, errOut, code := h.run("network", "remove", "web", "office-vpn", "legacy"); code != 0 {
		t.Fatalf("trimmed and duplicates: exit %d, stderr %q", code, errOut)
	}
	if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"10.0.0.0/8"}) {
		t.Errorf("after trimmed and duplicates: %v", got)
	}
}

// remove of an IPv4 network in 0.0.0.0/8, which allow refuses, still drops a
// stored mapped entry that unmaps to it, as for any other network.
func TestRemoveThisNetworkDropsStoredMapped(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	for _, tc := range []struct {
		stored []string
		remove string
	}{
		{[]string{"::ffff:0.0.0.0", "0.0.0.0/32", "192.0.2.0/24"}, "0.0.0.0"},
		{[]string{"::ffff:0.1.2.0/120", "0.1.2.0/24", "192.0.2.0/24"}, "0.1.2.0/24"},
	} {
		h.api.networks[c.Id].AuthorizedCidrs = slices.Clone(tc.stored)
		if _, errOut, code := h.run("network", "remove", "web", tc.remove); code != 0 {
			t.Fatalf("remove %s from %v: exit %d: %s", tc.remove, tc.stored, code, errOut)
		}
		if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, []string{"192.0.2.0/24"}) {
			t.Errorf("remove %s from %v: stored %v", tc.remove, tc.stored, got)
		}
	}
}

// A refusal never suggests a network in 0.0.0.0/8, which matches no client.
func TestMappedRefusalNeverSuggestsThisNetwork(t *testing.T) {
	for _, in := range []string{"::ffff:0:0/96", "::ffff:0.1.2.3/8", "::ffff:0.1.2.3/24", "::ffff:0.1.2.3/64"} {
		_, err := parseCIDR(in)
		if err == nil || strings.Contains(err.Error(), "such as") {
			t.Errorf("parseCIDR(%q) err = %v; want a refusal without a suggestion", in, err)
		}
	}
	if _, err := parseCIDR("::ffff:1.2.3.4/24"); err == nil || !strings.HasSuffix(err.Error(), "such as 1.2.3.0/24") {
		t.Errorf("1.2.3.4/24 err = %v", err)
	}
}

// The unspecified address as a single host matches no client: it is refused
// with a hint about /0 and --allow-any.
func TestUnspecifiedHostIsRefused(t *testing.T) {
	for in, hint := range map[string]string{
		"0.0.0.0":         "give 0.0.0.0/0 with --allow-any",
		"0.0.0.0/32":      "give 0.0.0.0/0 with --allow-any",
		"::ffff:0.0.0.0":  "give 0.0.0.0/0 with --allow-any",
		"::":              "give ::/0 with --allow-any",
		"::0":             "give ::/0 with --allow-any",
		"0:0:0:0:0:0:0:0": "give ::/0 with --allow-any",
		" ::/128 ":        "give ::/0 with --allow-any",
	} {
		if _, err := parseCIDR(in); err == nil || !strings.Contains(err.Error(), "unspecified address") || !strings.Contains(err.Error(), hint) {
			t.Errorf("parseCIDR(%q) err = %v", in, err)
		}
	}
	if got, err := parseCIDR("0.0.0.0/0"); err != nil || got != "0.0.0.0/0" {
		t.Errorf("0.0.0.0/0 = %q, %v", got, err)
	}
}

// The broad-network warning comes only once the cluster is found and the /0
// guard has passed, and only for networks the change adds.
func TestBroadWarningOnlyForAcceptedAdditions(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	if _, errOut, code := h.run("network", "allow", "nosuch", "128.0.0.0/1"); code == 0 || strings.Contains(errOut, "Warning:") {
		t.Errorf("unknown cluster: exit %d, stderr %q", code, errOut)
	}
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
	if _, errOut, code := h.run("network", "allow", "web", "128.0.0.0/1", "0.0.0.0/0"); code == 0 || strings.Contains(errOut, "Warning:") {
		t.Errorf("refused /0: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("network", "allow", "web", "128.0.0.0/1"); code != 0 || !strings.Contains(errOut, "Warning: 128.0.0.0/1") {
		t.Fatalf("allow: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("network", "allow", "web", "192.0.2.0/24"); code != 0 || strings.Contains(errOut, "Warning:") {
		t.Errorf("an entry already stored warned again: exit %d, stderr %q", code, errOut)
	}
}

// Any network inside 0.0.0.0/8 matches no client and is refused as input.
func TestThisNetworkInputIsRefused(t *testing.T) {
	for _, in := range []string{"0.1.2.3", "0.255.255.255", "0.0.0.0/8", "0.0.0.0/9", "0.1.0.0/16", "::ffff:0.1.2.3", "::ffff:0.255.0.0/112"} {
		if _, err := parseCIDR(in); err == nil || !strings.Contains(err.Error(), "lies in 0.0.0.0/8") {
			t.Errorf("parseCIDR(%q) err = %v", in, err)
		}
	}
	for _, in := range []string{"0.0.0.0/7", "1.0.0.0", "1.2.3.4"} {
		if _, err := parseCIDR(in); err != nil {
			t.Errorf("parseCIDR(%q) err = %v", in, err)
		}
	}
}

// Networks that together cover a whole family open the API as a /0 does, so
// they need --allow-any too; a cluster already covered needs no flag.
func TestCoveringHalvesNeedAllowAny(t *testing.T) {
	for _, args := range [][]string{
		{"network", "allow", "web", "0.0.0.0/1", "128.0.0.0/1"},
		{"network", "allow", "web", "::/1", "8000::/1"},
		{"network", "set", "web", "0.0.0.0/2", "64.0.0.0/2", "128.0.0.0/1"},
	} {
		h := newHarness(t).signedIn()
		c := h.api.addCluster("web", false)
		h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
		_, errOut, code := h.run(args...)
		if code == 0 || !strings.Contains(errOut, "together cover every") || strings.Contains(errOut, "Warning:") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
		if b := h.api.body("PUT", "/clusters/"+c.Id.String()+"/network"); b != nil {
			t.Errorf("%v: sent %s", args, b)
		}
		if _, errOut, code := h.run(append(args, "--allow-any")...); code != 0 {
			t.Errorf("%v --allow-any: exit %d, stderr %q", args, code, errOut)
		}
	}
	// One half short of the whole family is only warned about.
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
	if _, errOut, code := h.run("network", "allow", "web", "0.0.0.0/1", "128.0.0.0/2"); code != 0 {
		t.Errorf("partial cover: exit %d, stderr %q", code, errOut)
	}
	// Already covered: adding a further half opens nothing new.
	if _, errOut, code := h.run("network", "allow", "web", "192.0.0.0/2", "--allow-any"); code != 0 {
		t.Fatalf("cover with flag: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("network", "allow", "web", "203.0.113.0/24"); code != 0 {
		t.Errorf("already covered: exit %d, stderr %q", code, errOut)
	}
}

func TestCovers(t *testing.T) {
	ps := func(ss ...string) []netip.Prefix {
		var out []netip.Prefix
		for _, s := range ss {
			out = append(out, netip.MustParsePrefix(s))
		}
		return out
	}
	for _, tc := range []struct {
		in   []netip.Prefix
		want bool
	}{
		{ps("0.0.0.0/0"), true},
		{ps("0.0.0.0/1", "128.0.0.0/1"), true},
		{ps("0.0.0.0/1", "128.0.0.0/2", "192.0.0.0/3", "224.0.0.0/3"), true},
		{ps("0.0.0.0/1", "128.0.0.0/2", "192.0.0.0/3"), false},
		{ps("0.0.0.0/1", "::/1", "8000::/1"), false},
		{ps("0.0.0.0/1", "0.0.0.0/2", "128.0.0.0/1", "128.0.0.0/1"), true},
		{ps("10.0.0.0/8"), false},
	} {
		if got := covers(tc.in, allIPv4); got != tc.want {
			t.Errorf("covers(%v, 0.0.0.0/0) = %v", tc.in, got)
		}
	}
	if !covers(ps("::/1", "8000::/1"), allIPv6) || covers(ps("::/1", "8000::/2"), allIPv6) {
		t.Error("IPv6 halves")
	}
}

// ::a.b.c.d (IPv4-compatible) is stored as an IPv6 address no client uses:
// it is refused with the IPv4 form as the hint. :: and ::1 are not of it.
func TestIPv4CompatibleIsRefused(t *testing.T) {
	for in, hint := range map[string]string{
		"::10.0.0.1":     "such as 10.0.0.1/32",
		"::10.0.0.0/120": "such as 10.0.0.0/24",
		"::0.1.2.3":      "",
		// The hint is never broader than /8 nor in 0.0.0.0/8.
		"::10.0.0.0/100":     "",
		"::/96":              "",
		"::0.1.0.0/112":      "",
		"::203.0.113.0/104":  "such as 203.0.0.0/8",
		"::203.0.113.77/128": "such as 203.0.113.77/32",
	} {
		_, err := parseCIDR(in)
		if err == nil || !strings.Contains(err.Error(), "IPv4-compatible") || hint != "" && !strings.HasSuffix(err.Error(), hint) || hint == "" && strings.Contains(err.Error(), "such as") {
			t.Errorf("parseCIDR(%q) err = %v", in, err)
		}
	}
	if got, err := parseCIDR("::1"); err != nil || got != "::1/128" {
		t.Errorf("::1 = %q, %v", got, err)
	}
	if got, err := parseCIDR("::/95"); err != nil || got != "::/95" {
		t.Errorf("::/95 = %q, %v", got, err)
	}
	// A single IPv4-compatible address and a range of them are named apart.
	if _, err := parseCIDR("::10.0.0.1"); err == nil || !strings.Contains(err.Error(), "is an IPv4-compatible IPv6 address") {
		t.Errorf("::10.0.0.1 err = %v", err)
	}
	if _, err := parseCIDR("::10.0.0.0/120"); err == nil || !strings.Contains(err.Error(), "lies in ::/96, the IPv4-compatible range") {
		t.Errorf("::10.0.0.0/120 err = %v", err)
	}
}

// A set that covers every IPv4 address but 0.0.0.0/8, which allow refuses as
// matching no client, opens the API as 0.0.0.0/0 does.
func TestCoverAllButThisNetworkNeedsAllowAny(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
	args := []string{"network", "set", "web", "1.0.0.0/8", "2.0.0.0/7", "4.0.0.0/6", "8.0.0.0/5", "16.0.0.0/4", "32.0.0.0/3", "64.0.0.0/2", "128.0.0.0/1"}
	if _, errOut, code := h.run(args...); code == 0 || !strings.Contains(errOut, "together cover every IPv4") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run(append(args, "--allow-any")...); code != 0 {
		t.Errorf("--allow-any: exit %d, stderr %q", code, errOut)
	}
}

// A change that opens both families names both; --allow-any for one family
// still warns about broad networks of the other.
func TestOpensBothFamiliesAndWarnsOtherFamily(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.0/8"}
	if _, errOut, code := h.run("network", "set", "web", "0.0.0.0/0", "::/0"); code == 0 || !strings.Contains(errOut, "every IPv4 address") || !strings.Contains(errOut, "every IPv6 address") {
		t.Errorf("both families: exit %d, stderr %q", code, errOut)
	}
	_, errOut, code := h.run("network", "set", "web", "0.0.0.0/1", "128.0.0.0/1", "2000::/3", "--allow-any")
	if code != 0 || !strings.Contains(errOut, "Warning: 2000::/3") || strings.Contains(errOut, "Warning: 0.0.0.0/1") || strings.Contains(errOut, "Warning: 128.0.0.0/1") {
		t.Errorf("other family: exit %d, stderr %q", code, errOut)
	}
}

// Every sibling prefix on the way down to ::/96 together covers all of IPv6
// that a client connects from, as parseCIDR refuses ::/96 itself: such a
// change needs --allow-any.
func TestIPv6CoverAllButIPv4CompatibleNeedsAllowAny(t *testing.T) {
	var next []string
	for b := 1; b <= 96; b++ {
		var a [16]byte
		a[(b-1)/8] = 0x80 >> ((b - 1) % 8)
		next = append(next, netip.PrefixFrom(netip.AddrFrom16(a), b).String())
	}
	cur := []string{"10.0.0.0/8"}
	if why := opensToAll(cur, next); !strings.Contains(why, "every IPv6 address") {
		t.Errorf("opensToAll = %q", why)
	}
	if why := opensToAll(cur, next[1:]); why != "" {
		t.Errorf("without ::/1's sibling: opensToAll = %q", why)
	}
}

// Stored entries the API's validation rejects (a bare address, padding) are
// written back in masked form: set repairs them even when the networks are
// the same, and allow and remove carry the repaired form.
func TestLegacyStoredEntriesAreRepaired(t *testing.T) {
	const bare, padded = `rewrote the stored entry "192.0.2.1" as 192.0.2.1/32`, `rewrote the stored entry " 10.0.0.0/8 " as 10.0.0.0/8`
	for _, tc := range []struct {
		args  []string
		want  []string
		notes []string // a removed entry is not noted as rewritten
	}{
		{[]string{"network", "set", "web", "192.0.2.1", "10.0.0.0/8"}, []string{"192.0.2.1/32", "10.0.0.0/8"}, []string{bare, padded}},
		{[]string{"network", "allow", "web", "203.0.113.0/24"}, []string{"192.0.2.1/32", "10.0.0.0/8", "203.0.113.0/24"}, []string{bare, padded}},
		{[]string{"network", "allow", "web", "192.0.2.1"}, []string{"192.0.2.1/32", "10.0.0.0/8"}, []string{bare, padded}},
		{[]string{"network", "remove", "web", "192.0.2.1"}, []string{"10.0.0.0/8"}, []string{padded}},
		{[]string{"network", "remove", "web", "10.0.0.0/8"}, []string{"192.0.2.1/32"}, []string{bare}},
	} {
		h := newHarness(t).signedIn()
		c := h.api.addCluster("web", false)
		h.api.networks[c.Id].AuthorizedCidrs = []string{"192.0.2.1", " 10.0.0.0/8 "}
		_, errOut, code := h.run(tc.args...)
		if code != 0 || strings.Contains(errOut, "No change.") {
			t.Errorf("%v: exit %d, stderr %q", tc.args, code, errOut)
			continue
		}
		if got := h.api.network(c.Id).AuthorizedCidrs; !slices.Equal(got, tc.want) {
			t.Errorf("%v: stored %v, want %v", tc.args, got, tc.want)
		}
		if n := strings.Count(errOut, "rewrote"); n != len(tc.notes) || slices.ContainsFunc(tc.notes, func(note string) bool { return !strings.Contains(errOut, note) }) {
			t.Errorf("%v: stderr %q, want the notes %q", tc.args, errOut, tc.notes)
		}
	}
	// A list the API accepts as stored is still no change.
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.networks[c.Id].AuthorizedCidrs = []string{"10.0.0.1/8"}
	if _, errOut, code := h.run("network", "set", "web", "10.0.0.0/8"); code != 0 || !strings.Contains(errOut, "No change.") {
		t.Errorf("valid list: exit %d, stderr %q", code, errOut)
	}
}

// A list that also keeps an entry no repair fixes is refused by the API on
// any write, so an edit that changes no network sends nothing, as before.
func TestNoRepairOnlyWriteWithUnrepairableEntry(t *testing.T) {
	for _, args := range [][]string{
		{"network", "allow", "web", "192.0.2.1"},
		{"network", "remove", "web", "203.0.113.0/24"},
	} {
		h := newHarness(t).signedIn()
		c := h.api.addCluster("web", false)
		h.api.networks[c.Id].AuthorizedCidrs = []string{"192.0.2.1", "office-vpn", "192.0.2.1"}
		_, errOut, code := h.run(args...)
		if code != 0 || !strings.Contains(errOut, "No change.") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
		if b := h.api.body("PUT", "/clusters/"+c.Id.String()+"/network"); b != nil {
			t.Errorf("%v: sent %s", args, b)
		}
	}
}

// A zone holding a slash is a CIDR with a zone: it is refused, not read as a
// single host, and a stored one is not "repaired" into one.
func TestZonedCIDRIsNoNetwork(t *testing.T) {
	if got, err := parseCIDR("2001:db8::%x/32"); err == nil {
		t.Errorf("parseCIDR = %q, want an error", got)
	}
	if out, repaired := repairStored([]string{"2001:db8::%x/32"}); len(repaired) != 0 || !slices.Equal(out, []string{"2001:db8::%x/32"}) {
		t.Errorf("repairStored = %v, %v", out, repaired)
	}
}
