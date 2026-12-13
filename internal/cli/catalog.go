package cli

import (
	"cmp"
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/config"
	"github.com/norkeel/aether-cli/internal/output"
)

func (a *app) orgsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "orgs", Aliases: []string{"org", "organizations"}, Short: "List organizations and pick the default"}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the organizations the token sees",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			orgs, err := a.listOrgs(cmd.Context())
			if err != nil {
				return err
			}
			t := output.Table{Header: []string{"ID", "SLUG", "NAME", "PLAN", "DEFAULT"}}
			for _, o := range orgs {
				def := ""
				if a.s.OrganizationID == o.Id.String() || a.s.OrganizationID == o.Slug {
					def = "*"
				}
				t.Rows = append(t.Rows, []string{o.Id.String(), o.Slug, o.Name, deref(o.Plan), def})
			}
			return a.print(orgs, t)
		},
	}, &cobra.Command{
		Use:   "use <id-or-slug>",
		Short: "Save the default organization for later commands",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			orgs, err := a.listOrgs(cmd.Context())
			if err != nil {
				return err
			}
			o, err := findOrg(orgs, args[0])
			if err != nil {
				return err
			}
			// The saved organization belongs to the saved endpoint (see
			// config.Resolve): never pair this endpoint's organization with
			// another endpoint's saved token.
			f := a.file
			if !config.SameEndpoint(cmp.Or(f.Endpoint, config.DefaultEndpoint), a.s.Endpoint) {
				if f.Token != "" {
					return fmt.Errorf("the saved token is for %s, not %s; sign in there first with: norkeel --endpoint %s auth login", cmp.Or(f.Endpoint, config.DefaultEndpoint), a.s.Endpoint, a.s.Endpoint)
				}
				f.Endpoint = a.s.Endpoint
			}
			f.OrganizationID = o.Id.String()
			if err := config.Save(a.cfgPath, f); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Default organization: %s (%s)\n", o.Name, o.Slug)
			return nil
		},
	})
	return cmd
}

func (a *app) regionsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "regions",
		Short: "List regions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Public endpoint: no token needed.
			c, err := a.apiClient()
			if err != nil {
				return err
			}
			r, err := c.ListRegionsWithResponse(cmd.Context())
			if err := check(r, err, 200); err != nil {
				return err
			}
			t := output.Table{Header: []string{"ID", "NAME", "LOCATION", "AVAILABLE"}}
			for _, x := range r.JSON200.Items {
				t.Rows = append(t.Rows, []string{x.Id, x.Name, x.Location, yesNo(x.Available)})
			}
			return a.print(r.JSON200.Items, t)
		},
	}
}

func (a *app) versionsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "versions",
		Short: "List the Kubernetes versions a cluster can be created on or upgraded to",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Public endpoint: no token needed.
			c, err := a.apiClient()
			if err != nil {
				return err
			}
			r, err := c.ListK8sVersionsWithResponse(cmd.Context())
			if err := check(r, err, 200); err != nil {
				return err
			}
			if len(r.JSON200.Items) == 0 {
				fmt.Fprintln(a.errOut, "No version is offered right now; cluster creation will fail until the list fills. Try again shortly.")
			}
			t := output.Table{Header: []string{"VERSION", "PATCH", "LABEL"}}
			for _, v := range r.JSON200.Items {
				t.Rows = append(t.Rows, []string{v.Version, v.Patch, string(v.Label)})
			}
			return a.print(r.JSON200.Items, t)
		},
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// target is a resolved cluster plus the client and organization to call it with.
type target struct {
	c       *client.ClientWithResponses
	org     uuid.UUID
	cluster client.Cluster
}

// resolveCluster finds a cluster by id or by exact name.
func (a *app) resolveCluster(ctx context.Context, ref string) (target, error) {
	c, org, err := a.scope(ctx)
	if err != nil {
		return target{}, err
	}
	if id, perr := uuid.Parse(ref); perr == nil {
		r, err := c.GetClusterWithResponse(ctx, org, id)
		if err := check(r, err, 200); err != nil {
			return target{}, err
		}
		return target{c, org, *r.JSON200}, nil
	}
	all, err := a.listClusters(ctx, nil)
	if err != nil {
		return target{}, err
	}
	var found []client.Cluster
	for _, cl := range all {
		if cl.Name == ref {
			found = append(found, cl)
		}
	}
	switch len(found) {
	case 1:
		return target{c, org, found[0]}, nil
	case 0:
		return target{}, fmt.Errorf("no cluster named %q; see `norkeel clusters list`", ref)
	}
	return target{}, fmt.Errorf("%d clusters are named %q; use the cluster id instead", len(found), ref)
}

func (a *app) listClusters(ctx context.Context, status *client.ClusterStatus) ([]client.Cluster, error) {
	c, org, err := a.scope(ctx)
	if err != nil {
		return nil, err
	}
	return paginate(func(cursor *client.Cursor) ([]client.Cluster, *string, error) {
		r, err := c.ListClustersWithResponse(ctx, org, &client.ListClustersParams{Cursor: cursor, Limit: &pageSize, Status: status})
		if err := check(r, err, 200); err != nil {
			return nil, nil, err
		}
		return r.JSON200.Items, r.JSON200.NextCursor, nil
	})
}
