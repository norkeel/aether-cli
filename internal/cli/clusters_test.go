package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/norkeel/aether-cli/internal/client"
)

func TestClustersListTableAndStatusFilter(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", true)
	db := h.api.addCluster("db", false)
	db.Status, db.PlanSlug = client.ClusterStatusDegraded, new("starter")

	out, errOut, code := h.run("clusters", "list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// Rows come in the API's order (by name in the fake); columns after the
	// id are NAME REGION VERSION STATUS ENDPOINT PLAN.
	want := []string{"db hel1 1.33 degraded private starter", "web hel1 1.33 running public custom"}
	if rows := tableRows(out); !slices.Equal(rows, want) {
		t.Errorf("rows = %q, want %q", rows, want)
	}

	out, _, code = h.run("clusters", "list", "--status", "degraded")
	if code != 0 || strings.Contains(out, "web") || !strings.Contains(out, "db") {
		t.Fatalf("--status: exit %d, stdout %q", code, out)
	}
	if q, _ := h.api.query("/clusters"); !strings.Contains(q, "status=degraded") {
		t.Errorf("query = %q, want status=degraded", q)
	}
}

func TestClustersGetByIDAndAmbiguousName(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	c.StatusMessage, c.Endpoint = new("waiting for nodes"), new("https://10.0.0.1:6443")

	out, errOut, code := h.run("clusters", "get", c.Id.String())
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"Name: web", "Status message: waiting for nodes", "API endpoint: private",
		"Server: https://10.0.0.1:6443", "Plan: custom (billed per resource)", "Created: 1970-01-01T00:00:00Z"} {
		if !strings.Contains(squash(out), want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	if q, listed := h.api.query("/clusters"); listed {
		t.Errorf("get by id listed clusters (query %q)", q)
	}

	if _, errOut, code := h.run("clusters", "get", uuid.NewString()); code == 0 || !strings.Contains(errOut, "cluster not found (404 not_found)") {
		t.Fatalf("unknown id: exit %d, stderr %q", code, errOut)
	}

	h.api.addCluster("web", true)
	if _, errOut, code := h.run("clusters", "get", "web"); code == 0 || !strings.Contains(errOut, `2 clusters are named "web"; use the cluster id`) {
		t.Fatalf("ambiguous: exit %d, stderr %q", code, errOut)
	}
}

func TestClustersCreateSendsPlanAndPublicEndpoint(t *testing.T) {
	h := newHarness(t).signedIn()
	out, errOut, code := h.run("clusters", "create", "api", "--region", "hel1", "--version", "1.34",
		"--plan", "starter", "--public-endpoint", "-o", "json")
	if code != 0 || !strings.Contains(errOut, "Cluster api accepted (id ") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	var cl client.Cluster
	if err := json.Unmarshal([]byte(out), &cl); err != nil || cl.Status != client.ClusterStatusProvisioning {
		t.Fatalf("without --wait the accepted cluster is printed: %q (%v)", out, err)
	}
	var req client.CreateClusterRequest
	if err := json.Unmarshal(h.api.body("POST", "/clusters"), &req); err != nil {
		t.Fatal(err)
	}
	if req.Name != "api" || req.Region != "hel1" || req.K8sVersion != "1.34" ||
		deref(req.Plan) != "starter" || req.PublicEndpoint == nil || !*req.PublicEndpoint {
		t.Errorf("request = %+v", req)
	}

	if _, errOut, code := h.run("clusters", "create", "x", "--region", "hel1"); code == 0 || !strings.Contains(errOut, `"version" not set`) {
		t.Fatalf("missing --version: exit %d, stderr %q", code, errOut)
	}
}

func TestClustersCreateWaitFailsWhenClusterFails(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.onClusterGet = func(c *client.Cluster) {
		c.Status, c.StatusMessage = client.ClusterStatusFailed, new("no capacity in hel1")
	}
	_, errOut, code := h.run("clusters", "create", "api", "--region", "hel1", "--version", "1.33", "--wait")
	if code == 0 || !strings.Contains(errOut, "cluster api is failed: no capacity in hel1") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestClustersCreateWaitTimesOut(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.onClusterGet = func(c *client.Cluster) { c.Status = client.ClusterStatusProvisioning }
	// Long enough that a slow machine (or -race) still completes a read
	// before the deadline; otherwise the last status would be empty.
	_, errOut, code := h.run("clusters", "create", "api", "--region", "hel1", "--version", "1.33", "--wait", "--timeout", "500ms")
	if code == 0 || !strings.Contains(errOut, `gave up waiting for cluster api after 500ms (last status "provisioning")`) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	// The status is printed once, not on every poll.
	if n := strings.Count(errOut, "cluster api: provisioning"); n != 1 {
		t.Errorf("status printed %d times: %q", n, errOut)
	}
}

func TestClustersUpgradeWait(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	out, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.34", "--wait")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"Upgrade of web to 1.34 accepted.", "Warning: some node pools were not updated yet: pool burst is suspended",
		"cluster web: upgrading", "cluster web: running"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q: %q", want, errOut)
		}
	}
	if !strings.Contains(squash(out), "Version: 1.34") {
		t.Errorf("stdout = %q", out)
	}
	var req client.UpgradeRequest
	if err := json.Unmarshal(h.api.body("POST", "/clusters/"+c.Id.String()+"/upgrade"), &req); err != nil || req.TargetVersion != "1.34" {
		t.Errorf("request = %+v (%v)", req, err)
	}
}

// The cluster reads running again once its control plane has rolled; the
// nodes roll after it. The wait goes on until every node is Ready on the
// control plane's version and the old ones are gone.
func TestClustersUpgradeWaitsForNodes(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 1, 1, 3)
	suspended := h.api.addPool(c, "burst", 0, 0, 0)
	suspended.SuspendedAt = new(time.Now())
	reads := 0
	h.api.onMachines = func(p *client.NodePool, ms []client.Machine) []client.Machine {
		if p.Name != "default" {
			t.Errorf("machines of the suspended pool %s were read", p.Name)
		}
		switch reads++; reads {
		case 1: // the roll has not started; the next read finds Kubernetes unreadable
			h.api.fail["GET /api/v1/organizations/*/clusters/*/nodepools/*/machines"] = 502
			return []client.Machine{{Name: "old", Status: client.MachineStatusReady, K8sVersion: "v1.33.2"}}
		case 2: // a surge node comes up
			return []client.Machine{{Name: "old", Status: client.MachineStatusReady, K8sVersion: "v1.33.2"},
				{Name: "new", Status: client.MachineStatusProvisioning}}
		case 3: // the old node drains
			return []client.Machine{{Name: "old", Status: client.MachineStatusDeleting, K8sVersion: "v1.33.2"},
				{Name: "new", Status: client.MachineStatusReady, K8sVersion: "v1.34.1"}}
		}
		return ms
	}
	_, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.34", "--wait", "--timeout", "10s")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if want := "cluster web: running\nnodes of web: 0/1 nodes ready on the new version\nnodes of web: machine list unavailable, retrying\nnodes of web: 0/2 nodes ready on the new version\nnodes of web: 1/2 nodes ready on the new version\nnodes of web: 1/1 nodes ready on the new version\n"; !strings.Contains(errOut, want) {
		t.Errorf("stderr = %q, want it to hold %q", errOut, want)
	}
	if reads != 4 {
		t.Errorf("machines read %d times, want 4", reads)
	}
}

