package cli

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/output"
)

func (a *app) nodePoolsCmd() *cobra.Command {
	var cluster string
	cmd := &cobra.Command{
		Use:     "nodepools",
		Aliases: []string{"nodepool", "pools", "np"},
		Short:   "List, create, scale and delete a cluster's node pools",
	}
	cmd.PersistentFlags().StringVarP(&cluster, "cluster", "c", "", "the cluster, by name or id (required)")
	_ = cmd.MarkPersistentFlagRequired("cluster")
	cmd.AddCommand(a.poolsListCmd(&cluster), a.poolsGetCmd(&cluster), a.poolsCreateCmd(&cluster),
		a.poolsScaleCmd(&cluster), a.poolsDeleteCmd(&cluster))
	return cmd
}

// poolRef is a resolved node pool and the cluster it belongs to.
type poolRef struct {
	target
	pool client.NodePool
}

func (a *app) listPools(ctx context.Context, t target) ([]client.NodePool, error) {
	return paginate(func(cursor *client.Cursor) ([]client.NodePool, *string, error) {
		r, err := t.c.ListNodePoolsWithResponse(ctx, t.org, t.cluster.Id, &client.ListNodePoolsParams{Cursor: cursor, Limit: &pageSize})
		if err := check(r, err, 200); err != nil {
			return nil, nil, err
		}
		return r.JSON200.Items, r.JSON200.NextCursor, nil
	})
}

// resolvePool finds a pool of the cluster by id or by name (pool names are
// unique within a cluster).
func (a *app) resolvePool(ctx context.Context, clusterRef, ref string) (poolRef, error) {
	t, err := a.resolveCluster(ctx, clusterRef)
	if err != nil {
		return poolRef{}, err
	}
	pools, err := a.listPools(ctx, t)
	if err != nil {
		return poolRef{}, err
	}
	for _, p := range pools {
		if p.Name == ref || p.Id.String() == ref {
			return poolRef{t, p}, nil
		}
	}
	name := t.cluster.Name
	return poolRef{}, fmt.Errorf("cluster %s has no node pool %q; see `norkeel nodepools list -c %s`", name, ref, name)
}

func poolTable(ps []client.NodePool) output.Table {
	t := output.Table{Header: []string{"ID", "NAME", "SIZE", "NODES", "MIN", "MAX", "STATUS"}}
	for _, p := range ps {
		lo, hi, auto := poolBounds(p)
		nodes := strconv.Itoa(p.CurrentNodes)
		if !auto {
			nodes += "/" + strconv.Itoa(p.DesiredNodes)
		}
		t.Rows = append(t.Rows, []string{p.Id.String(), p.Name, poolSize(p),
			nodes, strconv.Itoa(lo), strconv.Itoa(hi), poolStatus(p)})
	}
	return t
}

func poolSize(p client.NodePool) string {
	return fmt.Sprintf("%d vCPU, %d GB, %d GB disk", p.Vcpus, p.MemoryGb, p.DiskGb)
}

func poolStatus(p client.NodePool) string {
	if p.SuspendedAt != nil {
		return string(p.Status) + " (suspended: unpaid invoice)"
	}
	return string(p.Status)
}

// poolSuspendedErr explains a pool suspended for an unpaid invoice: it runs
// no nodes and cannot be changed until the invoice is paid.
func poolSuspendedErr(p client.NodePool) error {
	return fmt.Errorf("node pool %s is suspended for an unpaid invoice since %s: it runs no nodes and cannot be changed until the invoice is paid in the Bridge",
		p.Name, p.SuspendedAt.Format(time.RFC3339))
}

func (a *app) printPool(p client.NodePool) error {
	return a.printObject(p, func() [][2]string { return poolFields(p) })
}

