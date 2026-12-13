package cli

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/norkeel/aether-cli/internal/client"
)

func TestNodePoolsListTable(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 2, 2, 2)
	burst := h.api.addPool(c, "burst", 1, 3, 5)
	burst.CurrentNodes, burst.SuspendedAt = 0, new(time.Unix(0, 0))

	out, errOut, code := h.run("nodepools", "list", "-c", "web")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// Columns after the id: NAME SIZE NODES MIN MAX STATUS.
	want := []string{
		"default 2 vCPU, 4 GB, 40 GB disk 2/2 2 2 running",
		"burst 2 vCPU, 4 GB, 40 GB disk 0 1 5 running (suspended: unpaid invoice)",
	}
	if rows := tableRows(out); !slices.Equal(rows, want) {
		t.Errorf("rows = %q, want %q", rows, want)
	}
}

func TestNodePoolsGet(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	p := h.api.addPool(c, "gpu", 1, 1, 3)
	p.StatusMessage = new("1 node draining")
	p.NodeLabels = &map[string]string{"tier": "web", "accel": "a100"}
	p.NodeTaints = &[]client.NodeTaint{{Key: "dedicated", Value: new("gpu"), Effect: "NoSchedule"}, {Key: "spot", Effect: "NoExecute"}}

	for _, ref := range []string{"gpu", p.Id.String()} {
		out, errOut, code := h.run("nodepools", "get", ref, "--cluster", "web")
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", ref, code, errOut)
		}
		for _, want := range []string{"Name: gpu", "Nodes: 1 running (autoscaling, min 1, max 3)",
			"Status message: 1 node draining", "Labels: accel=a100, tier=web",
			"Taints: dedicated=gpu:NoSchedule, spot:NoExecute"} {
			if !strings.Contains(squash(out), want) {
				t.Errorf("%s: stdout missing %q:\n%s", ref, want, out)
			}
		}
	}
	if _, errOut, code := h.run("nodepools", "get", "cpu", "-c", "web"); code == 0 ||
		!strings.Contains(errOut, `cluster web has no node pool "cpu"; see `+"`norkeel nodepools list -c web`") {
		t.Fatalf("unknown pool: exit %d, stderr %q", code, errOut)
	}
}

func TestNodePoolsCreateWait(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	out, errOut, code := h.run("nodepools", "create", "gpu", "-c", "web", "--vcpus", "8", "--memory", "32", "--disk", "100",
		"--nodes", "2", "--min-nodes", "1", "--max-nodes", "4",
		"--label", "tier=gpu", "--label", "empty=", "--taint", "dedicated=gpu:NoSchedule", "--wait")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"Node pool gpu accepted on cluster web.", "node pool gpu: provisioning, 1 node (min 1, max 4)", "node pool gpu: running, 2 nodes (min 1, max 4)"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q: %q", want, errOut)
		}
	}
	if !strings.Contains(squash(out), "Status: running") || !strings.Contains(squash(out), "Nodes: 2 running (autoscaling, min 1, max 4)") {
		t.Errorf("stdout = %q", out)
	}
	var req client.CreateNodePoolRequest
	if err := json.Unmarshal(h.api.body("POST", "/clusters/"+c.Id.String()+"/nodepools"), &req); err != nil {
		t.Fatal(err)
	}
	if req.Name != "gpu" || req.Vcpus != 8 || req.MemoryGb != 32 || req.DiskGb != 100 ||
		req.DesiredNodes == nil || *req.DesiredNodes != 2 || req.MinNodes == nil || *req.MinNodes != 1 ||
		req.MaxNodes == nil || *req.MaxNodes != 4 {
		t.Errorf("request = %+v", req)
	}
	// The budget is what makes the API autoscale: 1 to 4 nodes of 8 vCPU, 32 GB.
	if deref(req.MinVcpus) != 8 || deref(req.MaxVcpus) != 32 || deref(req.MinMemoryGb) != 32 || deref(req.MaxMemoryGb) != 128 {
		t.Errorf("budget = %v/%v vCPU, %v/%v GB", req.MinVcpus, req.MaxVcpus, req.MinMemoryGb, req.MaxMemoryGb)
	}
	if req.NodeLabels == nil || !maps.Equal(*req.NodeLabels, map[string]string{"tier": "gpu", "empty": ""}) {
		t.Errorf("labels = %v", req.NodeLabels)
	}
	if req.NodeTaints == nil || len(*req.NodeTaints) != 1 || formatTaint((*req.NodeTaints)[0]) != "dedicated=gpu:NoSchedule" {
		t.Errorf("taints = %v", req.NodeTaints)
	}
}

