package cli

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/apiclient"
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

// poolRef is a resolved node pool and the ids to address it by.
type poolRef struct {
	c       *client.ClientWithResponses
	org     uuid.UUID
	cluster client.Cluster
	pool    client.NodePool
}

func (a *app) listPools(ctx context.Context, c *client.ClientWithResponses, org, cluster uuid.UUID) ([]client.NodePool, error) {
	var all []client.NodePool
	var cursor *client.Cursor
	for {
		r, err := c.ListNodePoolsWithResponse(ctx, org, cluster, &client.ListNodePoolsParams{Cursor: cursor})
		if err := check(r, err, 200); err != nil {
			return nil, err
		}
		all = append(all, r.JSON200.Items...)
		if cursor, err = nextCursor(r.JSON200.NextCursor); err != nil || cursor == nil {
			return all, err
		}
	}
}

// resolvePool finds a pool of the cluster by id or by name (pool names are
// unique within a cluster).
func (a *app) resolvePool(cmd *cobra.Command, clusterRef, ref string) (poolRef, error) {
	ctx := cmd.Context()
	c, org, cl, err := a.resolveCluster(cmd, clusterRef)
	if err != nil {
		return poolRef{}, err
	}
	pools, err := a.listPools(ctx, c, org, cl.Id)
	if err != nil {
		return poolRef{}, err
	}
	for _, p := range pools {
		if p.Name == ref || p.Id.String() == ref {
			return poolRef{c, org, cl, p}, nil
		}
	}
	return poolRef{}, fmt.Errorf("cluster %s has no node pool %q; see `norkeel nodepools list -c %s`", cl.Name, ref, cl.Name)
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

func (a *app) printPool(p client.NodePool) error {
	if a.flagOutput != "table" {
		return a.print(p, output.Table{})
	}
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
	return output.Fields(a.out, pairs)
}

func (a *app) poolsListCmd(cluster *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List a cluster's node pools",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, org, cl, err := a.resolveCluster(cmd, *cluster)
			if err != nil {
				return err
			}
			ps, err := a.listPools(cmd.Context(), c, org, cl.Id)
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
			p, err := a.resolvePool(cmd, *cluster, args[0])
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
		wait                                           bool
		timeout                                        time.Duration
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
			c, org, cl, err := a.resolveCluster(cmd, *cluster)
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
				ts := make([]client.NodeTaint, 0, len(taints))
				for _, s := range taints {
					t, err := parseTaint(s)
					if err != nil {
						return err
					}
					ts = append(ts, t)
				}
				body.NodeTaints = &ts
			}
			r, err := c.CreateNodePoolWithResponse(ctx, org, cl.Id, body)
			if err := check(r, err, 202); err != nil {
				return err
			}
			p := *r.JSON202
			fmt.Fprintf(a.errOut, "Node pool %s accepted on cluster %s.\n", p.Name, cl.Name)
			if wait {
				if p, err = a.waitPool(ctx, poolRef{c, org, cl, p}, timeout); err != nil {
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
	waitFlags(cmd, &wait, &timeout, "the pool is ready")
	return cmd
}

// waitPool polls until the pool is ready, failing when it fails.
func (a *app) waitPool(ctx context.Context, p poolRef, timeout time.Duration) (client.NodePool, error) {
	pool := p.pool
	err := a.poll(ctx, "node pool "+pool.Name, timeout, func(ctx context.Context) (string, bool, error) {
		r, err := p.c.GetNodePoolWithResponse(ctx, p.org, p.cluster.Id, pool.Id)
		if err := check(r, err, 200); err != nil {
			return "", false, err
		}
		pool = *r.JSON200
		status := fmt.Sprintf("%s, %d/%d nodes", pool.Status, pool.CurrentNodes, pool.DesiredNodes)
		switch pool.Status {
		case client.NodePoolStatusReady:
			return status, pool.CurrentNodes == pool.DesiredNodes, nil
		case client.NodePoolStatusFailed, client.NodePoolStatusDeleting:
			return "", false, fmt.Errorf("node pool %s is %s: %s", pool.Name, pool.Status, str(pool.StatusMessage))
		}
		return status, false, nil
	})
	return pool, err
}

func (a *app) poolsScaleCmd(cluster *string) *cobra.Command {
	var (
		nodes, minNodes, maxNodes int
		wait                      bool
		timeout                   time.Duration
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
			p, err := a.resolvePool(cmd, *cluster, args[0])
			if err != nil {
				return err
			}
			f := cmd.Flags()
			if !f.Changed("nodes") && !f.Changed("min-nodes") && !f.Changed("max-nodes") {
				return fmt.Errorf("give --nodes, --min-nodes or --max-nodes")
			}
			var body client.UpdateNodePoolRequest
			fixed := p.pool.MinNodes == p.pool.MaxNodes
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
			if wait {
				if p.pool, err = a.waitPool(ctx, p, timeout); err != nil {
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
	waitFlags(cmd, &wait, &timeout, "the pool is ready")
	return cmd
}

func (a *app) poolsDeleteCmd(cluster *string) *cobra.Command {
	var (
		yes, wait bool
		timeout   time.Duration
	)
	cmd := &cobra.Command{
		Use:   "delete <pool>",
		Short: "Delete a node pool and its nodes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			p, err := a.resolvePool(cmd, *cluster, args[0])
			if err != nil {
				return err
			}
			if err := a.confirm(yes, "node pool", p.pool.Name); err != nil {
				return err
			}
			r, err := p.c.DeleteNodePoolWithResponse(ctx, p.org, p.cluster.Id, p.pool.Id)
			if err := check(r, err, 200, 202); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Node pool %s is being deleted.\n", p.pool.Name)
			if !wait {
				return nil
			}
			return a.poll(ctx, "node pool "+p.pool.Name, timeout, func(ctx context.Context) (string, bool, error) {
				r, err := p.c.GetNodePoolWithResponse(ctx, p.org, p.cluster.Id, p.pool.Id)
				if err := check(r, err, 200); err != nil {
					if apiclient.IsNotFound(err) {
						return "deleted", true, nil
					}
					return "", false, err
				}
				return string(r.JSON200.Status), false, nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	waitFlags(cmd, &wait, &timeout, "the pool is gone")
	return cmd
}
