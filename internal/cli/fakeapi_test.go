package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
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

// maskedTestToken is how auth status shows testToken.
const maskedTestToken = "norkeel_01234567…"

// fakeAPI is an in-memory Norkeel API with just enough behaviour for the
// commands: one organization, its clusters, pools and network settings.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu  sync.Mutex
	org client.Organization
	// orgs is what GET /organizations lists; it starts as just org. Only
	// org's own routes are served.
	orgs     []client.Organization
	versions []client.K8sVersionInfo
	clusters map[uuid.UUID]*client.Cluster
	pools    map[uuid.UUID][]*client.NodePool
	networks map[uuid.UUID]*client.ClusterNetwork
	// getsUntilGone counts GETs of a deleting cluster or pool before it 404s.
	getsUntilGone map[uuid.UUID]int
	// bodies records each write request body by "METHOD path".
	bodies map[string][]byte
	// requests counts every request served.
	requests int
	// queries records each GET's raw query by path.
	queries map[string]string

	// pageLimit > 0 splits list responses into pages of that size.
	pageLimit int
	cursors   map[string]int
	// badCursor makes list responses carry a next_cursor that is not a UUID.
	badCursor bool

	// onClusterGet and onPoolGet, when set, may change the object a GET
	// returns (status transitions during --wait). The built-in transitions
	// (provisioning or upgrading to running, a pool's node count stepping)
	// are picked from the status before the hook and still apply after the
	// response, so a hook that must hold a value sets it on every call.
	onClusterGet func(*client.Cluster)
	onPoolGet    func(*client.NodePool)
	// onMachines, when set, replaces a pool's machine list. By default a
	// pool has current_nodes machines, Ready on the version the control
	// plane reports.
	onMachines func(*client.NodePool, []client.Machine) []client.Machine
	// fail maps "METHOD path-pattern" (path.Match syntax) to a status the
	// next matching request is answered with, once. A pattern still here
	// when the test ends fails it.
	fail map[string]int
	// kubeconfigBody overrides the kubeconfig responses' body.
	kubeconfigBody *string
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
		queries:       map[string]string{},
		cursors:       map[string]int{},
		fail:          map[string]int{},
		versions:      []client.K8sVersionInfo{{Version: "1.33", Patch: "1.33.4", Label: client.Stable}},
	}
	f.orgs = []client.Organization{f.org}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for k := range f.fail {
			t.Errorf("injected failure %q was never hit", k)
		}
	})
	return f
}

// Setup helpers (addOrg, addCluster, addPool, or writing a field directly)
// run between commands, when no request is in flight, so writes need no lock.
// Reads after a command go through the locked accessors below.

func (f *fakeAPI) addOrg(slug string) client.Organization {
	o := client.Organization{Id: uuid.New(), Slug: slug, Name: strings.ToUpper(slug)}
	f.orgs = append(f.orgs, o)
	return o
}

func (f *fakeAPI) addCluster(name string, public bool) *client.Cluster {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := &client.Cluster{Id: uuid.New(), OrgId: f.org.Id, Name: name, Region: "hel1", K8sVersion: "1.33",
		Status: client.ClusterStatusRunning, PublicEndpoint: &public, CreatedAt: time.Unix(0, 0).UTC()}
	f.clusters[c.Id] = c
	f.networks[c.Id] = defaultNetwork(c.Id)
	return c
}

// defaultNetwork is a new cluster's network settings: any address, and the
// default rate limit.
func defaultNetwork(id uuid.UUID) *client.ClusterNetwork {
	return &client.ClusterNetwork{ClusterId: id, AuthorizedCidrs: []string{},
		ApiServerRateLimit: &client.APIServerRateLimit{Burst: 20, MaxConnectionsPerSecond: 10}}
}

func (f *fakeAPI) addPool(c *client.Cluster, name string, min, desired, max int) *client.NodePool {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := &client.NodePool{Id: uuid.New(), ClusterId: c.Id, Name: name, Vcpus: 2, MemoryGb: 4, DiskGb: 40,
		MinNodes: min, DesiredNodes: desired, MaxNodes: max, CurrentNodes: desired, Status: client.NodePoolStatusRunning}
	// A range autoscales only through the budget, as the API stores it.
	if min < max {
		p.MinVcpus, p.MaxVcpus, p.MinMemoryGb, p.MaxMemoryGb = budgetFor(p.Vcpus, p.MemoryGb, min, max)
	}
	f.pools[c.Id] = append(f.pools[c.Id], p)
	return p
}

