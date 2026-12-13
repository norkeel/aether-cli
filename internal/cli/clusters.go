package cli

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/apiclient"
	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/output"
)

func (a *app) clustersCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "clusters", Aliases: []string{"cluster"}, Short: "List, create, upgrade and delete clusters"}
	cmd.AddCommand(a.clustersListCmd(), a.clustersGetCmd(), a.clustersCreateCmd(),
		a.clustersUpgradeCmd(), a.clustersDeleteCmd())
	return cmd
}

func clusterTable(cs []client.Cluster) output.Table {
	t := output.Table{Header: []string{"ID", "NAME", "REGION", "VERSION", "STATUS", "ENDPOINT", "PLAN"}}
	for _, c := range cs {
		plan := deref(c.PlanSlug)
		if plan == "" {
			plan = "custom"
		}
		t.Rows = append(t.Rows, []string{c.Id.String(), c.Name, c.Region, c.K8sVersion, string(c.Status), endpointKind(c), plan})
	}
	return t
}

func endpointKind(c client.Cluster) string {
	if c.PublicEndpoint != nil && *c.PublicEndpoint {
		return "public"
	}
	return "private"
}

func (a *app) printCluster(c client.Cluster) error {
	return a.printObject(c, func() [][2]string { return clusterFields(c) })
}

func clusterFields(c client.Cluster) [][2]string {
	plan := deref(c.PlanSlug)
	if plan == "" {
		plan = "custom (billed per resource)"
	}
	pairs := [][2]string{
		{"ID", c.Id.String()},
		{"Name", c.Name},
		{"Region", c.Region},
		{"Version", c.K8sVersion},
		{"Status", string(c.Status)},
	}
	if m := deref(c.StatusMessage); m != "" {
		pairs = append(pairs, [2]string{"Status message", m})
	}
	pairs = append(pairs,
		[2]string{"API endpoint", endpointKind(c)},
		[2]string{"Server", deref(c.Endpoint)},
		[2]string{"Plan", plan},
		[2]string{"Created", c.CreatedAt.Format(time.RFC3339)},
	)
	return pairs
}

func (a *app) clustersListCmd() *cobra.Command {
	var status string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List clusters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var st *client.ClusterStatus
			if status != "" {
				s := client.ClusterStatus(status)
				st = &s
			}
			cs, err := a.listClusters(cmd.Context(), st)
			if err != nil {
				return err
			}
			return a.print(cs, clusterTable(cs))
		},
	}
	cmd.Flags().StringVar(&status, "status", "", "only clusters in this status (provisioning, running, upgrading, degraded, failed, deleting)")
	return cmd
}

func (a *app) clustersGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <cluster>",
		Short: "Show a cluster, by name or id",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := a.resolveCluster(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.printCluster(t.cluster)
		},
	}
}