func poolFields(p client.NodePool) [][2]string {
	var nodes string
	if lo, hi, auto := poolBounds(p); auto {
		// desired_nodes is only where it started: the autoscaler moves the
		// pool without changing it.
		nodes = fmt.Sprintf("%d running (autoscaling, min %d, max %d)", p.CurrentNodes, lo, hi)
	} else {
		nodes = fmt.Sprintf("%d running, %d desired (fixed)", p.CurrentNodes, p.DesiredNodes)
	}
	pairs := [][2]string{
		{"ID", p.Id.String()},
		{"Name", p.Name},
		{"Size", poolSize(p)},
		{"Nodes", nodes},
		{"Status", poolStatus(p)},
	}
	if m := deref(p.StatusMessage); m != "" {
		pairs = append(pairs, [2]string{"Status message", m})
	}
	if p.NodeLabels != nil && len(*p.NodeLabels) > 0 {
		var ls []string
		for k, v := range *p.NodeLabels {
			ls = append(ls, k+"="+v)
		}
		sort.Strings(ls)
		pairs = append(pairs, [2]string{"Labels", strings.Join(ls, ", ")})
	}
	if p.NodeTaints != nil && len(*p.NodeTaints) > 0 {
		var ts []string
		for _, t := range *p.NodeTaints {
			ts = append(ts, formatTaint(t))
		}
		pairs = append(pairs, [2]string{"Taints", strings.Join(ts, ", ")})
	}
	return pairs
}

func (a *app) poolsListCmd(cluster *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List a cluster's node pools",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			t, err := a.resolveCluster(cmd.Context(), *cluster)
			if err != nil {
				return err
			}
			ps, err := a.listPools(cmd.Context(), t)
			if err != nil {
				return err
			}
			return a.print(ps, poolTable(ps))
		},
	}
}

func (a *app) poolsGetCmd(cluster *string) *cobra.Command {
	return &cobra.Command{
		Use:   "get <pool>",
		Short: "Show a node pool, by name or id",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := a.resolvePool(cmd.Context(), *cluster, args[0])
			if err != nil {
				return err
			}
			return a.printPool(p.pool)
		},
	}
}

// parseLabels turns key=value flags into a map.
func parseLabels(in []string) (map[string]string, error) {
	m := map[string]string{}
	for _, s := range in {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--label %q: want key=value", s)
		}
		m[k] = v
	}
	return m, nil
}

// parseTaint reads key[=value]:Effect, the kubectl taint syntax.
func parseTaint(s string) (client.NodeTaint, error) {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return client.NodeTaint{}, fmt.Errorf("--taint %q: want key[=value]:Effect", s)
	}
	kv, effect := s[:i], s[i+1:]
	switch effect {
	case "NoSchedule", "PreferNoSchedule", "NoExecute":
	default:
		return client.NodeTaint{}, fmt.Errorf("--taint %q: the effect must be NoSchedule, PreferNoSchedule or NoExecute", s)
	}
	k, v, hasValue := strings.Cut(kv, "=")
	if k == "" {
		return client.NodeTaint{}, fmt.Errorf("--taint %q: the key is empty", s)
	}
	t := client.NodeTaint{Key: k, Effect: client.NodeTaintEffect(effect)}
	if hasValue {
		t.Value = &v
	}
	return t, nil
}

func parseTaints(in []string) ([]client.NodeTaint, error) {
	ts := make([]client.NodeTaint, 0, len(in))
	for _, s := range in {
		t, err := parseTaint(s)
		if err != nil {
			return nil, err
		}
		ts = append(ts, t)
	}
	return ts, nil
}

func formatTaint(t client.NodeTaint) string {
	if t.Value != nil {
		return fmt.Sprintf("%s=%s:%s", t.Key, *t.Value, t.Effect)
	}
	return fmt.Sprintf("%s:%s", t.Key, t.Effect)
}

