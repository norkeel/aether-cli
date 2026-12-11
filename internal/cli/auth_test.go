package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/norkeel/aether-cli/internal/config"
)

func (h *harness) saved() config.File {
	h.t.Helper()
	f, err := config.Load(h.env["NORKEEL_CONFIG"])
	if err != nil {
		h.t.Fatal(err)
	}
	return f
}

func (h *harness) login(extra ...string) (string, string, int) {
	h.stdin = testToken + "\n"
	return h.run(append([]string{"auth", "login", "--with-token"}, extra...)...)
}

func TestAuthLoginPromptsOnTerminal(t *testing.T) {
	h := newHarness(t)
	h.terminal = true
	_, errOut, code := h.run("auth", "login")
	if code != 0 || !strings.Contains(errOut, "API token (from the Bridge") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if h.saved().Token != testToken {
		t.Errorf("token not saved from the prompt")
	}

	h.readSecret = func(context.Context) (string, error) { return "", errors.New("tty gone") }
	if _, errOut, code := h.run("auth", "login"); code == 0 || !strings.Contains(errOut, "tty gone") {
		t.Fatalf("prompt error: exit %d, stderr %q", code, errOut)
	}
}

func TestAuthLoginTokenInputErrors(t *testing.T) {
	for stdin, want := range map[string]string{
		"":        "no token on standard input",
		"   \n":   "the token is empty",
		"\t \r\n": "the token is empty",
	} {
		h := newHarness(t)
		h.stdin = stdin
		_, errOut, code := h.run("auth", "login", "--with-token")
		if code == 0 || !strings.Contains(errOut, want) {
			t.Errorf("stdin %q: exit %d, stderr %q, want %q", stdin, code, errOut, want)
		}
		if requests := h.api.requestCount(); requests != 0 {
			t.Errorf("stdin %q: %d requests made with no token", stdin, requests)
		}
	}
	// A token without a trailing newline is still read.
	h := newHarness(t)
	h.stdin = testToken
	if _, errOut, code := h.run("auth", "login", "--with-token"); code != 0 {
		t.Fatalf("no newline: exit %d: %s", code, errOut)
	}
}

func TestAuthLoginSeveralOrgs(t *testing.T) {
	h := newHarness(t)
	other := h.api.addOrg("globex")

	out, errOut, code := h.login()
	if code != 0 || !strings.Contains(out, "sees 2 organization(s)") || !strings.Contains(out, "norkeel orgs use <slug>") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if f := h.saved(); f.OrganizationID != "" || f.Endpoint != h.api.srv.URL {
		t.Errorf("saved %+v, want no organization and the endpoint", f)
	}

	if _, errOut, code := h.run("orgs", "use", "globex"); code != 0 {
		t.Fatalf("orgs use: exit %d: %s", code, errOut)
	}
	// Signing in again on the same endpoint keeps the chosen organization.
	out, _, code = h.login()
	if code != 0 || strings.Contains(out, "Pick one") || h.saved().OrganizationID != other.Id.String() {
		t.Fatalf("relogin: exit %d, stdout %q, saved %+v", code, out, h.saved())
	}

	if _, errOut, code := h.login("--org", "acme"); code != 0 || h.saved().OrganizationID != h.api.org.Id.String() {
		t.Fatalf("--org acme: exit %d, stderr %q, saved %+v", code, errOut, h.saved())
	}
	if _, errOut, code := h.login("--org", "nope"); code == 0 || !strings.Contains(errOut, `no organization "nope"`) {
		t.Fatalf("--org nope: exit %d, stderr %q", code, errOut)
	}
}

func TestAuthLoginNotesEnvToken(t *testing.T) {
	h := newHarness(t).signedIn()
	_, errOut, code := h.login()
	if code != 0 || !strings.Contains(errOut, "NORKEEL_API_TOKEN is set and takes precedence") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestAuthLogout(t *testing.T) {
	h := newHarness(t)
	if out, _, code := h.run("auth", "logout"); code != 0 || !strings.Contains(out, "No token is saved.") {
		t.Fatalf("nothing saved: exit %d, stdout %q", code, out)
	}

	if _, errOut, code := h.login(); code != 0 {
		t.Fatalf("login: exit %d: %s", code, errOut)
	}
	// From another endpoint the saved token is left alone.
	savedFor := h.api.srv.URL
	h.env["NORKEEL_ENDPOINT"] = "https://api.example"
	out, _, code := h.run("auth", "logout")
	if code != 0 || !strings.Contains(out, "the saved token is for "+savedFor) || h.saved().Token == "" {
		t.Fatalf("other endpoint: exit %d, stdout %q, saved %+v", code, out, h.saved())
	}

	h.env["NORKEEL_ENDPOINT"] = savedFor
	out, _, code = h.run("auth", "logout")
	if code != 0 || !strings.Contains(out, "Removed the saved token") || !strings.Contains(out, "still valid") {
		t.Fatalf("logout: exit %d, stdout %q", code, out)
	}
	if f := h.saved(); f.Token != "" || f.Endpoint != savedFor || f.OrganizationID != h.api.org.Id.String() {
		t.Errorf("after logout saved %+v, want endpoint and organization kept", f)
	}
	if _, errOut, code := h.run("clusters", "list"); code == 0 || !strings.Contains(errOut, "not signed in") {
		t.Fatalf("after logout: exit %d, stderr %q", code, errOut)
	}
}

func TestAuthStatusWithoutToken(t *testing.T) {
	h := newHarness(t)
	out, _, code := h.run("auth", "status")
	if code != 0 || !strings.Contains(out, "none (run `norkeel auth login`)") || !strings.Contains(out, h.env["NORKEEL_CONFIG"]) {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if requests := h.api.requestCount(); requests != 0 {
		t.Errorf("status without a token made %d requests", requests)
	}

	if _, errOut, code := h.login(); code != 0 {
		t.Fatalf("login: exit %d: %s", code, errOut)
	}
	h.env["NORKEEL_ENDPOINT"] = "https://api.example"
	out, _, code = h.run("auth", "status")
	if code != 0 || !strings.Contains(out, "none for this endpoint (the saved token is for "+h.api.srv.URL) {
		t.Fatalf("other endpoint: exit %d, stdout %q", code, out)
	}
}

func TestAuthStatusFromSettingsFile(t *testing.T) {
	h := newHarness(t)
	if _, errOut, code := h.login(); code != 0 {
		t.Fatalf("login: exit %d: %s", code, errOut)
	}
	out, errOut, code := h.run("auth", "status")
	if code != 0 || !strings.Contains(out, "nk_test_0123… from the settings file") || strings.Contains(out, testToken) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestAuthStatusErrors(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addOrg("globex")
	// The organization cannot be picked: the status is still printed.
	out, errOut, code := h.run("auth", "status")
	if code == 0 || !strings.Contains(errOut, "several organizations") || !strings.Contains(out, "Endpoint:") {
		t.Fatalf("several orgs: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// An organization id the API does not know.
	h.env["NORKEEL_ORGANIZATION_ID"] = uuid.NewString()
	if _, errOut, code := h.run("auth", "status"); code == 0 || !strings.Contains(errOut, "no such organization") {
		t.Fatalf("unknown org: exit %d, stderr %q", code, errOut)
	}
}

func TestMaskToken(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "****",
		"short":             "****",
		"exactly12chr":      "****",
		"nk_live_abcdefghi": "nk_live_abcd…",
	} {
		if got := maskToken(in); got != want {
			t.Errorf("maskToken(%q) = %q, want %q", in, got, want)
		}
	}
}
