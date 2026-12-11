package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norkeel/aether-cli/internal/apiclient"
)

// defaultWaitTimeout bounds --wait. Cluster creation normally takes minutes;
// half an hour covers a slow region without hanging a script forever.
const defaultWaitTimeout = 30 * time.Minute

// waitOpts are the --wait and --timeout flags.
type waitOpts struct {
	on      bool
	timeout time.Duration
}

// waitFlags adds --wait and --timeout to cmd. A --timeout that is not
// positive is refused before the command sends anything: the wait would give
// up at once, after the change had already been requested.
func waitFlags(cmd *cobra.Command, w *waitOpts, what string) {
	cmd.Flags().BoolVar(&w.on, "wait", false, "wait until "+what)
	cmd.Flags().DurationVar(&w.timeout, "timeout", defaultWaitTimeout, "how long --wait waits")
	prev := cmd.PreRunE
	cmd.PreRunE = func(c *cobra.Command, args []string) error {
		if w.on && w.timeout <= 0 {
			return fmt.Errorf("--timeout must be positive, got %s", w.timeout)
		}
		if prev != nil {
			return prev(c, args)
		}
		return nil
	}
}

// poll calls step every pollInterval until it reports done, returns an
// error, or timeout passes. Each new status is printed once to stderr, so a
// script's stdout stays clean.
func (a *app) poll(parent context.Context, what string, timeout time.Duration, step func(context.Context) (status string, done bool, err error)) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	last := ""
	for {
		status, done, err := step(ctx)
		// Judge by the wait's own context, not the error: an HTTP client
		// timeout on one request also matches context.DeadlineExceeded, and
		// must not be reported as the whole wait running out.
		if err != nil && ctx.Err() == nil {
			return err
		}
		if err == nil {
			if status != last {
				fmt.Fprintf(a.errOut, "%s: %s\n", what, status)
				last = status
			}
			if done {
				return nil
			}
			select {
			case <-ctx.Done():
			case <-time.After(a.pollInterval):
				continue
			}
		}
		if err := parent.Err(); err != nil {
			return fmt.Errorf("stopped waiting for %s (last status %q); the operation goes on in the background: %w", what, last, err)
		}
		return fmt.Errorf("gave up waiting for %s after %s (last status %q); the operation goes on in the background", what, timeout, last)
	}
}

// waitGone polls get until the API answers 404. A teardown that reads
// "failed" will not reach 404, so it ends the wait with its message instead
// of polling until the timeout.
func (a *app) waitGone(ctx context.Context, what string, timeout time.Duration, get func(context.Context) (status, message string, err error)) error {
	return a.poll(ctx, what, timeout, func(ctx context.Context) (string, bool, error) {
		status, message, err := get(ctx)
		switch {
		case apiclient.IsNotFound(err):
			return "deleted", true, nil
		case err == nil && status == "failed":
			return "", false, fmt.Errorf("%s is failed: %s", what, message)
		}
		return status, false, err
	})
}

// confirm asks the user to type name before a delete. --yes skips it; without
// a terminal there is nobody to ask, so the command refuses.
func (a *app) confirm(ctx context.Context, yes bool, kind, name string) error {
	if yes {
		return nil
	}
	if !a.isTerminal() {
		return fmt.Errorf("refusing to delete %s %q without --yes (standard input is not a terminal)", kind, name)
	}
	fmt.Fprintf(a.errOut, "This deletes %s %q and everything on it. Type its name to confirm: ", kind, name)
	line, _ := a.readLine(ctx)
	if ctx.Err() != nil {
		fmt.Fprintln(a.errOut)
		return fmt.Errorf("interrupted; nothing was deleted: %w", ctx.Err())
	}
	if strings.TrimSpace(line) != name {
		return errors.New("the name did not match; nothing was deleted")
	}
	return nil
}