func TestNodePoolsCreateSendsOnlyGivenCounts(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	if _, errOut, code := h.run(append([]string{"nodepools", "create", "small", "-c", "web"}, poolSizeFlags...)...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var req map[string]any
	if err := json.Unmarshal(h.api.body("POST", "/clusters/"+c.Id.String()+"/nodepools"), &req); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"desired_nodes", "min_nodes", "max_nodes", "node_labels", "node_taints"} {
		if _, ok := req[k]; ok {
			t.Errorf("request sent %s unasked: %v", k, req)
		}
	}
}

func TestNodePoolsCreateRejectsBadInput(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	base := append([]string{"nodepools", "create", "p", "-c", "web"}, poolSizeFlags...)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--label", "novalue"}, `--label "novalue": want key=value`},
		{[]string{"--label", "=v"}, `--label "=v": want key=value`},
		{[]string{"--taint", "k=v"}, "want key[=value]:Effect"},
		{[]string{"--taint", "k=v:NoSchedule", "--taint", "k:Never"}, "the effect must be"},
	} {
		_, errOut, code := h.run(append(base, tc.args...)...)
		if code == 0 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v: exit %d, stderr %q, want %q", tc.args, code, errOut, tc.want)
		}
	}
	if b := h.api.body("POST", "/clusters/"+c.Id.String()+"/nodepools"); b != nil {
		t.Errorf("a pool was created from bad input: %s", b)
	}
	if _, errOut, code := h.run("nodepools", "create", "p", "-c", "web", "--vcpus", "2"); code == 0 || !strings.Contains(errOut, "required flag(s)") {
		t.Fatalf("missing size: exit %d, stderr %q", code, errOut)
	}
}

