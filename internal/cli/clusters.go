package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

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
		plan := str(c.PlanSlug)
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
	plan := str(c.PlanSlug)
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
	if m := str(c.StatusMessage); m != "" {
		pairs = append(pairs, [2]string{"Status message", m})
	}
	pairs = append(pairs,
		[2]string{"API endpoint", endpointKind(c)},
		[2]string{"Server", str(c.Endpoint)},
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
	before := str(cl.ObservedKubernetesVersion)
	ambiguous := versionReached(before, wantVersion)
	sawChange := false
	err := a.poll(ctx, "cluster "+cl.Name, timeout, func(ctx context.Context) (string, bool, error) {
		r, err := t.c.GetClusterWithResponse(ctx, t.org, cl.Id)
		if err := check(r, err, 200); err != nil {
			return "", false, err
		}
		cl = *r.JSON200
		switch cl.Status {
		case client.ClusterStatusRunning:
			observed := str(cl.ObservedKubernetesVersion)
			reached := versionReached(observed, wantVersion) && (!ambiguous || sawChange || observed != before)
			done := wantVersion == "" || reached || (cl.ObservedKubernetesVersion == nil && sawChange)
			return string(cl.Status), done, nil
		case client.ClusterStatusFailed, client.ClusterStatusDegraded, client.ClusterStatusDeleting:
			return "", false, fmt.Errorf("cluster %s is %s: %s", cl.Name, cl.Status, str(cl.StatusMessage))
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
			if e := str(r.JSON202.WorkersError); e != "" {
				fmt.Fprintf(a.errOut, "Warning: some node pools were not updated yet: %s\n", e)
			}
			if wait.on {
				t.cluster = cl
				if cl, err = a.waitCluster(ctx, t, wait.timeout, to); err != nil {
					return err
				}
			}
			return a.printCluster(cl)
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "target version, e.g. 1.34 (see `norkeel versions`)")
	_ = cmd.MarkFlagRequired("to")
	waitFlags(cmd, &wait, "the cluster is running again")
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
			return a.waitGone(ctx, "cluster "+cl.Name, wait.timeout, func(ctx context.Context) (string, error) {
				r, err := t.c.GetClusterWithResponse(ctx, t.org, cl.Id)
				if err := check(r, err, 200); err != nil {
					return "", err
				}
				// A teardown that failed will not reach 404: say so now
				// instead of polling until --timeout.
				if r.JSON200.Status == client.ClusterStatusFailed {
					return "", fmt.Errorf("cluster %s is %s: %s", cl.Name, r.JSON200.Status, str(r.JSON200.StatusMessage))
				}
				return string(r.JSON200.Status), nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	waitFlags(cmd, &wait, "the cluster is gone")
	return cmd
}

// versionReached reports whether an observed version ("v1.34.2" or
// "1.34.2") is the target, given as a minor ("1.34") or a full version.
func versionReached(observed, target string) bool {
	observed = strings.TrimPrefix(observed, "v")
	return observed != "" && (observed == target || strings.HasPrefix(observed, target+"."))
}