func (a *app) clustersCreateCmd() *cobra.Command {
	var (
		region, version, plan string
		public                bool
		wait                  waitOpts
	)
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a cluster",
		Long: `Create a cluster. It is private unless --public-endpoint is given: a
private cluster has no public address and is reached with
norkeel kubeconfig <name>, through the Norkeel API.

--public-endpoint publishes the apiserver on a public IPv4 and DNS name,
billed monthly at the public_ip rate shown in the Bridge. It cannot be
changed after create.

--plan bills the cluster from a package (dev, starter, growth, scale);
without it the cluster is billed per resource. It cannot be changed
after create either.

See regions with  norkeel regions  and versions with  norkeel versions.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			c, org, err := a.scope(ctx)
			if err != nil {
				return err
			}
			body := client.CreateClusterRequest{Name: args[0], Region: region, K8sVersion: version}
			if plan != "" {
				body.Plan = &plan
			}
			if public {
				body.PublicEndpoint = &public
			}
			r, err := c.CreateClusterWithResponse(ctx, org, body)
			if err := check(r, err, 202); err != nil {
				return err
			}
			cl := *r.JSON202
			fmt.Fprintf(a.errOut, "Cluster %s accepted (id %s).\n", cl.Name, cl.Id)
			if wait.on {
				if cl, err = a.waitCluster(ctx, target{c, org, cl}, wait.timeout, ""); err != nil {
					return err
				}
			}
			return a.printCluster(cl)
		},
	}
	f := cmd.Flags()
	f.StringVar(&region, "region", "", "region id (see `norkeel regions`)")
	f.StringVar(&version, "version", "", "Kubernetes version, e.g. 1.33 (see `norkeel versions`)")
	f.StringVar(&plan, "plan", "", "package to bill from: dev, starter, growth or scale (default: per resource)")
	f.BoolVar(&public, "public-endpoint", false, "publish the apiserver on a public address (billed; immutable)")
	_ = cmd.MarkFlagRequired("region")
	_ = cmd.MarkFlagRequired("version")
	waitFlags(cmd, &wait, "the cluster is running")
	return cmd
}

// waitCluster polls until the cluster is running, and with wantVersion set,
// until it runs that version: the API flips a cluster to upgrading only once
// the operator picks the upgrade up, so right after the request it can still
// read running on the old version. It
// returns an error when the cluster ends up failed or degraded.
func (a *app) waitCluster(ctx context.Context, t target, timeout time.Duration, wantVersion string) (client.Cluster, error) {
	cl := t.cluster
	// A patch upgrade asked for as a bare minor ("--to 1.33" on 1.33.2)
	// already matches the version the cluster runs before the upgrade starts:
	// there the target only counts once the cluster has visibly moved.
	before := deref(cl.ObservedKubernetesVersion)
	sawChange := false
	err := a.poll(ctx, "cluster "+cl.Name, timeout, func(ctx context.Context) (string, bool, error) {
		r, err := t.c.GetClusterWithResponse(ctx, t.org, cl.Id)
		if err := check(r, err, 200); err != nil {
			return "", false, err
		}
		cl = *r.JSON200
		switch cl.Status {
		case client.ClusterStatusRunning:
			observed := deref(cl.ObservedKubernetesVersion)
			reached := versionReached(observed, wantVersion) && (sawChange || observed != before)
			done := wantVersion == "" || reached || (cl.ObservedKubernetesVersion == nil && sawChange)
			return string(cl.Status), done, nil
		case client.ClusterStatusFailed, client.ClusterStatusDegraded, client.ClusterStatusDeleting:
			return "", false, fmt.Errorf("cluster %s is %s: %s", cl.Name, cl.Status, deref(cl.StatusMessage))
		}
		sawChange = true
		return string(cl.Status), false, nil
	})
	return cl, err
}

func (a *app) clustersUpgradeCmd() *cobra.Command {
	var (
		to   string
		wait waitOpts
	)
	cmd := &cobra.Command{
		Use:   "upgrade <cluster> --to <version>",
		Short: "Upgrade a cluster to the next patch or minor version",
		Long: `Upgrade a cluster's Kubernetes version. The target is a patch on the same
minor, or exactly the next minor (1.33 → 1.34, not 1.35). Node pools roll
after the control plane.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			t, err := a.resolveCluster(ctx, args[0])
			if err != nil {
				return err
			}
			cl := t.cluster
			r, err := t.c.UpgradeClusterWithResponse(ctx, t.org, cl.Id, client.UpgradeRequest{TargetVersion: to})
			if err := check(r, err, 202); err != nil {
				return err
			}
			if r.JSON202.Cluster != nil {
				cl = *r.JSON202.Cluster
			}
			fmt.Fprintf(a.errOut, "Upgrade of %s to %s accepted.\n", cl.Name, to)
			if e := deref(r.JSON202.WorkersError); e != "" {
				fmt.Fprintf(a.errOut, "Warning: some node pools were not updated yet: %s\n", e)
			}
			if wait.on {
				// One deadline for both halves: --timeout bounds the whole wait.
				deadline := time.Now().Add(wait.timeout)
				t.cluster = cl
				if cl, err = a.waitCluster(ctx, t, wait.timeout, to); err != nil {
					return err
				}
				t.cluster = cl
				// What is left of --timeout, rounded so a give-up message reads
				// "after 12m3s" rather than a nanosecond remainder. None left
				// means the control plane took all of it.
				left := time.Until(deadline).Round(time.Millisecond)
				if left <= 0 {
					return fmt.Errorf("gave up waiting for nodes of %s after %s: the control plane took all of it; the operation goes on in the background", cl.Name, wait.timeout)
				}
				if err := a.waitNodes(ctx, t, left, to); err != nil {
					return err
				}
			}
			return a.printCluster(cl)
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "target version, e.g. 1.34 (see `norkeel versions`)")
	_ = cmd.MarkFlagRequired("to")
	waitFlags(cmd, &wait, "the control plane and every node run the new version")
	return cmd
}

