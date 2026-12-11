package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/norkeel/aether-cli/internal/client"
)

// testToken has the form the API mints (norkeel_ and 64 hex characters), so
// auth status shows its display prefix as it would for a real token.
const testToken = "norkeel_0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

// fakeAPI is an in-memory Norkeel API with just enough behaviour for the
// commands: one organization, its clusters, pools and network settings.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	org      client.Organization
	clusters map[uuid.UUID]*client.Cluster
	pools    map[uuid.UUID][]*client.NodePool
	networks map[uuid.UUID]*client.ClusterNetwork
	// getsUntilGone counts GETs of a deleting cluster before it 404s.
	getsUntilGone map[uuid.UUID]int
	// bodies records each write request body by "METHOD path".
	bodies map[string][]byte
	// requests counts every request served.
	requests int
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	slug := "acme"
	f := &fakeAPI{
		t:             t,
		org:           client.Organization{Id: uuid.New(), Slug: slug, Name: "Acme"},
		clusters:      map[uuid.UUID]*client.Cluster{},
		pools:         map[uuid.UUID][]*client.NodePool{},
		networks:      map[uuid.UUID]*client.ClusterNetwork{},
		getsUntilGone: map[uuid.UUID]int{},
		bodies:        map[string][]byte{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) addCluster(name string, public bool) *client.Cluster {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &client.Cluster{Id: uuid.New(), OrgId: f.org.Id, Name: name, Region: "hel1", K8sVersion: "1.33",
		Status: client.ClusterStatusRunning, PublicEndpoint: &public, CreatedAt: time.Unix(0, 0).UTC()}
	f.clusters[c.Id] = c
	f.networks[c.Id] = &client.ClusterNetwork{ClusterId: c.Id, AuthorizedCidrs: []string{},
		ApiServerRateLimit: &client.APIServerRateLimit{Burst: 20, MaxConnectionsPerSecond: 10}}
	return c
}

func (f *fakeAPI) addPool(c *client.Cluster, name string, min, desired, max int) *client.NodePool {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := &client.NodePool{Id: uuid.New(), ClusterId: c.Id, Name: name, Vcpus: 2, MemoryGb: 4, DiskGb: 40,
		MinNodes: min, DesiredNodes: desired, MaxNodes: max, CurrentNodes: desired, Status: client.NodePoolStatusReady}
	f.pools[c.Id] = append(f.pools[c.Id], p)
	return p
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("X-Request-ID", "req-123")
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.URL.Path == "/api/v1/k8s-versions" {
		writeJSON(w, 200, client.K8sVersionList{Items: []client.K8sVersionInfo{{Version: "1.33", Patch: "1.33.4", Label: client.Stable}}})
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		apiError(w, 401, "unauthorized", "invalid token")
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodGet {
		f.bodies[r.Method+" "+r.URL.Path] = body
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	if len(parts) == 1 && parts[0] == "regions" {
		writeJSON(w, 200, map[string]any{"items": []map[string]any{{"id": "hel1", "name": "Helsinki", "location": "FI", "available": true}}})
		return
	}
	// organizations
	if len(parts) == 1 && parts[0] == "organizations" {
		writeJSON(w, 200, client.OrganizationList{Items: []client.Organization{f.org}})
		return
	}
	if len(parts) < 2 || parts[0] != "organizations" || parts[1] != f.org.Id.String() {
		apiError(w, 404, "not_found", "no such organization")
		return
	}
	parts = parts[2:]
	switch {
	case len(parts) == 0:
		writeJSON(w, 200, f.org)
	case len(parts) == 1 && parts[0] == "clusters" && r.Method == http.MethodGet:
		var items []client.Cluster
		for _, c := range f.clusters {
			items = append(items, *c)
		}
		writeJSON(w, 200, client.ClusterList{Items: items})
	case len(parts) == 1 && parts[0] == "clusters" && r.Method == http.MethodPost:
		var req client.CreateClusterRequest
		_ = json.Unmarshal(body, &req)
		c := &client.Cluster{Id: uuid.New(), OrgId: f.org.Id, Name: req.Name, Region: req.Region,
			K8sVersion: req.K8sVersion, Status: client.ClusterStatusProvisioning, PublicEndpoint: req.PublicEndpoint}
		f.clusters[c.Id] = c
		writeJSON(w, 202, c)
	case len(parts) >= 2 && parts[0] == "clusters":
		id, _ := uuid.Parse(parts[1])
		c, ok := f.clusters[id]
		if !ok {
			apiError(w, 404, "not_found", "cluster not found")
			return
		}
		f.serveCluster(w, r, c, parts[2:], body)
	default:
		apiError(w, 404, "not_found", "no route "+r.URL.Path)
	}
}

func (f *fakeAPI) serveCluster(w http.ResponseWriter, r *http.Request, c *client.Cluster, rest []string, body []byte) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		if c.Status == client.ClusterStatusDeleting {
			if f.getsUntilGone[c.Id] == 0 {
				delete(f.clusters, c.Id)
				apiError(w, 404, "not_found", "cluster not found")
				return
			}
			f.getsUntilGone[c.Id]--
		}
		if c.Status == client.ClusterStatusProvisioning {
			// The next read finds it running.
			defer func() { c.Status = client.ClusterStatusRunning }()
		}
		writeJSON(w, 200, c)
	case len(rest) == 0 && r.Method == http.MethodDelete:
		c.Status = client.ClusterStatusDeleting
		f.getsUntilGone[c.Id] = 1
		writeJSON(w, 202, map[string]string{"status": "deleting"})
	case len(rest) == 1 && rest[0] == "network" && r.Method == http.MethodGet:
		writeJSON(w, 200, f.networks[c.Id])
	case len(rest) == 1 && rest[0] == "network" && r.Method == http.MethodPut:
		var req client.UpsertClusterNetworkRequest
		_ = json.Unmarshal(body, &req)
		n := f.networks[c.Id]
		n.AuthorizedCidrs, n.ApiServerRateLimit = req.AuthorizedCidrs, req.ApiServerRateLimit
		writeJSON(w, 200, n)
	case len(rest) == 1 && rest[0] == "kubeconfig":
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = io.WriteString(w, "kind: Config\n# admin\n")
	case len(rest) == 1 && rest[0] == "proxy-kubeconfig":
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("X-Norkeel-Token-Id", "tok-1")
		_, _ = io.WriteString(w, "kind: Config\n# proxy\n")
	case len(rest) == 1 && rest[0] == "nodepools" && r.Method == http.MethodGet:
		var items []client.NodePool
		for _, p := range f.pools[c.Id] {
			items = append(items, *p)
		}
		writeJSON(w, 200, client.NodePoolList{Items: items})
	case len(rest) == 2 && rest[0] == "nodepools":
		var p *client.NodePool
		for _, x := range f.pools[c.Id] {
			if x.Id.String() == rest[1] {
				p = x
			}
		}
		switch {
		case p == nil:
			apiError(w, 404, "not_found", "pool not found")
		case r.Method == http.MethodGet:
			writeJSON(w, 200, p)
		case r.Method == http.MethodPut && p.SuspendedAt != nil:
			apiError(w, 409, "pool_suspended", "the pool is suspended for an unpaid invoice")
		case r.Method == http.MethodPut:
			var req client.UpdateNodePoolRequest
			_ = json.Unmarshal(body, &req)
			for dst, src := range map[*int]*int{&p.DesiredNodes: req.DesiredNodes, &p.MinNodes: req.MinNodes, &p.MaxNodes: req.MaxNodes} {
				if src != nil {
					*dst = *src
				}
			}
			if p.MinNodes > p.DesiredNodes || p.DesiredNodes > p.MaxNodes {
				apiError(w, 422, "validation_error", "min_nodes <= desired_nodes <= max_nodes")
				return
			}
			writeJSON(w, 200, p)
		default:
			apiError(w, 404, "not_found", "no route "+r.Method+" "+r.URL.Path)
		}
	default:
		apiError(w, 404, "not_found", "no route "+r.URL.Path)
	}
}

// harness runs the CLI against the fake API with a temporary settings file.
type harness struct {
	t        *testing.T
	api      *fakeAPI
	env      map[string]string
	stdin    string
	terminal bool
}

func newHarness(t *testing.T) *harness {
	api := newFakeAPI(t)
	return &harness{t: t, api: api, env: map[string]string{
		"NORKEEL_CONFIG":   filepath.Join(t.TempDir(), "norkeel", "config.json"),
		"NORKEEL_ENDPOINT": api.srv.URL,
	}}
}

// run executes the CLI and returns stdout, stderr and the exit code.
func (h *harness) run(args ...string) (string, string, int) {
	var out, errOut bytes.Buffer
	a := &app{version: "test", in: strings.NewReader(h.stdin), out: &out, errOut: &errOut,
		getenv:       func(k string) string { return h.env[k] },
		isTerminal:   func() bool { return h.terminal },
		readSecret:   func(context.Context) (string, error) { return testToken, nil },
		pollInterval: time.Millisecond}
	code := a.run(args)
	return out.String(), errOut.String(), code
}

// signedIn sets the token through the environment.
func (h *harness) signedIn() *harness {
	h.env["NORKEEL_API_TOKEN"] = testToken
	return h
}
