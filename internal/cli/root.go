// Package cli holds the norkeel commands.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/apiclient"
	"github.com/norkeel/aether-cli/internal/client"
	"github.com/norkeel/aether-cli/internal/config"
	"github.com/norkeel/aether-cli/internal/output"
)

// app is the state every command shares.
type app struct {
	version string
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
	getenv  func(string) string
	// isTerminal reports whether stdin is an interactive terminal.
	isTerminal func() bool
	// readSecret reads a line from the terminal without echoing it.
	readSecret func() (string, error)
	// pollInterval is how often --wait asks the API for news.
	pollInterval time.Duration

	flagEndpoint string
	flagOrg      string
	flagOutput   string

	cfgPath string
	file    config.File
	s       config.Settings
	api     *client.ClientWithResponses
	org     uuid.UUID
}

// Execute runs the CLI and returns the process exit code.
func Execute(version string, args []string, in io.Reader, out, errOut io.Writer) int {
	a := &app{version: version, in: in, out: out, errOut: errOut, getenv: os.Getenv,
		isTerminal: stdinIsTerminal, readSecret: readTerminalSecret, pollInterval: 5 * time.Second}
	return a.run(args)
}

func (a *app) run(args []string) int {
	root := a.rootCmd()
	root.SetArgs(args)
	root.SetIn(a.in)
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	// Ctrl-C cancels the request in flight (and any --wait) instead of
	// killing the process mid-write.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(a.errOut, "Error:", err)
		return 1
	}
	return 0
}

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "norkeel",
		Short: "Manage Norkeel clusters, node pools and kubeconfigs",
		Long: `norkeel manages Norkeel Kubernetes clusters from a terminal or a script,
over the same API the Bridge and the Terraform provider use.

Start with: norkeel auth login`,
		SilenceUsage:      true,
		SilenceErrors:     true,
		Version:           a.version,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return a.setup() },
	}
	root.SetVersionTemplate("norkeel {{.Version}}\n")
	pf := root.PersistentFlags()
	pf.StringVar(&a.flagEndpoint, "endpoint", "", "API base URL (default "+config.DefaultEndpoint+"; env "+config.EnvEndpoint+")")
	pf.StringVar(&a.flagOrg, "org", "", "organization id or slug (env "+config.EnvOrg+")")
	pf.StringVarP(&a.flagOutput, "output", "o", "table", "output format: table, json or yaml")
	root.AddCommand(a.authCmd(), a.orgsCmd(), a.regionsCmd(), a.versionsCmd(),
		a.clustersCmd(), a.nodePoolsCmd(), a.networkCmd(), a.kubeconfigCmd())
	return root
}

// setup loads the settings file and resolves the settings. It makes no request.
func (a *app) setup() error {
	if !output.Valid(a.flagOutput) {
		return fmt.Errorf("--output must be one of %s", strings.Join(output.Formats, ", "))
	}
	p, err := config.Path(a.getenv)
	if err != nil {
		return err
	}
	a.cfgPath = p
	if a.file, err = config.Load(p); err != nil {
		return err
	}
	a.s = config.Resolve(a.flagEndpoint, a.flagOrg, a.getenv, a.file)
	return nil
}

func (a *app) userAgent() string { return "norkeel-cli/" + a.version }

// client returns the API client; it needs a token.
func (a *app) client() (*client.ClientWithResponses, error) {
	if a.api != nil {
		return a.api, nil
	}
	if a.s.Token == "" {
		return nil, errors.New("not signed in: run `norkeel auth login`, or set " + config.EnvToken)
	}
	c, err := apiclient.New(a.s.Endpoint, a.s.Token, a.userAgent())
	if err != nil {
		return nil, err
	}
	a.api = c
	return c, nil
}

// orgID resolves the organization: --org / env / settings file (an id or a
// slug), or the token's only organization.
func (a *app) orgID(ctx context.Context) (uuid.UUID, error) {
	if a.org != uuid.Nil {
		return a.org, nil
	}
	if id, err := uuid.Parse(a.s.OrganizationID); err == nil {
		a.org = id
		return id, nil
	}
	orgs, err := a.listOrgs(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	if want := a.s.OrganizationID; want != "" {
		for _, o := range orgs {
			if o.Slug == want {
				a.org = o.Id
				return o.Id, nil
			}
		}
		return uuid.Nil, fmt.Errorf("no organization %q for this token; see `norkeel orgs list`", want)
	}
	switch len(orgs) {
	case 1:
		a.org = orgs[0].Id
		return a.org, nil
	case 0:
		return uuid.Nil, errors.New("this token sees no organization")
	}
	return uuid.Nil, errors.New("this token sees several organizations: pick one with --org, or `norkeel orgs use <slug>`")
}

func (a *app) listOrgs(ctx context.Context) ([]client.Organization, error) {
	c, err := a.client()
	if err != nil {
		return nil, err
	}
	var all []client.Organization
	var cursor *client.Cursor
	for {
		r, err := c.ListOrganizationsWithResponse(ctx, &client.ListOrganizationsParams{Cursor: cursor})
		if err := check(r, err, 200); err != nil {
			return nil, err
		}
		all = append(all, r.JSON200.Items...)
		if cursor, err = nextCursor(r.JSON200.NextCursor); err != nil || cursor == nil {
			return all, err
		}
	}
}

// check returns nil when a generated client call succeeded with one of the
// wanted statuses, and the call's error or an *apiclient.Error otherwise.
// Every generated response has HTTPResponse and Body fields; reading them by
// reflection keeps each call site to one line.
func check(r any, err error, want ...int) error {
	if err != nil {
		return err
	}
	v := reflect.ValueOf(r)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return errors.New("no response from the API")
		}
		v = v.Elem()
	}
	hr, _ := v.FieldByName("HTTPResponse").Interface().(*http.Response)
	b, _ := v.FieldByName("Body").Interface().([]byte)
	return apiclient.Check(hr, b, nil, want...)
}

func nextCursor(s *string) (*client.Cursor, error) {
	if s == nil || *s == "" {
		return nil, nil
	}
	id, err := uuid.Parse(*s)
	if err != nil {
		return nil, fmt.Errorf("the API returned a next_cursor that is not a UUID: %q", *s)
	}
	return &id, nil
}

func (a *app) print(data any, t output.Table) error {
	return output.Print(a.out, a.flagOutput, data, t)
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