// maxFakePages bounds the cursors one fake hands out, far above what any test
// lists.
const maxFakePages = 1000

// paged returns the page of items the request's cursor points at, and the
// next cursor, following pageLimit.
func paged[T any](f *fakeAPI, r *http.Request, items []T) ([]T, *string) {
	if f.badCursor {
		s := "not-a-uuid"
		return items, &s
	}
	if f.pageLimit == 0 {
		return items, nil
	}
	// A list that shrank since the cursor was handed out ends at its new end.
	off := min(f.cursors[r.URL.Query().Get("cursor")], len(items))
	end := min(off+f.pageLimit, len(items))
	if end == len(items) {
		return items[off:], nil
	}
	// A client that does not send next_cursor back gets the first page
	// again, with a new cursor, forever: fail the test instead of hanging.
	if len(f.cursors) >= maxFakePages {
		f.t.Errorf("served %d pages: the client does not follow next_cursor", len(f.cursors))
		return items[off:], nil
	}
	next := uuid.NewString()
	f.cursors[next] = end
	return items[off:end], &next
}

// cluster returns a copy of a cluster's current state, read under the lock.
func (f *fakeAPI) cluster(id uuid.UUID) (client.Cluster, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.clusters[id]
	if !ok {
		return client.Cluster{}, false
	}
	return *c, true
}

// pool returns a copy of a pool's current state, read under the lock.
func (f *fakeAPI) pool(clusterID uuid.UUID, name string) (client.NodePool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pools[clusterID] {
		if p.Name == name {
			return *p, true
		}
	}
	return client.NodePool{}, false
}

// network returns a copy of a cluster's network settings, read under the lock.
func (f *fakeAPI) network(id uuid.UUID) client.ClusterNetwork {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := *f.networks[id]
	n.AuthorizedCidrs = slices.Clone(n.AuthorizedCidrs)
	return n
}

// body returns the last body written to "METHOD path", path relative to the
// organization.
func (f *fakeAPI) body(method, path string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[method+" /api/v1/organizations/"+f.org.Id.String()+path]
}

