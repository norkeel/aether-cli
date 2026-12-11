package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/norkeel/aether-cli/internal/apiclient"
	"github.com/norkeel/aether-cli/internal/config"
	"github.com/norkeel/aether-cli/internal/output"
)

func stdinIsTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

func readTerminalSecret() (string, error) {
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	return string(b), err
}

func (a *app) authCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "auth", Short: "Sign in with an API token, sign out, or show the sign-in"}
	cmd.AddCommand(a.authLoginCmd(), a.authLogoutCmd(), a.authStatusCmd())
	return cmd
}

func (a *app) authLoginCmd() *cobra.Command {
	var withToken bool
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in with an API token from the Bridge",
		Long: `Sign in with an API token. Create one in the Bridge under Settings → API Tokens.

The token is checked against the API, then saved in the settings file
(mode 0600). With --with-token the token is read from standard input, for
scripts:  norkeel auth login --with-token < token.txt

When the token sees exactly one organization, it becomes the default.
--endpoint is saved too, so  norkeel --endpoint https://dev.api.norkeel.com auth login
signs in to dev.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token, err := a.readToken(withToken)
			if err != nil {
				return err
			}
			c, err := apiclient.New(a.s.Endpoint, token, a.userAgent())
			if err != nil {
				return err
			}
			a.api, a.s.Token = c, token
			orgs, err := a.listOrgs(cmd.Context())
			if err != nil {
				return fmt.Errorf("the token was not accepted by %s: %w", a.s.Endpoint, err)
			}
			f := a.file
			f.Token = token
			if a.flagEndpoint != "" {
				f.Endpoint = a.flagEndpoint
			}
			if a.flagOrg != "" {
				f.OrganizationID = a.flagOrg
			} else if len(orgs) == 1 {
				f.OrganizationID = orgs[0].Id.String()
			}
			if err := config.Save(a.cfgPath, f); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Signed in to %s. The token sees %d organization(s).\n", a.s.Endpoint, len(orgs))
			if len(orgs) == 1 {
				fmt.Fprintf(a.out, "Organization: %s (%s)\n", orgs[0].Name, orgs[0].Slug)
			} else if f.OrganizationID == "" {
				fmt.Fprintln(a.out, "Pick one with: norkeel orgs use <slug>")
			}
			if a.getenv(config.EnvToken) != "" {
				fmt.Fprintf(a.errOut, "Note: %s is set and takes precedence over the saved token.\n", config.EnvToken)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&withToken, "with-token", false, "read the token from standard input")
	return cmd
}

func (a *app) readToken(fromStdin bool) (string, error) {
	var token string
	switch {
	case fromStdin || !a.isTerminal():
		line, err := bufio.NewReader(a.in).ReadString('\n')
		if err != nil && line == "" {
			return "", errors.New("no token on standard input")
		}
		token = line
	default:
		fmt.Fprint(a.errOut, "API token (from the Bridge, Settings → API Tokens): ")
		t, err := a.readSecret()
		fmt.Fprintln(a.errOut)
		if err != nil {
			return "", err
		}
		token = t
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", errors.New("the token is empty")
	}
	return token, nil
}

func (a *app) authLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove the saved token (it stays valid until revoked in the Bridge)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if a.file.Token == "" {
				fmt.Fprintln(a.out, "No token is saved.")
				return nil
			}
			f := a.file
			f.Token = ""
			if err := config.Save(a.cfgPath, f); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Removed the saved token from %s.\nThe token itself is still valid: revoke it in the Bridge under Settings → API Tokens if it is no longer needed.\n", a.cfgPath)
			return nil
		},
	}
}

func (a *app) authStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the endpoint, where the token comes from, and the organization",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pairs := [][2]string{{"Endpoint", a.s.Endpoint}, {"Settings file", a.cfgPath}}
			if a.s.Token == "" {
				pairs = append(pairs, [2]string{"Token", "none (run `norkeel auth login`)"})
				return output.Fields(a.out, pairs)
			}
			pairs = append(pairs, [2]string{"Token", maskToken(a.s.Token) + " from " + a.s.TokenSource})
			id, err := a.orgID(cmd.Context())
			if err != nil {
				pairs = append(pairs, [2]string{"Organization", err.Error()})
				_ = output.Fields(a.out, pairs)
				return err
			}
			r, err := a.api.GetOrganizationWithResponse(cmd.Context(), id)
			if err := check(r, err, 200); err != nil {
				return err
			}
			pairs = append(pairs, [2]string{"Organization", fmt.Sprintf("%s (%s, %s)", r.JSON200.Name, r.JSON200.Slug, r.JSON200.Id)})
			return output.Fields(a.out, pairs)
		},
	}
}

// maskToken shows a token's prefix only: enough to tell two tokens apart in
// the Bridge's list, not enough to use.
func maskToken(t string) string {
	if len(t) <= 12 {
		return "****"
	}
	return t[:12] + "…"
}
