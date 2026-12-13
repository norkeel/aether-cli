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
		t.Rows = append(t.Rows, []string{p.Id.String(), p.Name, poolSize(p),
			fmt.Sprintf("%d/%d", p.CurrentNodes, p.DesiredNodes),
			strconv.Itoa(p.MinNodes), strconv.Itoa(p.MaxNodes), poolStatus(p)})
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
	pairs := [][2]string{
		{"ID", p.Id.String()},
		{"Name", p.Name},
		{"Size", poolSize(p)},
		{"Nodes", fmt.Sprintf("%d running, %d desired (min %d, max %d)", p.CurrentNodes, p.DesiredNodes, p.MinNodes, p.MaxNodes)},
		{"Status", poolStatus(p)},
	}
	if m := str(p.StatusMessage); m != "" {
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

A fixed pool runs --nodes nodes. Give --min-nodes and --max-nodes as well
to let the autoscaler move between them; --nodes is where it starts.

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
			if f.Changed("nodes") {
				body.DesiredNodes = &nodes
			}
			if f.Changed("min-nodes") {
				body.MinNodes = &minNodes
			}
			if f.Changed("max-nodes") {
				body.MaxNodes = &maxNodes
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

// poolFixed reports whether a pool runs a fixed node count rather than an
// autoscaling range.
func poolFixed(p client.NodePool) bool { return p.MinNodes == p.MaxNodes }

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
		status := fmt.Sprintf("%s, %d/%d nodes", pool.Status, pool.CurrentNodes, pool.DesiredNodes)
		switch pool.Status {
		case client.NodePoolStatusRunning:
			if poolFixed(pool) {
				return status, pool.CurrentNodes == pool.DesiredNodes, nil
			}
			return status, pool.CurrentNodes >= pool.MinNodes, nil
		case client.NodePoolStatusDegraded:
			if m := str(pool.StatusMessage); m != "" {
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
it (the range follows); with --min-nodes/--max-nodes the autoscaler
range changes. The result must satisfy min <= nodes <= max.`,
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
			var body client.UpdateNodePoolRequest
			fixed := poolFixed(p.pool)
			if f.Changed("nodes") {
				body.DesiredNodes = &nodes
				// A fixed pool stays fixed: move its range with it, or the
				// API rejects the count as outside min..max.
				if fixed && !f.Changed("min-nodes") && !f.Changed("max-nodes") {
					body.MinNodes, body.MaxNodes = &nodes, &nodes
				}
			}
			if f.Changed("min-nodes") {
				body.MinNodes = &minNodes
			}
			if f.Changed("max-nodes") {
				body.MaxNodes = &maxNodes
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
				return string(r.JSON200.Status), str(r.JSON200.StatusMessage), nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	waitFlags(cmd, &wait, "the pool is gone")
	return cmd
}