// requestCount returns how many requests were served.
func (f *fakeAPI) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// query returns the raw query of the last GET of path, path relative to the
// organization, and whether path was read at all (a GET without a query also
// returns "").
func (f *fakeAPI) query(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, ok := f.queries["/api/v1/organizations/"+f.org.Id.String()+path]
	return q, ok
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, code, msg string, details ...client.ValidationError) {
	w.Header().Set("X-Request-ID", "req-123")
	e := map[string]any{"code": code, "message": msg}
	if len(details) > 0 {
		e["details"] = details
	}
	writeJSON(w, status, map[string]any{"error": e})
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Method == http.MethodGet {
		f.queries[r.URL.Path] = r.URL.RawQuery
	}
	for k, status := range f.fail {
		method, pattern, _ := strings.Cut(k, " ")
		if ok, _ := path.Match(pattern, r.URL.Path); ok && r.Method == method {
			delete(f.fail, k)
			apiError(w, status, "injected", "injected failure")
			return
		}
	}
	if r.URL.Path == "/api/v1/k8s-versions" {
		writeJSON(w, 200, client.K8sVersionList{Items: f.versions})
		return
	}
	// Regions are public: served without a token, but a wrong one is refused.
	auth := r.Header.Get("Authorization")
	if auth != "Bearer "+testToken && (r.URL.Path != "/api/v1/regions" || auth != "") {
		apiError(w, 401, "unauthorized", "invalid token")
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodGet {
		f.bodies[r.Method+" "+r.URL.Path] = body
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	if len(parts) == 1 && parts[0] == "regions" {
		writeJSON(w, 200, map[string]any{"items": []map[string]any{
			{"id": "hel1", "name": "Helsinki", "location": "FI", "available": true},
			{"id": "fsn1", "name": "Falkenstein", "location": "DE", "available": false},
		}})
		return
	}
	// organizations
	if len(parts) == 1 && parts[0] == "organizations" {
		items, next := paged(f, r, f.orgs)
		writeJSON(w, 200, client.OrganizationList{Items: items, NextCursor: next})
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
		items := []client.Cluster{}
		for _, c := range f.clusters {
			if st := r.URL.Query().Get("status"); st == "" || string(c.Status) == st {
				items = append(items, *c)
			}
		}
		slices.SortFunc(items, func(a, b client.Cluster) int { return strings.Compare(a.Name, b.Name) })
		items, next := paged(f, r, items)
		writeJSON(w, 200, client.ClusterList{Items: items, NextCursor: next})
	case len(parts) == 1 && parts[0] == "clusters" && r.Method == http.MethodPost:
		var req client.CreateClusterRequest
		_ = json.Unmarshal(body, &req)
		c := &client.Cluster{Id: uuid.New(), OrgId: f.org.Id, Name: req.Name, Region: req.Region,
			K8sVersion: req.K8sVersion, Status: client.ClusterStatusProvisioning, PublicEndpoint: req.PublicEndpoint,
			PlanSlug: req.Plan}
		f.clusters[c.Id] = c
		f.networks[c.Id] = defaultNetwork(c.Id)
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
		if c.Status == client.ClusterStatusUpgrading {
			// The next read finds it running the target version.
			defer func() {
				c.Status, c.ObservedKubernetesVersion = client.ClusterStatusRunning, new("v"+c.K8sVersion+".1")
			}()
		}
		if f.onClusterGet != nil {
			f.onClusterGet(c)
		}
		writeJSON(w, 200, c)
	case len(rest) == 1 && rest[0] == "upgrade" && r.Method == http.MethodPost:
		var req client.UpgradeRequest
		_ = json.Unmarshal(body, &req)
		c.Status, c.K8sVersion = client.ClusterStatusUpgrading, req.TargetVersion
		writeJSON(w, 202, client.UpgradeResponse{Cluster: c, WorkersError: new("pool burst is suspended")})
	case len(rest) == 0 && r.Method == http.MethodDelete:
		c.Status = client.ClusterStatusDeleting
		f.getsUntilGone[c.Id] = 1
		writeJSON(w, 202, map[string]string{"status": "deleting"})
	case len(rest) == 1 && rest[0] == "network" && r.Method == http.MethodGet:
		writeJSON(w, 200, f.networks[c.Id])
	case len(rest) == 1 && rest[0] == "network" && r.Method == http.MethodPut:
		var req client.UpsertClusterNetworkRequest
		_ = json.Unmarshal(body, &req)
		// The API checks every entry with net.ParseCIDR and refuses the
		// whole write on one that fails (aether-api internal/model
		// cluster_network.go), so a bare address or a legacy entry is refused.
		var invalid []client.ValidationError
		for i, cidr := range req.AuthorizedCidrs {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				invalid = append(invalid, client.ValidationError{Field: "authorized_cidrs", Code: "invalid_cidr", Message: fmt.Sprintf("Invalid CIDR at index %d: %s", i, cidr)})
			}
		}
		if invalid != nil {
			apiError(w, 422, "validation_error", "Request validation failed", invalid...)
			return
		}
		n := f.networks[c.Id]
		n.AuthorizedCidrs, n.ApiServerRateLimit = req.AuthorizedCidrs, req.ApiServerRateLimit
		writeJSON(w, 200, n)
	case len(rest) == 1 && (rest[0] == "kubeconfig" || rest[0] == "proxy-kubeconfig"):
		w.Header().Set("Content-Type", "application/yaml")
		kc := "kind: Config\n# admin\n"
		if rest[0] == "proxy-kubeconfig" {
			w.Header().Set("X-Norkeel-Token-Id", "tok-1")
			kc = "kind: Config\n# proxy\n"
		}
		if f.kubeconfigBody != nil {
			kc = *f.kubeconfigBody
		}
		_, _ = io.WriteString(w, kc)
	case len(rest) == 1 && rest[0] == "nodepools" && r.Method == http.MethodGet:
		items := []client.NodePool{}
		for _, p := range f.pools[c.Id] {
			items = append(items, *p)
		}
		items, next := paged(f, r, items)
		writeJSON(w, 200, client.NodePoolList{Items: items, NextCursor: next})
	case len(rest) == 1 && rest[0] == "nodepools" && r.Method == http.MethodPost:
		var req client.CreateNodePoolRequest
		_ = json.Unmarshal(body, &req)
		desired := 1
		if req.DesiredNodes != nil {
			desired = *req.DesiredNodes
		}
		// The range defaults to the count: a fixed pool.
		lo, hi := desired, desired
		if req.MinNodes != nil {
			lo = *req.MinNodes
		}
		if req.MaxNodes != nil {
			hi = *req.MaxNodes
		}
		if lo > desired || desired > hi {
			apiError(w, 422, "validation_error", "min_nodes <= desired_nodes <= max_nodes")
			return
		}
		p := &client.NodePool{Id: uuid.New(), ClusterId: c.Id, Name: req.Name, Vcpus: req.Vcpus, MemoryGb: req.MemoryGb,
			DiskGb: req.DiskGb, DesiredNodes: desired, MinNodes: lo, MaxNodes: hi,
			MinVcpus: req.MinVcpus, MaxVcpus: req.MaxVcpus, MinMemoryGb: req.MinMemoryGb, MaxMemoryGb: req.MaxMemoryGb,
			NodeLabels: req.NodeLabels, NodeTaints: req.NodeTaints, Status: client.NodePoolStatusProvisioning}
		if msg := fakeBudgetErr(*p); msg != "" {
			apiError(w, 422, "validation_error", msg)
			return
		}
		f.pools[c.Id] = append(f.pools[c.Id], p)
		writeJSON(w, 202, p)
	case len(rest) >= 2 && rest[0] == "nodepools":
		i := slices.IndexFunc(f.pools[c.Id], func(p *client.NodePool) bool { return p.Id.String() == rest[1] })
		switch {
		case i < 0:
			apiError(w, 404, "not_found", "pool not found")
		case len(rest) == 3 && rest[2] == "machines" && r.Method == http.MethodGet:
			f.serveMachines(w, c, f.pools[c.Id][i])
		case len(rest) == 2:
			f.servePool(w, r, c, i, body)
		default:
			apiError(w, 404, "not_found", "no route "+r.URL.Path)
		}
	default:
		apiError(w, 404, "not_found", "no route "+r.URL.Path)
	}
}

// serveMachines lists a pool's machines: current_nodes of them, Ready on the
// version the control plane reports, unless onMachines says otherwise.
func (f *fakeAPI) serveMachines(w http.ResponseWriter, c *client.Cluster, p *client.NodePool) {
	ms := make([]client.Machine, p.CurrentNodes)
	for n := range ms {
		ms[n] = client.Machine{Name: fmt.Sprintf("%s-%d", p.Name, n), Status: client.MachineStatusReady, K8sVersion: deref(c.ObservedKubernetesVersion)}
	}
	if f.onMachines != nil {
		ms = f.onMachines(p, ms)
	}
	writeJSON(w, 200, client.MachineList{Items: ms})
}

func (f *fakeAPI) servePool(w http.ResponseWriter, r *http.Request, c *client.Cluster, i int, body []byte) {
	p := f.pools[c.Id][i]
	switch r.Method {
	case http.MethodGet:
		switch p.Status {
		case client.NodePoolStatusDeleting:
			if f.getsUntilGone[p.Id] > 0 {
				f.getsUntilGone[p.Id]--
				break
			}
			f.pools[c.Id] = slices.Delete(f.pools[c.Id], i, i+1)
			apiError(w, 404, "not_found", "pool not found")
			return
		case client.NodePoolStatusProvisioning, client.NodePoolStatusScaling:
			// Each read brings one node up (or down, when scaling in) until
			// the pool has its desired count.
			defer func() {
				switch {
				case p.CurrentNodes < p.DesiredNodes:
					p.CurrentNodes++
				case p.CurrentNodes > p.DesiredNodes:
					p.CurrentNodes--
				}
				if p.CurrentNodes == p.DesiredNodes {
					p.Status = client.NodePoolStatusRunning
				}
			}()
		}
		if f.onPoolGet != nil {
			f.onPoolGet(p)
		}
		writeJSON(w, 200, p)
	case http.MethodDelete:
		p.Status = client.NodePoolStatusDeleting
		f.getsUntilGone[p.Id] = 1
		writeJSON(w, 202, map[string]string{"status": "deleting"})
	case http.MethodPut:
		if p.SuspendedAt != nil {
			apiError(w, 409, "pool_suspended", "the pool is suspended for an unpaid invoice")
			return
		}
		var req client.UpdateNodePoolRequest
		_ = json.Unmarshal(body, &req)
		// Every field merges over the stored one, as the API's COALESCE does.
		next := *p
		for dst, src := range map[*int]*int{&next.DesiredNodes: req.DesiredNodes, &next.MinNodes: req.MinNodes, &next.MaxNodes: req.MaxNodes} {
			if src != nil {
				*dst = *src
			}
		}
		for dst, src := range map[**int]*int{&next.MinVcpus: req.MinVcpus, &next.MaxVcpus: req.MaxVcpus,
			&next.MinMemoryGb: req.MinMemoryGb, &next.MaxMemoryGb: req.MaxMemoryGb} {
			if src != nil {
				*dst = src
			}
		}
		if next.MinNodes > next.DesiredNodes || next.DesiredNodes > next.MaxNodes {
			apiError(w, 422, "validation_error", "min_nodes <= desired_nodes <= max_nodes")
			return
		}
		if msg := fakeBudgetErr(next); msg != "" {
			apiError(w, 422, "validation_error", msg)
			return
		}
		if next.CurrentNodes != next.DesiredNodes {
			next.Status = client.NodePoolStatusScaling
		}
		*p = next
		writeJSON(w, 200, p)
	default:
		apiError(w, 404, "not_found", "no route "+r.Method+" "+r.URL.Path)
	}
}

// fakeBudgetErr is the API's budget check (model validateBudget): no budget
// is a fixed pool; a set one fits a node at its maximum, covers one at a
// non-zero minimum and is not inverted.
func fakeBudgetErr(p client.NodePool) string {
	minV, maxV, minM, maxM := deref(p.MinVcpus), deref(p.MaxVcpus), deref(p.MinMemoryGb), deref(p.MaxMemoryGb)
	switch {
	case minV == 0 && maxV == 0 && minM == 0 && maxM == 0:
		return ""
	case maxV < p.Vcpus || maxM < p.MemoryGb:
		return "max_vcpus/max_memory_gb must fit at least one node"
	case minV != 0 && minV < p.Vcpus || minM != 0 && minM < p.MemoryGb:
		return "min_vcpus/min_memory_gb must cover at least one node"
	case minV > maxV || minM > maxM:
		return "budget minimum above maximum"
	}
	return ""
}

// harness runs the CLI against the fake API with a temporary settings file.
type harness struct {
	t        *testing.T
	api      *fakeAPI
	env      map[string]string
	stdin    string
	terminal bool
	// readSecret is the no-echo terminal prompt.
	readSecret func(context.Context) (string, error)
}

func newHarness(t *testing.T) *harness {
	api := newFakeAPI(t)
	return &harness{t: t, api: api, env: map[string]string{
		"NORKEEL_CONFIG":   filepath.Join(t.TempDir(), "norkeel", "config.json"),
		"NORKEEL_ENDPOINT": api.srv.URL,
	}, readSecret: func(context.Context) (string, error) { return testToken, nil }}
}

// run executes the CLI and returns stdout, stderr and the exit code.
func (h *harness) run(args ...string) (string, string, int) {
	// A --wait that a regression keeps from finishing must fail the test
	// quickly, not poll every millisecond until the 30-minute default and the
	// go test timeout kill the whole package. The default itself is checked
	// by TestWaitDefaultTimeout. A flag counts in both its "--flag value" and
	// "--flag=value" forms: appending a second --timeout would override the
	// test's own (the last one wins).
	hasFlag := func(name string) bool {
		return slices.ContainsFunc(args, func(a string) bool { return a == name || strings.HasPrefix(a, name+"=") })
	}
	if hasFlag("--wait") && !hasFlag("--timeout") {
		args = append(slices.Clip(args), "--timeout", "10s")
	}
	var out, errOut bytes.Buffer
	a := &app{version: "test", in: strings.NewReader(h.stdin), out: &out, errOut: &errOut,
		getenv:       func(k string) string { return h.env[k] },
		isTerminal:   func() bool { return h.terminal },
		readSecret:   h.readSecret,
		pollInterval: time.Millisecond}
	code := a.run(args)
	return out.String(), errOut.String(), code
}

// squash collapses the padding tabwriter adds, so tests can match "Label: value"
// and table rows without depending on column widths.
func squash(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

// tableRows returns a table's rows without the header and the ID column,
// with the padding collapsed.
func tableRows(out string) []string {
	lines := strings.Split(strings.TrimSpace(out), "\n")[1:]
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l)[1:], " ")
	}
	return lines
}

// requirePrivate fails the test unless path is readable by its owner only.
// Windows has no Unix permission bits to check.
func requirePrivate(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("%s has mode %04o, want 0600", path, st.Mode().Perm())
	}
}

// poolSizeFlags are the required size flags of nodepools create.
var poolSizeFlags = []string{"--vcpus", "2", "--memory", "4", "--disk", "40"}

// signedIn sets the token through the environment.
func (h *harness) signedIn() *harness {
	h.env["NORKEEL_API_TOKEN"] = testToken
	return h
}