func (a *app) clustersDeleteCmd() *cobra.Command {
	var (
		yes  bool
		wait waitOpts
	)
	cmd := &cobra.Command{
		Use:   "delete <cluster>",
		Short: "Delete a cluster and everything on it",
		Long: `Delete a cluster, its node pools, volumes and load balancers. This cannot
be undone. On a terminal you are asked to type the cluster's name; in a
script pass --yes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			t, err := a.resolveCluster(ctx, args[0])
			if err != nil {
				return err
			}
			cl := t.cluster
			if err := a.confirm(ctx, yes, "cluster", cl.Name); err != nil {
				return err
			}
			r, err := t.c.DeleteClusterWithResponse(ctx, t.org, cl.Id)
			if err := check(r, err, 200, 202); err != nil {
				return err
			}
			fmt.Fprintf(a.errOut, "Cluster %s is being deleted.\n", cl.Name)
			if !wait.on {
				return nil
			}
			return a.waitGone(ctx, "cluster "+cl.Name, wait.timeout, func(ctx context.Context) (string, string, error) {
				r, err := t.c.GetClusterWithResponse(ctx, t.org, cl.Id)
				if err := check(r, err, 200); err != nil {
					return "", "", err
				}
				return string(r.JSON200.Status), deref(r.JSON200.StatusMessage), nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	waitFlags(cmd, &wait, "the cluster is gone")
	return cmd
}

// waitNodes polls until every node of the cluster's running pools is Ready
// on the version the control plane reached: the nodes roll after it. A
// machine list the API could not read from Kubernetes (502, or 503/504 from a
// backend or gateway) is retried on the next poll rather than ending the
// wait, and so is a pool that went away after it was listed (404). A cluster
// that fails or is being deleted ends the wait, as in waitCluster.
func (a *app) waitNodes(ctx context.Context, t target, timeout time.Duration, to string) error {
	// The control plane's exact version, so a patch asked for as a bare
	// minor is not taken as done while the nodes run the old patch.
	want := cmp.Or(strings.TrimPrefix(deref(t.cluster.ObservedKubernetesVersion), "v"), to)
	return a.poll(ctx, "nodes of "+t.cluster.Name, timeout, func(ctx context.Context) (string, bool, error) {
		cr, err := t.c.GetClusterWithResponse(ctx, t.org, t.cluster.Id)
		if err := check(cr, err, 200); err != nil {
			return "", false, err
		}
		// A deleting cluster's pools all read deleting and are skipped, which
		// would count as 0/0 nodes done.
		switch cl := cr.JSON200; cl.Status {
		case client.ClusterStatusFailed, client.ClusterStatusDeleting:
			return "", false, fmt.Errorf("cluster %s is %s: %s", cl.Name, cl.Status, deref(cl.StatusMessage))
		}
		pools, err := a.listPools(ctx, t)
		if err != nil {
			return "", false, err
		}
		total, done := 0, 0
		for _, p := range pools {
			// A suspended pool runs no nodes, and a deleting one goes away.
			if p.SuspendedAt != nil || p.Status == client.NodePoolStatusDeleting {
				continue
			}
			r, err := t.c.ListNodePoolMachinesWithResponse(ctx, t.org, t.cluster.Id, p.Id)
			if err := check(r, err, 200); err != nil {
				switch {
				case apiclient.IsNotFound(err):
					// The pool went away since it was listed: the next poll
					// lists the pools again.
					return "node pool " + p.Name + " went away, listing again", false, nil
				case apiclient.IsStatus(err, http.StatusBadGateway),
					apiclient.IsStatus(err, http.StatusServiceUnavailable),
					apiclient.IsStatus(err, http.StatusGatewayTimeout):
					return "machine list unavailable, retrying", false, nil
				}
				return "", false, err
			}
			for _, m := range r.JSON200.Items {
				total++
				if m.Status == client.MachineStatusReady && versionReached(m.K8sVersion, want) {
					done++
				}
			}
		}
		return fmt.Sprintf("%d/%d nodes ready on the new version", done, total), done == total, nil
	})
}

// versionReached reports whether an observed version ("v1.34.2" or
// "1.34.2") is the target, given as a minor ("1.34") or a full version.
func versionReached(observed, target string) bool {
	observed = strings.TrimPrefix(observed, "v")
	return observed != "" && (observed == target || strings.HasPrefix(observed, target+"."))
}