func (a *app) poolsCreateCmd(cluster *string) *cobra.Command {
	var (
		vcpus, memory, disk, nodes, minNodes, maxNodes int
		labels, taints                                 []string
		wait                                           waitOpts
	)
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Add a node pool to a cluster",
		Long: `Add a node pool. Each node gets --vcpus, --memory (GB) and --disk (GB).

A fixed pool runs --nodes nodes. Give --min-nodes and/or --max-nodes to
let the autoscaler move between them (a missing bound defaults to
--nodes); --nodes is where it starts, by default 1 moved into the range.
--min-nodes 0 lets the pool scale down to no nodes.

Labels and taints are applied when nodes join; taints cannot be changed
later:  --label tier=web  --taint dedicated=gpu:NoSchedule`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			t, err := a.resolveCluster(ctx, *cluster)
			if err != nil {
				return err
			}
			body := client.CreateNodePoolRequest{Name: args[0], Vcpus: vcpus, MemoryGb: memory, DiskGb: disk}
			f := cmd.Flags()
			switch {
			case f.Changed("min-nodes") || f.Changed("max-nodes"):
				lo, hi, des, err := nodeRange(f.Changed, nodes, nodes, nodes, minNodes, maxNodes)
				if err != nil {
					return err
				}
				body.MinNodes, body.DesiredNodes, body.MaxNodes = &lo, &des, &hi
				// A new pool has no budget to clear: min == max needs none.
				if lo != hi {
					body.MinVcpus, body.MaxVcpus, body.MinMemoryGb, body.MaxMemoryGb = budgetFor(vcpus, memory, lo, hi)
				}
			case f.Changed("nodes"):
				body.DesiredNodes = &nodes
			}
			if len(labels) > 0 {
				m, err := parseLabels(labels)
				if err != nil {
					return err
				}
				body.NodeLabels = &m
			}
			if len(taints) > 0 {
				ts, err := parseTaints(taints)
				if err != nil {
					return err
				}
				body.NodeTaints = &ts
			}
			r, err := t.c.CreateNodePoolWithResponse(ctx, t.org, t.cluster.Id, body)
			if err := check(r, err, 202); err != nil {
				return err
			}
			p := *r.JSON202
			fmt.Fprintf(a.errOut, "Node pool %s accepted on cluster %s.\n", p.Name, t.cluster.Name)
			if wait.on {
				if p, err = a.waitPool(ctx, poolRef{t, p}, wait.timeout); err != nil {
					return err
				}
			}
			return a.printPool(p)
		},
	}
	f := cmd.Flags()
	f.IntVar(&vcpus, "vcpus", 0, "vCPUs per node")
	f.IntVar(&memory, "memory", 0, "memory per node, in GB")
	f.IntVar(&disk, "disk", 0, "disk per node, in GB")
	f.IntVar(&nodes, "nodes", 1, "number of nodes")
	f.IntVar(&minNodes, "min-nodes", 0, "autoscaling minimum (default --nodes)")
	f.IntVar(&maxNodes, "max-nodes", 0, "autoscaling maximum (default --nodes)")
	f.StringArrayVar(&labels, "label", nil, "node label key=value (repeatable)")
	f.StringArrayVar(&taints, "taint", nil, "node taint key[=value]:Effect (repeatable)")
	for _, n := range []string{"vcpus", "memory", "disk"} {
		_ = cmd.MarkFlagRequired(n)
	}
	waitFlags(cmd, &wait, "the pool runs its nodes")
	return cmd
}

// poolBounds is the node range a pool runs in, derived as the API derives it
// (model.NodePool.DeriveNodeBounds). A pool autoscales only when its CPU or
// memory budget has a maximum above its minimum; the range then comes from
// the budget and the node size. min_nodes/max_nodes are stored next to it but
// drive nothing, so a pool without a budget runs desired_nodes whatever they
// say.
func poolBounds(p client.NodePool) (lo, hi int, autoscaling bool) {
	minV, maxV := deref(p.MinVcpus), deref(p.MaxVcpus)
	minM, maxM := deref(p.MinMemoryGb), deref(p.MaxMemoryGb)
	if maxV <= minV && maxM <= minM || p.Vcpus <= 0 || p.MemoryGb <= 0 {
		return p.DesiredNodes, p.DesiredNodes, false
	}
	lo = max(ceilDiv(minV, p.Vcpus), ceilDiv(minM, p.MemoryGb))
	hi = max(lo, min(maxV/p.Vcpus, maxM/p.MemoryGb))
	return lo, hi, true
}

// budgetFor is the CPU/memory budget on which the API autoscales a pool of
// this node size between lo and hi nodes, as the Bridge sends it. lo == hi
// gives explicit zeros: no budget, a fixed pool. An update that clears a
// stored budget must send the zeros, because an omitted field keeps it;
// with no budget stored, callers leave them out (the schema wants
// max_vcpus and max_memory_gb at 1 or more).
func budgetFor(vcpus, memory, lo, hi int) (minV, maxV, minM, maxM *int) {
	if lo == hi {
		return new(0), new(0), new(0), new(0)
	}
	return new(lo * vcpus), new(hi * vcpus), new(lo * memory), new(hi * memory)
}

