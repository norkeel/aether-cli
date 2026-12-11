package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/config"
)

func TestOrgsListMarksDefault(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addOrg("globex")
	h.env["NORKEEL_ORGANIZATION_ID"] = "acme"
	out, errOut, code := h.run("orgs", "list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "DEFAULT") ||
		!strings.HasSuffix(strings.TrimSpace(lines[1]), "*") || strings.HasSuffix(strings.TrimSpace(lines[2]), "*") {
		t.Fatalf("table = %q", out)
	}

	out, _, code = h.run("orgs", "list", "-o", "yaml")
	if code != 0 || !strings.Contains(out, "slug: globex") {
		t.Fatalf("yaml: exit %d, stdout %q", code, out)
	}
}

func TestOrgsUse(t *testing.T) {
	h := newHarness(t).signedIn()
	other := h.api.addOrg("globex")
	// No saved token: the organization is saved with this endpoint.
	out, errOut, code := h.run("orgs", "use", other.Id.String())
	if code != 0 || !strings.Contains(out, "Default organization: GLOBEX (globex)") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if f := h.saved(); f.OrganizationID != other.Id.String() || f.Endpoint != h.api.srv.URL || f.Token != "" {
		t.Errorf("saved %+v", f)
	}
	// Later commands use it without --org: the list marks it as the default
	// (the columns after the id are SLUG NAME PLAN DEFAULT; PLAN is empty).
	if out, _, code := h.run("orgs", "list"); code != 0 || !slices.Equal(tableRows(out), []string{"acme Acme", "globex GLOBEX *"}) {
		t.Errorf("list after use: exit %d, stdout %q", code, out)
	}

	if _, errOut, code := h.run("orgs", "use", "nope"); code == 0 || !strings.Contains(errOut, "norkeel orgs list") {
		t.Fatalf("unknown org: exit %d, stderr %q", code, errOut)
	}
}

func TestOrgsUseRefusesOtherEndpointsToken(t *testing.T) {
	h := newHarness(t).signedIn()
	path := h.env["NORKEEL_CONFIG"]
	prod := config.File{Endpoint: "https://api.example", Token: "prod-token", OrganizationID: "prod-org"}
	if err := config.Save(path, prod); err != nil {
		t.Fatal(err)
	}
	_, errOut, code := h.run("orgs", "use", "acme")
	if code == 0 || !strings.Contains(errOut, "the saved token is for https://api.example") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if f := h.saved(); f != prod {
		t.Errorf("settings file changed: %+v", f)
	}
}

func TestOrgResolution(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	other := h.api.addOrg("globex")

	if _, errOut, code := h.run("clusters", "list"); code == 0 || !strings.Contains(errOut, "several organizations") {
		t.Fatalf("several orgs: exit %d, stderr %q", code, errOut)
	}
	if out, errOut, code := h.run("clusters", "list", "--org", "acme"); code != 0 || !strings.Contains(out, "web") {
		t.Fatalf("--org slug: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// The fake serves acme's routes only, so globex's id reaches the API and 404s.
	if _, errOut, code := h.run("clusters", "list", "--org", "globex"); code == 0 || !strings.Contains(errOut, "no such organization") {
		t.Fatalf("--org other: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("clusters", "list", "--org", other.Id.String()); code == 0 || !strings.Contains(errOut, "no such organization") {
		t.Fatalf("--org other id: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("clusters", "list", "--org", "initech"); code == 0 || !strings.Contains(errOut, `no organization "initech"`) {
		t.Fatalf("--org unknown: exit %d, stderr %q", code, errOut)
	}

	h.api.orgs = []client.Organization{}
	if _, errOut, code := h.run("clusters", "list"); code == 0 || !strings.Contains(errOut, "sees no organization") {
		t.Fatalf("no orgs: exit %d, stderr %q", code, errOut)
	}
}

func TestRegions(t *testing.T) {
	h := newHarness(t).signedIn()
	out, errOut, code := h.run("regions")
	if code != 0 || !strings.Contains(squash(out), "hel1 Helsinki FI yes\nfsn1 Falkenstein DE no") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// Regions are public: no token is needed.
	if out, errOut, code := newHarness(t).run("regions"); code != 0 || !strings.Contains(out, "Helsinki") {
		t.Fatalf("no token: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestVersionsEmptyList(t *testing.T) {
	h := newHarness(t)
	h.api.versions = []client.K8sVersionInfo{}
	out, errOut, code := h.run("versions", "-o", "json")
	if code != 0 || !strings.Contains(errOut, "No version is offered right now") || strings.TrimSpace(out) != "[]" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestListsFollowEveryPage(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.pageLimit = 2
	h.api.addOrg("b")
	h.api.addOrg("c")
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		h.api.addCluster(n, false)
	}
	out, errOut, code := h.run("clusters", "list", "--org", "acme", "-o", "json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var cs []client.Cluster
	if err := json.Unmarshal([]byte(out), &cs); err != nil || len(cs) != 5 {
		t.Fatalf("got %d clusters (%v): %s", len(cs), err, out)
	}
	if q, _ := h.api.query("/clusters"); !strings.Contains(q, "limit=100") || !strings.Contains(q, "cursor=") {
		t.Errorf("last page query = %q, want limit and cursor", q)
	}
	out, _, code = h.run("orgs", "list")
	if code != 0 || strings.Count(out, "\n") != 4 {
		t.Fatalf("orgs over 2 pages: exit %d, stdout %q", code, out)
	}
}

func TestListRejectsBadCursor(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.badCursor = true
	if _, errOut, code := h.run("orgs", "list"); code == 0 || !strings.Contains(errOut, `next_cursor that is not a UUID: "not-a-uuid"`) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestSettingsFileProblemsStopEveryCommand(t *testing.T) {
	h := newHarness(t).signedIn()
	path := h.env["NORKEEL_CONFIG"]
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := h.run("regions"); code == 0 || !strings.Contains(errOut, "is not valid JSON") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if requests := h.api.requestCount(); requests != 0 {
		t.Errorf("%d requests made with a broken settings file", requests)
	}
}

func TestCleartextEndpointRefused(t *testing.T) {
	h := newHarness(t).signedIn()
	h.env["NORKEEL_ENDPOINT"] = "http://api.example"
	if _, errOut, code := h.run("regions"); code == 0 || !strings.Contains(errOut, "cleartext") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	// The public versions endpoint takes the same path through apiClient.
	if _, errOut, code := h.run("versions"); code == 0 || !strings.Contains(errOut, "cleartext") {
		t.Fatalf("versions: exit %d, stderr %q", code, errOut)
	}
}