// degraded is not terminal: the wait goes on through it, showing why, and
// ends once the pool runs.
func TestNodePoolsCreateWaitThroughDegraded(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	reads := 0
	h.api.onPoolGet = func(p *client.NodePool) {
		if reads++; reads == 1 {
			p.Status, p.StatusMessage = client.NodePoolStatusDegraded, new("MachinesNotReady")
		}
	}
	_, errOut, code := h.run("nodepools", "create", "gpu", "-c", "web", "--vcpus", "8", "--memory", "32", "--disk", "100", "--wait")
	if code != 0 || !strings.Contains(errOut, "node pool gpu: degraded, 0/1 nodes: MachinesNotReady") ||
		!strings.Contains(errOut, "node pool gpu: running, 1/1 nodes") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

// A pool being deleted never settles: the wait ends with that.
func TestNodePoolsCreateWaitStopsWhenDeleting(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	h.api.onPoolGet = func(p *client.NodePool) { p.Status = client.NodePoolStatusDeleting }
	if _, errOut, code := h.run("nodepools", "create", "db", "-c", "web", "--vcpus", "2", "--memory", "4", "--disk", "40", "--wait"); code == 0 || !strings.Contains(errOut, "node pool db is being deleted") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

// An autoscaling pool has settled once it runs at least its minimum: the
// autoscaler, not desired_nodes, decides how many nodes it has.
func TestNodePoolsWaitAutoscalingAtMinimum(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "burst", 1, 1, 3)
	h.api.onPoolGet = func(p *client.NodePool) { p.DesiredNodes = 2 }
	if _, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web", "--max-nodes", "2", "--wait", "--timeout", "2s"); code != 0 || !strings.Contains(errOut, "node pool burst: running, 1 node (min 1, max 2)") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestNodePoolsScaleRangeAndWait(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "burst", 1, 2, 5)

	// Moving the range sends it as counts and as the budget; the desired
	// count stays where it is when it is inside the new range.
	if _, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web", "--min-nodes", "2", "--max-nodes", "8"); code != 0 {
		t.Fatalf("range: exit %d: %s", code, errOut)
	}
	var req map[string]any
	_ = json.Unmarshal(h.api.body("PUT", "/clusters/"+c.Id.String()+"/nodepools/"+mustPool(t, h, c.Id, "burst").Id.String()), &req)
	want := map[string]any{"min_nodes": 2.0, "desired_nodes": 2.0, "max_nodes": 8.0,
		"min_vcpus": 4.0, "max_vcpus": 16.0, "min_memory_gb": 8.0, "max_memory_gb": 32.0}
	if !maps.Equal(req, want) {
		t.Errorf("range request = %v, want %v", req, want)
	}

	out, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web", "--nodes", "4", "--wait")
	if code != 0 || !strings.Contains(errOut, "node pool burst: scaling, 3 nodes (min 2, max 8)") || !strings.Contains(errOut, "node pool burst: running, 4 nodes (min 2, max 8)") {
		t.Fatalf("--wait: exit %d, stderr %q", code, errOut)
	}
	if !strings.Contains(out, "4 running (autoscaling, min 2, max 8)") {
		t.Errorf("stdout = %q", out)
	}
	if !strings.Contains(errOut, "Node pool burst autoscales: the autoscaler sets its node count between 2 and 8") {
		t.Errorf("no note that --nodes does not move an autoscaling pool: stderr %q", errOut)
	}
	// A count alone leaves the stored budget as it is.
	req = nil
	_ = json.Unmarshal(h.api.body("PUT", "/clusters/"+c.Id.String()+"/nodepools/"+mustPool(t, h, c.Id, "burst").Id.String()), &req)
	for _, k := range []string{"min_vcpus", "max_vcpus", "min_memory_gb", "max_memory_gb"} {
		if _, ok := req[k]; ok {
			t.Errorf("--nodes alone sent %s: %v", k, req)
		}
	}

	// The API's validation error comes through.
	if _, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web", "--nodes", "20"); code == 0 || !strings.Contains(errOut, "min_nodes <= desired_nodes <= max_nodes") {
		t.Fatalf("out of range: exit %d, stderr %q", code, errOut)
	}
}

// Right after an update the API can still read a fixed pool as running on
// the old count, before the operator picks the change up (the fake's PUT moves it to
// scaling at once, so this read is forced): the wait goes on until the
// counts match.
func TestNodePoolsScaleWaitIgnoresStaleRunning(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "burst", 2, 2, 2)
	reads := 0
	h.api.onPoolGet = func(p *client.NodePool) {
		if reads++; reads == 1 {
			p.Status = client.NodePoolStatusRunning
		}
	}
	out, errOut, code := h.run("nodepools", "scale", "burst", "-c", "web", "--nodes", "3", "--wait")
	if code != 0 || !strings.Contains(errOut, "node pool burst: running, 2/3 nodes\nnode pool burst: running, 3/3 nodes\n") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if !strings.Contains(out, "3 running, 3 desired") {
		t.Errorf("the wait ended on the stale read: stdout %q", out)
	}
}

// A fixed pool given an explicit range is not forced to stay fixed.
func TestNodePoolsScaleFixedPoolWithRange(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 2, 2, 2)
	if _, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--nodes", "3", "--max-nodes", "6"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if p := mustPool(t, h, c.Id, "default"); p.MinNodes != 2 || p.DesiredNodes != 3 || p.MaxNodes != 6 {
		t.Errorf("pool = %d/%d/%d, want 2/3/6", p.MinNodes, p.DesiredNodes, p.MaxNodes)
	}

	// A count below the fixed one widens the range down to it.
	h.api.addPool(c, "small", 2, 2, 2)
	if _, errOut, code := h.run("nodepools", "scale", "small", "-c", "web", "--nodes", "1", "--max-nodes", "5"); code != 0 {
		t.Fatalf("below: exit %d: %s", code, errOut)
	}
	if p := mustPool(t, h, c.Id, "small"); p.MinNodes != 1 || p.DesiredNodes != 1 || p.MaxNodes != 5 {
		t.Errorf("pool = %d/%d/%d, want 1/1/5", p.MinNodes, p.DesiredNodes, p.MaxNodes)
	}
}

