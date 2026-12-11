package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// defaultWaitTimeout bounds --wait. Cluster creation normally takes minutes;
// half an hour covers a slow region without hanging a script forever.
const defaultWaitTimeout = 30 * time.Minute

// waitFlags adds --wait and --timeout to cmd.
func waitFlags(cmd *cobra.Command, wait *bool, timeout *time.Duration, what string) {
	cmd.Flags().BoolVar(wait, "wait", false, "wait until "+what)
	cmd.Flags().DurationVar(timeout, "timeout", defaultWaitTimeout, "how long --wait waits")
}

// poll calls step every pollInterval until it reports done, returns an
// error, or timeout passes. Each new status is printed once to stderr, so a
// script's stdout stays clean.
func (a *app) poll(ctx context.Context, what string, timeout time.Duration, step func(context.Context) (status string, done bool, err error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := ""
	for {
		status, done, err := step(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("gave up waiting for %s after %s (last status %q); the operation goes on in the background", what, timeout, last)
			}
			return err
		}
		if status != last {
			fmt.Fprintf(a.errOut, "%s: %s\n", what, status)
			last = status
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up waiting for %s after %s (last status %q); the operation goes on in the background", what, timeout, last)
		case <-time.After(a.pollInterval):
		}
	}
}

// confirm asks the user to type name before a delete. --yes skips it; without
// a terminal there is nobody to ask, so the command refuses.
func (a *app) confirm(yes bool, kind, name string) error {
	if yes {
		return nil
	}
	if !a.isTerminal() {
		return fmt.Errorf("refusing to delete %s %q without --yes (standard input is not a terminal)", kind, name)
	}
	fmt.Fprintf(a.errOut, "This deletes %s %q and everything on it. Type its name to confirm: ", kind, name)
	line, _ := bufio.NewReader(a.in).ReadString('\n')
	if strings.TrimSpace(line) != name {
		return errors.New("the name did not match; nothing was deleted")
	}
	return nil
}