// hasBudget reports whether a pool stores a CPU/memory budget, which an
// update must send zeros to clear.
func hasBudget(p client.NodePool) bool {
	return deref(p.MinVcpus) != 0 || deref(p.MaxVcpus) != 0 || deref(p.MinMemoryGb) != 0 || deref(p.MaxMemoryGb) != 0
}

func ceilDiv(a, b int) int { return (a + b - 1) / b }

// countNodes is n with the right noun: "1 node", "3 nodes".
func countNodes(n int) string {
	if n == 1 {
		return "1 node"
	}
	return strconv.Itoa(n) + " nodes"
}

// nodeRange overlays --min-nodes/--max-nodes on the range lo..hi and returns
// the new range and the desired count, which moves into the range unless
// --nodes gave it.
func nodeRange(changed func(string) bool, lo, hi, des, minNodes, maxNodes int) (int, int, int, error) {
	if changed("min-nodes") {
		lo = minNodes
	}
	if changed("max-nodes") {
		hi = maxNodes
	}
	if lo > hi {
		if changed("min-nodes") && changed("max-nodes") {
			return 0, 0, 0, fmt.Errorf("the minimum %d is above the maximum %d", lo, hi)
		}
		return 0, 0, 0, fmt.Errorf("the minimum %d is above the maximum %d (a bound not given is --nodes, or the pool's current one)", lo, hi)
	}
	if !changed("nodes") {
		des = min(max(des, lo), hi)
	}
	return lo, hi, des, nil
}

// waitPool polls until the pool has settled: running, at its desired count
// when fixed (the reads right after a scale still say running with the old
// count) or at least its minimum when autoscaling. degraded is not terminal.
func (a *app) waitPool(ctx context.Context, p poolRef, timeout time.Duration) (client.NodePool, error) {
	pool := p.pool
	err := a.poll(ctx, "node pool "+pool.Name, timeout, func(ctx context.Context) (string, bool, error) {
		r, err := p.c.GetNodePoolWithResponse(ctx, p.org, p.cluster.Id, pool.Id)
		if err := check(r, err, 200); err != nil {
			return "", false, err
		}
		pool = *r.JSON200
		// A pool suspended for an unpaid invoice runs no nodes until the
		// invoice is paid: waiting for it would only run into the timeout.
		if pool.SuspendedAt != nil {
			return "", false, poolSuspendedErr(pool)
		}
		lo, hi, auto := poolBounds(pool)
		var status string
		if auto {
			status = fmt.Sprintf("%s, %s (min %d, max %d)", pool.Status, countNodes(pool.CurrentNodes), lo, hi)
		} else {
			status = fmt.Sprintf("%s, %d/%d nodes", pool.Status, pool.CurrentNodes, pool.DesiredNodes)
		}
		switch pool.Status {
		case client.NodePoolStatusRunning:
			if auto {
				return status, pool.CurrentNodes >= lo, nil
			}
			return status, pool.CurrentNodes == pool.DesiredNodes, nil
		case client.NodePoolStatusDegraded:
			if m := deref(pool.StatusMessage); m != "" {
				status += ": " + m
			}
		case client.NodePoolStatusDeleting:
			return "", false, fmt.Errorf("node pool %s is being deleted", pool.Name)
		}
		return status, false, nil
	})
	return pool, err
}