// --nodes alone on a fixed pool without a budget sends no budget: the zeros
// only clear a stored one.
func TestNodePoolsScaleFixedSendsNoBudget(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 2, 2, 2)
	if _, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--nodes", "3"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var req map[string]any
	_ = json.Unmarshal(h.api.body("PUT", "/clusters/"+c.Id.String()+"/nodepools/"+mustPool(t, h, c.Id, "default").Id.String()), &req)
	want := map[string]any{"min_nodes": 3.0, "desired_nodes": 3.0, "max_nodes": 3.0}
	if !maps.Equal(req, want) {
		t.Errorf("request = %v, want %v", req, want)
	}
}

func TestNodePoolsDelete(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 1, 1, 1)

	if _, errOut, code := h.run("nodepools", "delete", "default", "-c", "web"); code == 0 || !strings.Contains(errOut, `refusing to delete node pool "default" without --yes`) {
		t.Fatalf("no --yes: exit %d, stderr %q", code, errOut)
	}
	if mustPool(t, h, c.Id, "default").Status != client.NodePoolStatusRunning {
		t.Fatal("pool changed without confirmation")
	}

	h.terminal, h.stdin = true, "default\n"
	_, errOut, code := h.run("nodepools", "delete", "default", "-c", "web", "--wait")
	if code != 0 || !strings.Contains(errOut, `This deletes node pool "default"`) ||
		!strings.Contains(errOut, "Node pool default is being deleted.") || !strings.Contains(errOut, "node pool default: deleting\nnode pool default: deleted") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if _, ok := h.api.pool(c.Id, "default"); ok {
		t.Error("pool still present")
	}
}

func TestNodePoolsDeleteWithYesDoesNotWait(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 1, 1, 1)
	if _, errOut, code := h.run("nodepools", "delete", "default", "-c", "web", "-y"); code != 0 || strings.Contains(errOut, "default: deleted") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if mustPool(t, h, c.Id, "default").Status != client.NodePoolStatusDeleting {
		t.Error("pool is not deleting")
	}
}

func TestParseLabels(t *testing.T) {
	m, err := parseLabels([]string{"a=1", "b=x=y", "a=2"})
	if err != nil || len(m) != 2 || m["a"] != "2" || m["b"] != "x=y" {
		t.Fatalf("parseLabels = %v, %v", m, err)
	}
	if m, err := parseLabels(nil); err != nil || len(m) != 0 {
		t.Fatalf("parseLabels(nil) = %v, %v", m, err)
	}
}

func TestParseTaintsStopsAtFirstError(t *testing.T) {
	if _, err := parseTaints([]string{"a:NoSchedule", "b:Bad", "c:Worse"}); err == nil || !strings.Contains(err.Error(), `"b:Bad"`) {
		t.Fatalf("err = %v", err)
	}
	ts, err := parseTaints([]string{"a:NoSchedule", "b=1:PreferNoSchedule"})
	if err != nil || len(ts) != 2 || ts[1].Effect != client.PreferNoSchedule || deref(ts[1].Value) != "1" {
		t.Fatalf("parseTaints = %+v, %v", ts, err)
	}
}

func mustPool(t *testing.T, h *harness, clusterID uuid.UUID, name string) client.NodePool {
	t.Helper()
	p, ok := h.api.pool(clusterID, name)
	if !ok {
		t.Fatalf("no pool %s", name)
	}
	return p
}

