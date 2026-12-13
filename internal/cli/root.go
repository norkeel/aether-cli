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
	// readSecret reads a line from the terminal without echoing it, giving
	// up when the context is cancelled.
	readSecret func(context.Context) (string, error)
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

// apiClient returns the API client, built once from the settings. It sends
// the token when there is one; public endpoints need none.
func (a *app) apiClient() (*client.ClientWithResponses, error) {
	if a.api == nil {
		c, err := apiclient.New(a.s.Endpoint, a.s.Token, a.userAgent())
		if err != nil {
			return nil, err
		}
		a.api = c
	}
	return a.api, nil
}

// client returns the API client for calls that need a token.
func (a *app) client() (*client.ClientWithResponses, error) {
	if a.s.Token == "" {
		msg := "not signed in: run `norkeel auth login`, or set " + config.EnvToken
		if a.s.SavedEndpoint != "" {
			msg += fmt.Sprintf(" (the saved token is for %s, not %s)", a.s.SavedEndpoint, a.s.Endpoint)
		}
		return nil, errors.New(msg)
	}
	return a.apiClient()
}

// scope returns the client and organization an organization's call needs.
func (a *app) scope(ctx context.Context) (*client.ClientWithResponses, uuid.UUID, error) {
	c, err := a.client()
	if err != nil {
		return nil, uuid.Nil, err
	}
	org, err := a.orgID(ctx)
	return c, org, err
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
		o, err := findOrg(orgs, want)
		a.org = o.Id
		return o.Id, err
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

// findOrg picks an organization by id or slug.
func findOrg(orgs []client.Organization, ref string) (client.Organization, error) {
	for _, o := range orgs {
		if o.Id.String() == ref || o.Slug == ref {
			return o, nil
		}
	}
	return client.Organization{}, fmt.Errorf("no organization %q for this token; see `norkeel orgs list`", ref)
}

func (a *app) listOrgs(ctx context.Context) ([]client.Organization, error) {
	c, err := a.client()
	if err != nil {
		return nil, err
	}
	return paginate(func(cursor *client.Cursor) ([]client.Organization, *string, error) {
		r, err := c.ListOrganizationsWithResponse(ctx, &client.ListOrganizationsParams{Cursor: cursor, Limit: &pageSize})
		if err := check(r, err, 200); err != nil {
			return nil, nil, err
		}
		return r.JSON200.Items, r.JSON200.NextCursor, nil
	})
}

// pageSize is the largest page the API serves, to keep round trips down.
var pageSize client.Limit = 100

// paginate collects every page of a list endpoint. An empty result is an empty
// slice, not nil, so -o json prints [] rather than null.
func paginate[T any](fetch func(*client.Cursor) ([]T, *string, error)) ([]T, error) {
	all := []T{}
	var cursor *client.Cursor
	for {
		items, next, err := fetch(cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if cursor, err = nextCursor(next); err != nil || cursor == nil {
			return all, err
		}
	}
}

// check returns nil when a generated client call succeeded with one of the
// wanted statuses, and the call's error or an *apiclient.Error otherwise.
// Every generated response has HTTPResponse and Body fields; reading them by
// reflection keeps each call site to one line (the generated getters expose
// no headers, and the error needs X-Request-ID).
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
	if err := apiclient.Check(hr, b, want...); err != nil {
		return err
	}
	// The generated parser fills JSON<status> only when the body is JSON. A
	// wanted status with any other body (an HTML page from a proxy, or a web
	// app at the endpoint) would leave it nil for the caller to dereference.
	if f := v.FieldByName(fmt.Sprintf("JSON%d", hr.StatusCode)); f.IsValid() && f.Kind() == reflect.Pointer && f.IsNil() {
		return fmt.Errorf("the API answered HTTP %d without a JSON body (Content-Type %q); check that the endpoint is the Norkeel API", hr.StatusCode, hr.Header.Get("Content-Type"))
	}
	return nil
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

// printObject prints one object: data as JSON or YAML, or the label/value
// pairs for the table format.
func (a *app) printObject(data any, pairs func() [][2]string) error {
	if a.flagOutput != "table" {
		return a.print(data, output.Table{})
	}
	return output.Fields(a.out, pairs())
}

// deref is *p, or the zero value for a nil p: an omitted optional field.
func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