func (a *app) poolsScaleCmd(cluster *string) *cobra.Command {
	var (
		nodes, minNodes, maxNodes int
		wait                      waitOpts
	)
	cmd := &cobra.Command{
		Use:   "scale <pool>",
		Short: "Change a node pool's node count or autoscaling range",
		Long: `Change how many nodes a pool runs. --nodes alone on a fixed pool resizes
it. --min-nodes/--max-nodes set the autoscaling range: a fixed pool given a
range starts autoscaling, and a range with min equal to max makes the pool
fixed again. The result must satisfy min <= nodes <= max; without --nodes
the desired count moves into the new range.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			p, err := a.resolvePool(cmd.Context(), *cluster, args[0])
			if err != nil {
				return err
			}
			if p.pool.SuspendedAt != nil {
				return poolSuspendedErr(p.pool)
			}
			f := cmd.Flags()
			ranged := f.Changed("min-nodes") || f.Changed("max-nodes")
			lo, hi, auto := poolBounds(p.pool)
			des := p.pool.DesiredNodes
			if f.Changed("nodes") {
				des = nodes
				if auto && !ranged {
					fmt.Fprintf(a.errOut, "Node pool %s autoscales: the autoscaler sets its node count between %d and %d, and --nodes only changes the count it started at. Change the range with --min-nodes/--max-nodes.\n",
						p.pool.Name, lo, hi)
				}
				// A fixed pool's range moves with the count: alone it stays
				// fixed, next to a bound the range widens to take the count
				// in, or the API rejects it as outside min..max.
				if !auto {
					if ranged {
						lo, hi = min(lo, nodes), max(hi, nodes)
					} else {
						lo, hi = nodes, nodes
					}
				}
			}
			lo, hi, des, err = nodeRange(f.Changed, lo, hi, des, minNodes, maxNodes)
			if err != nil {
				return err
			}
			// All three counts and the budget, as the Bridge sends them: the
			// budget decides whether the pool autoscales, the counts keep the
			// stored range in step with it. A count alone leaves an
			// autoscaling pool's stored budget as it is (rebuilt from the
			// node range it could round, or turn the pool fixed), and the
			// zeros of min == max go only to clear a stored budget.
			body := client.UpdateNodePoolRequest{MinNodes: &lo, DesiredNodes: &des, MaxNodes: &hi}
			if (ranged || !auto) && (lo != hi || hasBudget(p.pool)) {
				body.MinVcpus, body.MaxVcpus, body.MinMemoryGb, body.MaxMemoryGb = budgetFor(p.pool.Vcpus, p.pool.MemoryGb, lo, hi)
			}
			r, err := p.c.UpdateNodePoolWithResponse(ctx, p.org, p.cluster.Id, p.pool.Id, body)
			if err := check(r, err, 200); err != nil {
				return err
			}
			p.pool = *r.JSON200
			if wait.on {
				if p.pool, err = a.waitPool(ctx, p, wait.timeout); err != nil {
					return err
				}
			}
			return a.printPool(p.pool)
		},
	}
	f := cmd.Flags()
	f.IntVar(&nodes, "nodes", 0, "desired number of nodes")
	f.IntVar(&minNodes, "min-nodes", 0, "autoscaling minimum")
	f.IntVar(&maxNodes, "max-nodes", 0, "autoscaling maximum")
	cmd.MarkFlagsOneRequired("nodes", "min-nodes", "max-nodes")
	waitFlags(cmd, &wait, "the pool runs its nodes")
	return cmd
}

func (a *app) poolsDeleteCmd(cluster *string) *cobra.Command {
	var (
		yes  bool
		wait waitOpts
	)
	cmd := &cobra.Command{
		Use:   "delete <pool>",
		Short: "Delete a node pool and its nodes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			p, err := a.resolvePool(cmd.Context(), *cluster, args[0])
			if err != nil {
				return err
			}
			if err := a.confirm(ctx, yes, "node pool", p.pool.Name); err != nil {
				return err
			}
			r, err := p.c.DeleteNodePoolWithResponse(ctx, p.org, p.cluster.Id, p.pool.Id)
			if err := check(r, err, 200, 202); err != nil {
				return err
			}
			fmt.Fprintf(a.errOut, "Node pool %s is being deleted.\n", p.pool.Name)
			if !wait.on {
				return nil
			}
			return a.waitGone(ctx, "node pool "+p.pool.Name, wait.timeout, func(ctx context.Context) (string, string, error) {
				r, err := p.c.GetNodePoolWithResponse(ctx, p.org, p.cluster.Id, p.pool.Id)
				if err := check(r, err, 200); err != nil {
					return "", "", err
				}
				return string(r.JSON200.Status), deref(r.JSON200.StatusMessage), nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	waitFlags(cmd, &wait, "the pool is gone")
	return cmd
}