// A pool suspended for an unpaid invoice while create --wait runs ends the
// wait at once with the reason, and scale --wait refuses before any update.
func TestNodePoolsWaitStopsOnSuspension(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	suspended := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	h.api.onPoolGet = func(p *client.NodePool) { p.SuspendedAt = &suspended }
	_, errOut, code := h.run(append([]string{"nodepools", "create", "gpu", "-c", "web", "--nodes", "2", "--wait"}, poolSizeFlags...)...)
	if code == 0 || !strings.Contains(errOut, "node pool gpu is suspended for an unpaid invoice since 2026-12-01T09:00:00Z") {
		t.Fatalf("create --wait: exit %d, stderr %q", code, errOut)
	}
	if strings.Contains(errOut, "gave up waiting") {
		t.Errorf("the wait ran into its timeout: %q", errOut)
	}

	if _, errOut, code := h.run("nodepools", "scale", "gpu", "-c", "web", "--nodes", "3", "--wait"); code == 0 || !strings.Contains(errOut, "paid in the Bridge") {
		t.Fatalf("scale --wait: exit %d, stderr %q", code, errOut)
	}
	if b := h.api.body("PUT", "/clusters/"+c.Id.String()+"/nodepools/"+mustPool(t, h, c.Id, "gpu").Id.String()); b != nil {
		t.Errorf("scale sent an update for a suspended pool: %s", b)
	}
}

// The CLI's range flags make a pool autoscale through the CPU/memory budget,
// which is all the API reads; a missing bound and the start count default
// as the help says.
func TestNodePoolsCreateAutoscaling(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args           []string
		lo, des, hi    int
		minV, maxV     int
		minMem, maxMem int
	}{
		{"range", []string{"--min-nodes", "1", "--max-nodes", "3"}, 1, 1, 3, 2, 6, 4, 12},
		{"max only", []string{"--max-nodes", "3"}, 1, 1, 3, 2, 6, 4, 12},
		{"start above min", []string{"--nodes", "2", "--min-nodes", "1", "--max-nodes", "3"}, 1, 2, 3, 2, 6, 4, 12},
		{"start moves into range", []string{"--min-nodes", "2", "--max-nodes", "3"}, 2, 2, 3, 4, 6, 8, 12},
		{"scale to zero", []string{"--min-nodes", "0", "--max-nodes", "3"}, 0, 1, 3, 0, 6, 0, 12},
		{"equal bounds are fixed", []string{"--min-nodes", "2", "--max-nodes", "2"}, 2, 2, 2, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t).signedIn()
			c := h.api.addCluster("web", false)
			args := slices.Concat([]string{"nodepools", "create", "auto", "-c", "web"}, poolSizeFlags, tc.args)
			out, errOut, code := h.run(args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			var req client.CreateNodePoolRequest
			if err := json.Unmarshal(h.api.body("POST", "/clusters/"+c.Id.String()+"/nodepools"), &req); err != nil {
				t.Fatal(err)
			}
			if deref(req.MinNodes) != tc.lo || deref(req.DesiredNodes) != tc.des || deref(req.MaxNodes) != tc.hi {
				t.Errorf("counts = %v/%v/%v, want %d/%d/%d", req.MinNodes, req.DesiredNodes, req.MaxNodes, tc.lo, tc.des, tc.hi)
			}
			if deref(req.MinVcpus) != tc.minV || deref(req.MaxVcpus) != tc.maxV || deref(req.MinMemoryGb) != tc.minMem || deref(req.MaxMemoryGb) != tc.maxMem {
				t.Errorf("budget = %v/%v vCPU, %v/%v GB", req.MinVcpus, req.MaxVcpus, req.MinMemoryGb, req.MaxMemoryGb)
			}
			lo, hi, auto := poolBounds(mustPool(t, h, c.Id, "auto"))
			if auto != (tc.lo < tc.hi) || auto && (lo != tc.lo || hi != tc.hi) {
				t.Errorf("pool bounds = %d..%d autoscaling %v", lo, hi, auto)
			}
			if wantFixed := tc.lo == tc.hi; wantFixed != strings.Contains(out, "(fixed)") {
				t.Errorf("stdout = %q", out)
			}
		})
	}

	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	if _, errOut, code := h.run(slices.Concat([]string{"nodepools", "create", "auto", "-c", "web"}, poolSizeFlags,
		[]string{"--min-nodes", "3", "--max-nodes", "2"})...); code == 0 || !strings.Contains(errOut, "the minimum 3 is above the maximum 2") {
		t.Fatalf("inverted: exit %d, stderr %q", code, errOut)
	}
}

