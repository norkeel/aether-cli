package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/norkeel/aether-cli/internal/apiclient"
	"github.com/norkeel/aether-cli/internal/client"
)

func TestExecuteVersionAndExitCodes(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Execute("1.2.3", []string{"--version"}, strings.NewReader(""), &out, &errOut); code != 0 || out.String() != "norkeel 1.2.3\n" {
		t.Fatalf("--version: exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := Execute("1.2.3", []string{"frobnicate"}, strings.NewReader(""), &out, &errOut); code != 1 || !strings.HasPrefix(errOut.String(), "Error: unknown command") {
		t.Fatalf("unknown command: exit %d, stderr %q", code, errOut.String())
	}
}

func TestHelpListsEveryCommand(t *testing.T) {
	h := newHarness(t)
	out, _, code := h.run("--help")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, c := range []string{"auth", "orgs", "regions", "versions", "clusters", "nodepools", "network", "kubeconfig"} {
		if !strings.Contains(out, "  "+c+" ") {
			t.Errorf("help misses %s:\n%s", c, out)
		}
	}
}

func TestCheck(t *testing.T) {
	if err := check((*client.ListRegionsResponse)(nil), nil, 200); err == nil || err.Error() != "no response from the API" {
		t.Errorf("nil response: %v", err)
	}
	sentinel := errors.New("dial failed")
	if err := check(nil, sentinel, 200); !errors.Is(err, sentinel) {
		t.Errorf("transport error: %v", err)
	}
	r := &client.ListRegionsResponse{HTTPResponse: &http.Response{StatusCode: 503, Header: http.Header{}}, Body: []byte("maintenance")}
	var apiErr *apiclient.Error
	if err := check(r, nil, 200); !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Message != "maintenance" {
		t.Errorf("503: %v", err)
	}
	// A value, not a pointer, is read the same way.
	if err := check(*r, nil, 503); err != nil {
		t.Errorf("value response: %v", err)
	}
}

func TestNextCursor(t *testing.T) {
	if c, err := nextCursor(nil); c != nil || err != nil {
		t.Errorf("nil: %v, %v", c, err)
	}
	empty := ""
	if c, err := nextCursor(&empty); c != nil || err != nil {
		t.Errorf("empty: %v, %v", c, err)
	}
	id := "6f1c1b7e-6c1e-4d7e-9b7e-0a1b2c3d4e5f"
	if c, err := nextCursor(&id); err != nil || c.String() != id {
		t.Errorf("uuid: %v, %v", c, err)
	}
}

func TestPaginateStopsOnError(t *testing.T) {
	calls := 0
	boom := errors.New("boom")
	next := "6f1c1b7e-6c1e-4d7e-9b7e-0a1b2c3d4e5f"
	_, err := paginate(func(*client.Cursor) ([]int, *string, error) {
		calls++
		if calls == 2 {
			return nil, nil, boom
		}
		return []int{calls}, &next, nil
	})
	if !errors.Is(err, boom) || calls != 2 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
}

// The harness gives every --wait a short --timeout, so no other test runs on
// the default: a default that is not positive would refuse every --wait
// given without --timeout, and nothing else would notice.
func TestWaitDefaultTimeout(t *testing.T) {
	if defaultWaitTimeout <= 0 {
		t.Fatalf("defaultWaitTimeout = %s: every --wait without --timeout would be refused", defaultWaitTimeout)
	}
	h := newHarness(t)
	want := "how long --wait waits (default " + defaultWaitTimeout.String() + ")"
	for _, cmd := range [][]string{
		{"clusters", "create"}, {"clusters", "upgrade"}, {"clusters", "delete"},
		{"nodepools", "create"}, {"nodepools", "scale"}, {"nodepools", "delete"},
	} {
		out, errOut, code := h.run(append(cmd, "--help")...)
		if code != 0 || !strings.Contains(squash(out), want) {
			t.Errorf("%v --help: exit %d, stdout %q, stderr %q, want %q", cmd, code, out, errOut, want)
		}
	}
}

func TestPollGivesUpAfterTimeoutEvenWhenStepErrs(t *testing.T) {
	a := &app{errOut: &bytes.Buffer{}, pollInterval: time.Millisecond}
	err := a.poll(context.Background(), "thing", 20*time.Millisecond, func(ctx context.Context) (string, bool, error) {
		<-ctx.Done()
		// A request cut by the wait's own deadline is the wait timing out.
		return "", false, ctx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "gave up waiting for thing after 20ms") {
		t.Fatalf("err = %v", err)
	}
}

func TestPollReturnsStepErrors(t *testing.T) {
	a := &app{errOut: &bytes.Buffer{}, pollInterval: time.Millisecond}
	boom := errors.New("boom")
	if err := a.poll(context.Background(), "thing", time.Minute, func(context.Context) (string, bool, error) { return "", false, boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestPollStopsWhenCancelled(t *testing.T) {
	errOut := &bytes.Buffer{}
	a := &app{errOut: errOut, pollInterval: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	err := a.poll(ctx, "thing", time.Minute, func(context.Context) (string, bool, error) {
		if n++; n == 3 {
			cancel()
		}
		return "working", false, nil
	})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), `stopped waiting for thing (last status "working"); the operation goes on in the background`) {
		t.Fatalf("err = %v", err)
	}
	if errOut.String() != "thing: working\n" {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestKubeconfigErrors(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("priv", false)

	h.api.fail["GET /api/v1/organizations/*/clusters/*/proxy-kubeconfig"] = 409
	if _, errOut, code := h.run("kubeconfig", "priv"); code == 0 || !strings.Contains(errOut, "injected failure (409 injected)") {
		t.Fatalf("API error: exit %d, stderr %q", code, errOut)
	}

	h.api.kubeconfigBody = new("")
	if _, errOut, code := h.run("kubeconfig", "priv"); code == 0 || !strings.Contains(errOut, "the API returned an empty kubeconfig for priv") {
		t.Fatalf("empty body: exit %d, stderr %q", code, errOut)
	}

	h.api.kubeconfigBody = nil
	missingDir := filepath.Join(t.TempDir(), "no", "such", "dir", "kc.yaml")
	if _, _, code := h.run("kubeconfig", "priv", "-f", missingDir); code == 0 {
		t.Fatal("saving into a missing directory succeeded")
	}
}

func TestKubeconfigPrintsToStdout(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("priv", false)
	out, errOut, code := h.run("kubeconfig", "priv")
	if code != 0 || out != "kind: Config\n# proxy\n" || !strings.Contains(errOut, "Minted token tok-1") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestKubeconfigOverwritesExistingFilePrivately(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("pub", true)
	path := filepath.Join(t.TempDir(), "kc.yaml")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := h.run("kubeconfig", "pub", "-f", path); code != 0 || strings.Contains(errOut, "Minted token") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "kind: Config\n# admin\n" {
		t.Errorf("file = %q", b)
	}
	requirePrivate(t, path)
}

func TestKubeconfigOversizeRefused(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("priv", false)
	h.api.kubeconfigBody = new(strings.Repeat("x", 1<<20+1))
	path := filepath.Join(t.TempDir(), "kc.yaml")
	if _, errOut, code := h.run("kubeconfig", "priv", "-f", path); code == 0 || !strings.Contains(errOut, "larger than 1048576 bytes") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("a truncated kubeconfig was saved")
	}
	// Exactly at the cap is accepted.
	h.api.kubeconfigBody = new(strings.Repeat("x", 1<<20))
	if _, errOut, code := h.run("kubeconfig", "priv", "-f", path); code != 0 {
		t.Fatalf("at the cap: exit %d: %s", code, errOut)
	}
}

func TestReadInterruptiblyGivesUpOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A read that returns at once still loses to a context cancelled before
	// the call. Which arm of the select wins is up to the scheduler (almost
	// always ctx.Done), so this does not pin the ctx.Err() check on the
	// result arm; it only pins the outcome.
	if _, err := readInterruptibly(ctx, func() (string, error) { return "late", nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("finished read: %v", err)
	}
	// A read that never finishes does not hold the caller.
	block := make(chan struct{})
	defer close(block)
	if _, err := readInterruptibly(ctx, func() (string, error) { <-block; return "", nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked read: %v", err)
	}
	if s, err := readInterruptibly(context.Background(), func() (string, error) { return "ok", nil }); s != "ok" || err != nil {
		t.Fatalf("plain read: %q, %v", s, err)
	}
}

func TestReadTokenGivesUpOnCancel(t *testing.T) {
	a := &app{in: strings.NewReader(testToken + "\n"), errOut: &bytes.Buffer{}, isTerminal: func() bool { return false }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.readToken(ctx, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