// A machine list the API cannot serve for a moment (503) or a pool that went
// away after it was listed (404) does not end the wait: the next poll tries
// again.
func TestClustersUpgradeWaitRetriesMachineList(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		code         int
	}{
		{"unavailable", "machine list unavailable, retrying", 503},
		{"pool gone", "node pool default went away, listing again", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t).signedIn()
			c := h.api.addCluster("web", false)
			h.api.addPool(c, "default", 1, 1, 1)
			h.api.fail["GET /api/v1/organizations/*/clusters/*/nodepools/*/machines"] = tc.code
			_, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.34", "--wait", "--timeout", "10s")
			if want := "nodes of web: " + tc.status + "\nnodes of web: 1/1 nodes ready on the new version\n"; code != 0 || !strings.Contains(errOut, want) {
				t.Fatalf("exit %d, stderr %q, want it to hold %q", code, errOut, want)
			}
		})
	}
}

// A cluster deleted while its nodes roll ends the wait: its pools all read
// deleting and are skipped, which must not count as every node done.
func TestClustersUpgradeWaitStopsWhenClusterDeleted(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	h.api.addPool(c, "default", 1, 1, 1)
	h.api.onMachines = func(p *client.NodePool, _ []client.Machine) []client.Machine {
		c.Status, p.Status = client.ClusterStatusDeleting, client.NodePoolStatusDeleting
		h.api.getsUntilGone[c.Id] = 5
		return []client.Machine{{Name: "old", Status: client.MachineStatusReady, K8sVersion: "v1.33.2"}}
	}
	_, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.34", "--wait", "--timeout", "10s")
	if code == 0 || !strings.Contains(errOut, "cluster web is deleting") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestClustersUpgradeWaitWithoutObservedVersion(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	// An API that never reports the observed version: once the cluster left
	// running and came back, the upgrade counts as done. The first read still
	// finds it running, as before the operator picks the upgrade up; that
	// read must not end the wait.
	gets := 0
	h.api.onClusterGet = func(c *client.Cluster) {
		gets++
		c.ObservedKubernetesVersion = nil
		switch gets {
		case 1:
			c.Status = client.ClusterStatusRunning
		case 2:
			c.Status = client.ClusterStatusUpgrading
		default:
			c.Status = client.ClusterStatusRunning
		}
	}
	_, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.34", "--wait", "--timeout", "10s")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "cluster web: running\ncluster web: upgrading\ncluster web: running\n") {
		t.Errorf("the wait ended before the cluster left running: %q", errOut)
	}
}