// Scale moves a pool between fixed and autoscaling through the budget: a
// range starts autoscaling, min == max sends explicit zeros so the stored
// budget goes away.
func TestNodePoolsScaleFixedAutoscalingRoundTrip(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 1, 1, 1)

	if _, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--max-nodes", "3"); code != 0 {
		t.Fatalf("to autoscaling: exit %d: %s", code, errOut)
	}
	p := mustPool(t, h, c.Id, "default")
	if lo, hi, auto := poolBounds(p); !auto || lo != 1 || hi != 3 || p.DesiredNodes != 1 {
		t.Errorf("after range: %d..%d autoscaling %v, desired %d", lo, hi, auto, p.DesiredNodes)
	}

	out, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--min-nodes", "2", "--max-nodes", "2")
	if code != 0 {
		t.Fatalf("to fixed: exit %d: %s", code, errOut)
	}
	var req map[string]any
	_ = json.Unmarshal(h.api.body("PUT", "/clusters/"+c.Id.String()+"/nodepools/"+p.Id.String()), &req)
	for _, k := range []string{"min_vcpus", "max_vcpus", "min_memory_gb", "max_memory_gb"} {
		if v, ok := req[k]; !ok || v != 0.0 {
			t.Errorf("%s = %v (sent %v), want an explicit 0", k, v, ok)
		}
	}
	p = mustPool(t, h, c.Id, "default")
	if lo, hi, auto := poolBounds(p); auto || lo != 2 || hi != 2 || p.DesiredNodes != 2 || !strings.Contains(out, "(fixed)") {
		t.Errorf("after min == max: %d..%d autoscaling %v, desired %d, stdout %q", lo, hi, auto, p.DesiredNodes, out)
	}

	if _, errOut, code := h.run("nodepools", "scale", "default", "-c", "web", "--min-nodes", "3"); code == 0 || !strings.Contains(errOut, "the minimum 3 is above the maximum 2") {
		t.Fatalf("inverted: exit %d, stderr %q", code, errOut)
	}
}

// A pool with a node range but no budget (as the CLI created them before it
// sent one) is fixed: the API runs desired_nodes, and so does the display.
func TestPoolBounds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		p      client.NodePool
		lo, hi int
		auto   bool
	}{
		{"range without budget", client.NodePool{Vcpus: 2, MemoryGb: 4, MinNodes: 1, DesiredNodes: 2, MaxNodes: 3}, 2, 2, false},
		{"equal budget", client.NodePool{Vcpus: 2, MemoryGb: 4, DesiredNodes: 2, MinVcpus: new(4), MaxVcpus: new(4), MinMemoryGb: new(8), MaxMemoryGb: new(8)}, 2, 2, false},
		{"budget", client.NodePool{Vcpus: 2, MemoryGb: 4, DesiredNodes: 1, MinVcpus: new(2), MaxVcpus: new(6), MinMemoryGb: new(4), MaxMemoryGb: new(12)}, 1, 3, true},
		// Not node multiples: the minimum rounds up, the maximum down, and
		// the tighter dimension wins.
		{"uneven budget", client.NodePool{Vcpus: 2, MemoryGb: 4, DesiredNodes: 2, MinVcpus: new(3), MaxVcpus: new(9), MinMemoryGb: new(4), MaxMemoryGb: new(14)}, 2, 3, true},
		{"memory-only range", client.NodePool{Vcpus: 2, MemoryGb: 4, DesiredNodes: 1, MinVcpus: new(2), MaxVcpus: new(2), MinMemoryGb: new(4), MaxMemoryGb: new(8)}, 1, 1, true},
		{"scale to zero", client.NodePool{Vcpus: 2, MemoryGb: 4, DesiredNodes: 1, MinVcpus: new(0), MaxVcpus: new(6), MinMemoryGb: new(0), MaxMemoryGb: new(12)}, 0, 3, true},
	} {
		if lo, hi, auto := poolBounds(tc.p); lo != tc.lo || hi != tc.hi || auto != tc.auto {
			t.Errorf("%s: poolBounds = %d, %d, %v, want %d, %d, %v", tc.name, lo, hi, auto, tc.lo, tc.hi, tc.auto)
		}
	}
}
