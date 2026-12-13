package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/config"
)

func stdinIsTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// readTerminalSecret reads a line from the terminal without echoing it. Ctrl-C
// cancels ctx rather than killing the process (see app.run), so the prompt
// gives up on ctx and puts the terminal's echo back itself.
func readTerminalSecret(ctx context.Context) (string, error) {
	fd := int(os.Stdin.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, state) //nolint:errcheck // best effort; ReadPassword restores on success too
	return readInterruptibly(ctx, func() (string, error) {
		b, err := term.ReadPassword(fd)
		return string(b), err
	})
}

// readInterruptibly runs read, a blocking read of a prompt's answer, and gives
// up when ctx is cancelled. Ctrl-C only cancels the context (see app.run), so
// a plain blocking read would ignore it until Enter is pressed.
func readInterruptibly(ctx context.Context, read func() (string, error)) (string, error) {
	type result struct {
		s   string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		s, err := read()
		ch <- result{s, err}
	}()
	select {
	case r := <-ch:
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return r.s, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// readLine reads one line of standard input, giving up when ctx is cancelled.
func (a *app) readLine(ctx context.Context) (string, error) {
	return readInterruptibly(ctx, func() (string, error) { return bufio.NewReader(a.in).ReadString('\n') })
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
The token is saved with the endpoint it was checked against and is only
sent there, so  norkeel --endpoint https://dev.api.norkeel.com auth login
signs in to dev.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token, err := a.readToken(cmd.Context(), withToken)
			if err != nil {
				return err
			}
			a.s.Token = token
			orgs, err := a.listOrgs(cmd.Context())
			if err != nil {
				return fmt.Errorf("the token was not accepted by %s: %w", a.s.Endpoint, err)
			}
			// The token is saved with the endpoint it was checked against,
			// and is only used for that endpoint.
			f := config.File{Endpoint: a.s.Endpoint, Token: token}
			switch {
			case a.flagOrg != "":
				o, err := findOrg(orgs, a.flagOrg)
				if err != nil {
					return err
				}
				f.OrganizationID = o.Id.String()
			case len(orgs) == 1:
				f.OrganizationID = orgs[0].Id.String()
			case config.SameEndpoint(cmp.Or(a.file.Endpoint, config.DefaultEndpoint), a.s.Endpoint):
				// Keep the saved default only if the new token sees it.
				if _, err := findOrg(orgs, a.file.OrganizationID); err == nil {
					f.OrganizationID = a.file.OrganizationID
				}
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

func (a *app) readToken(ctx context.Context, fromStdin bool) (string, error) {
	var token string
	switch {
	case fromStdin || !a.isTerminal():
		if !fromStdin {
			// Without a terminal there is no prompt to show; say what the
			// command is waiting for rather than hanging silently.
			fmt.Fprintln(a.errOut, "Standard input is not a terminal: reading the API token from it.")
		}
		line, err := a.readLine(ctx)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil && line == "" {
			return "", errors.New("no token on standard input")
		}
		token = line
	default:
		fmt.Fprint(a.errOut, "API token (from the Bridge, Settings → API Tokens): ")
		t, err := a.readSecret(ctx)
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
			if a.s.SavedEndpoint != "" {
				fmt.Fprintf(a.out, "No token is saved for %s (the saved token is for %s; run logout with --endpoint %s to remove it).\n", a.s.Endpoint, a.s.SavedEndpoint, a.s.SavedEndpoint)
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
		Long: `Show the endpoint, where the token comes from, and the organization.
It exits non-zero when there is no token for the endpoint, so a script can
check  norkeel auth status >/dev/null  before it runs other commands.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st := struct {
				Endpoint     string               `json:"endpoint"`
				SettingsFile string               `json:"settings_file"`
				Token        string               `json:"token,omitempty"`
				TokenSource  string               `json:"token_source,omitempty"`
				Organization *client.Organization `json:"organization,omitempty"`
			}{Endpoint: a.s.Endpoint, SettingsFile: a.cfgPath}
			var orgErr error
			pairs := func() [][2]string {
				p := [][2]string{{"Endpoint", st.Endpoint}, {"Settings file", st.SettingsFile}}
				switch {
				case st.Token != "":
					p = append(p, [2]string{"Token", st.Token + " from " + st.TokenSource})
				case a.s.SavedEndpoint != "":
					p = append(p, [2]string{"Token", "none for this endpoint (the saved token is for " + a.s.SavedEndpoint + ")"})
				default:
					p = append(p, [2]string{"Token", "none (run `norkeel auth login`)"})
				}
				switch o := st.Organization; {
				case o != nil:
					p = append(p, [2]string{"Organization", fmt.Sprintf("%s (%s, %s)", o.Name, o.Slug, o.Id)})
				case orgErr != nil && a.s.OrganizationID != "":
					// The organization asked for is the likeliest culprit.
					p = append(p, [2]string{"Organization", a.s.OrganizationID + " (could not be read: see the error)"})
				}
				return p
			}
			if a.s.Token != "" {
				st.Token, st.TokenSource = maskToken(a.s.Token), a.s.TokenSource
				st.Organization, orgErr = a.currentOrg(cmd.Context())
			}
			// Print what is known even when the organization lookup failed:
			// the endpoint, the token and the organization asked for are the
			// first things to check then. The lookup's error is the one to
			// report; a print error only matters when there is none.
			printErr := a.printObject(st, pairs)
			if a.s.Token == "" {
				noToken := errors.New("not signed in")
				if a.s.SavedEndpoint != "" {
					noToken = fmt.Errorf("not signed in to %s (the saved token is for %s)", a.s.Endpoint, a.s.SavedEndpoint)
				}
				return cmp.Or(printErr, noToken)
			}
			return cmp.Or(orgErr, printErr)
		},
	}
}

// currentOrg fetches the organization the settings resolve to.
func (a *app) currentOrg(ctx context.Context) (*client.Organization, error) {
	c, id, err := a.scope(ctx)
	if err != nil {
		return nil, err
	}
	r, err := c.GetOrganizationWithResponse(ctx, id)
	if err := check(r, err, 200); err != nil {
		return nil, err
	}
	return r.JSON200, nil
}

// maskToken shows the same non-secret prefix the Bridge lists a token by
// ("norkeel_" and 8 more characters, as the API mints it), so the two can be
// matched. A token not in that form (norkeel_ or, from before the rename,
// aether_, then hex), or too short for those 8 characters to be a small part
// of it, is not shown at all: anything else, such as a JWT, could carry
// secret characters before its first underscore.
func maskToken(t string) string {
	const shown = 8
	brand, rest, ok := strings.Cut(t, "_")
	if !ok || (brand != "norkeel" && brand != "aether") || len(rest) < 4*shown ||
		strings.TrimLeft(rest, "0123456789abcdefABCDEF") != "" {
		return "****"
	}
	return brand + "_" + rest[:shown] + "…"
}
