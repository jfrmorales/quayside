// Command quayside deploys plain docker compose projects from git.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jfrmorales/quayside/internal/config"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

// Exit codes, see docs/design.md.
const (
	exitFailed   = 1 // the operation failed
	exitRejected = 3 // rejected before any change: unknown project, hold, invalid config
)

// exitError makes a command finish with a specific exit code.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

func main() {
	env, err := config.CurrentEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "quayside:", err)
		os.Exit(exitFailed)
	}
	root := newRootCmd(env, os.Getenv)
	// SIGINT and SIGTERM cancel the context: a running deploy then stops
	// gracefully and is recorded as aborted. SIGHUP and SIGPIPE are dealt
	// with by the commands that must outlive their terminal.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(func() error { return root.ExecuteContext(ctx) })
	stop()
	os.Exit(code)
}

// run executes the command and maps its error to an exit code.
func run(execute func() error) int {
	err := execute()
	if err == nil {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		if msg := ee.Error(); msg != "" {
			fmt.Fprintln(os.Stderr, "quayside:", msg)
		}
		return ee.code
	}
	fmt.Fprintln(os.Stderr, "quayside:", err)
	return exitFailed
}
