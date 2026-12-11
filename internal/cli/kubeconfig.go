package cli

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/apiclient"
	"github.com/norkeel/aether-cli/internal/config"
)

func (a *app) kubeconfigCmd() *cobra.Command {
	var (
		file   string
		viaAPI bool
	)
	cmd := &cobra.Command{
		Use:   "kubeconfig <cluster>",
		Short: "Download a kubeconfig for a cluster",
		Long: `Download a kubeconfig for a cluster and print it, or save it with -f.

A private cluster is reached through the Norkeel API: the file points
kubectl at the API and carries a new token pinned to this cluster (it
expires after 90 days by default, and is listed and revocable in the Bridge
under API tokens). Each download mints a new token.

A cluster with a public endpoint gets its admin kubeconfig, which talks to
the cluster directly. Use --via-api to go through the Norkeel API instead.

Either way the cluster's authorized networks apply: see  norkeel network.

  norkeel kubeconfig my-cluster -f ~/.kube/my-cluster.yaml
  KUBECONFIG=~/.kube/my-cluster.yaml kubectl get nodes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			t, err := a.resolveCluster(ctx, args[0])
			if err != nil {
				return err
			}
			cl := t.cluster
			// The raw calls, not the WithResponse ones: the generated parser
			// decodes the YAML body into a Go string and fails on every real
			// kubeconfig, which is a mapping.
			get := t.c.GetKubeconfig
			if viaAPI || endpointKind(cl) == "private" {
				get = t.c.GetProxyKubeconfig
			}
			hr, err := get(ctx, t.org, cl.Id)
			if err != nil {
				return err
			}
			defer hr.Body.Close()
			// Read one byte past the cap so an oversized answer is refused
			// rather than saved truncated.
			const maxKubeconfig = 1 << 20
			body, err := io.ReadAll(io.LimitReader(hr.Body, maxKubeconfig+1))
			if err != nil {
				return err
			}
			if len(body) > maxKubeconfig {
				return fmt.Errorf("the kubeconfig for %s is larger than %d bytes; refusing to save it truncated", cl.Name, maxKubeconfig)
			}
			if err := apiclient.Check(hr, body, 200); err != nil {
				return err
			}
			if len(body) == 0 {
				return fmt.Errorf("the API returned an empty kubeconfig for %s", cl.Name)
			}
			if id := hr.Header.Get("X-Norkeel-Token-Id"); id != "" {
				fmt.Fprintf(a.errOut, "Minted token %s for this file (revoke it in the Bridge under API tokens).\n", id)
			}
			if file == "" {
				_, err := a.out.Write(body)
				return err
			}
			if err := config.WritePrivate(file, body); err != nil {
				return err
			}
			fmt.Fprintf(a.errOut, "Saved %s (mode 0600). Try: KUBECONFIG=%s kubectl get nodes\n", file, file)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "save to this file (mode 0600) instead of printing")
	f.BoolVar(&viaAPI, "via-api", false, "go through the Norkeel API even for a public cluster")
	return cmd
}