func TestClustersUpgradeErrors(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	h.api.fail["POST /api/v1/organizations/*/clusters/*/upgrade"] = 422
	if _, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.99"); code == 0 || !strings.Contains(errOut, "injected failure (422 injected)") {
		t.Fatalf("rejected version: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("clusters", "upgrade", "web"); code == 0 || !strings.Contains(errOut, `"to" not set`) {
		t.Fatalf("no --to: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := h.run("clusters", "upgrade", "nope", "--to", "1.34"); code == 0 || !strings.Contains(errOut, `no cluster named "nope"`) {
		t.Fatalf("unknown cluster: exit %d, stderr %q", code, errOut)
	}
}

func TestClustersUpgradeWaitFailsWhenDegraded(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	h.api.onClusterGet = func(c *client.Cluster) {
		c.Status, c.StatusMessage = client.ClusterStatusDegraded, new("etcd quorum lost")
	}
	if _, errOut, code := h.run("clusters", "upgrade", "web", "--to", "1.34", "--wait"); code == 0 || !strings.Contains(errOut, "is degraded: etcd quorum lost") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
}

func TestClustersDeleteWithYes(t *testing.T) {
	h := newHarness(t).signedIn()
	c := h.api.addCluster("web", false)
	out, errOut, code := h.run("clusters", "delete", "web", "--yes")
	if code != 0 || out != "" || !strings.Contains(errOut, "Cluster web is being deleted.") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if got, _ := h.api.cluster(c.Id); got.Status != client.ClusterStatusDeleting {
		t.Errorf("status = %s, want deleting", got.Status)
	}
}

func TestClustersDeleteWaitStopsOnFailedTeardown(t *testing.T) {
	h := newHarness(t).signedIn()
	h.api.addCluster("web", false)
	h.api.onClusterGet = func(c *client.Cluster) {
		c.Status, c.StatusMessage = client.ClusterStatusFailed, new("volumes still attached")
	}
	if _, errOut, code := h.run("clusters", "delete", "web", "-y", "--wait"); code == 0 || !strings.Contains(errOut, "cluster web is failed: volumes still attached") {
		t.Fatalf("cluster: exit %d, stderr %q", code, errOut)
	}
}
