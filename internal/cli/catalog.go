package cli

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/apiclient"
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
				t.Rows = append(t.Rows, []string{o.Id.String(), o.Slug, o.Name, str(o.Plan), def})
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
			for _, o := range orgs {
				if o.Id.String() == args[0] || o.Slug == args[0] {
					f := a.file
					f.OrganizationID = o.Id.String()
					if err := config.Save(a.cfgPath, f); err != nil {
						return err
					}
					fmt.Fprintf(a.out, "Default organization: %s (%s)\n", o.Name, o.Slug)
					return nil
				}
			}
			return fmt.Errorf("no organization %q for this token; see `norkeel orgs list`", args[0])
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
			c, err := a.client()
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
			c, err := apiclient.New(a.s.Endpoint, a.s.Token, a.userAgent())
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

// resolveCluster finds a cluster by id or by exact name.
func (a *app) resolveCluster(cmd *cobra.Command, ref string) (*client.ClientWithResponses, uuid.UUID, client.Cluster, error) {
	ctx := cmd.Context()
	c, err := a.client()
	if err != nil {
		return nil, uuid.Nil, client.Cluster{}, err
	}
	org, err := a.orgID(ctx)
	if err != nil {
		return nil, uuid.Nil, client.Cluster{}, err
	}
	if id, perr := uuid.Parse(ref); perr == nil {
		r, err := c.GetClusterWithResponse(ctx, org, id)
		if err := check(r, err, 200); err != nil {
			return nil, uuid.Nil, client.Cluster{}, err
		}
		return c, org, *r.JSON200, nil
	}
	all, err := a.listClusters(cmd, nil)
	if err != nil {
		return nil, uuid.Nil, client.Cluster{}, err
	}
	var found []client.Cluster
	for _, cl := range all {
		if cl.Name == ref {
			found = append(found, cl)
		}
	}
	switch len(found) {
	case 1:
		return c, org, found[0], nil
	case 0:
		return nil, uuid.Nil, client.Cluster{}, fmt.Errorf("no cluster named %q; see `norkeel clusters list`", ref)
	}
	return nil, uuid.Nil, client.Cluster{}, fmt.Errorf("%d clusters are named %q; use the cluster id instead", len(found), ref)
}

func (a *app) listClusters(cmd *cobra.Command, status *client.ClusterStatus) ([]client.Cluster, error) {
	ctx := cmd.Context()
	c, err := a.client()
	if err != nil {
		return nil, err
	}
	org, err := a.orgID(ctx)
	if err != nil {
		return nil, err
	}
	var all []client.Cluster
	var cursor *client.Cursor
	for {
		r, err := c.ListClustersWithResponse(ctx, org, &client.ListClustersParams{Cursor: cursor, Status: status})
		if err := check(r, err, 200); err != nil {
			return nil, err
		}
		all = append(all, r.JSON200.Items...)
		if cursor, err = nextCursor(r.JSON200.NextCursor); err != nil || cursor == nil {
			return all, err
		}
	}
}
