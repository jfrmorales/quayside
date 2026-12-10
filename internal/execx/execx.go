// Package execx is the one place where quayside starts external programs.
// Commands are always an executable plus an argument vector: nothing goes
// through a shell. Code that needs to run programs depends on Runner, so tests
// can replace it with Fake and assert the exact argv.
package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Cmd describes one invocation.
type Cmd struct {
	Name string   // executable, looked up in PATH
	Args []string // arguments, passed verbatim
	Dir  string   // working directory; empty = the current one
	// Env holds extra KEY=VALUE entries appended to the process environment.
	Env []string
	// Stdout and Stderr, when set, receive the output as it is produced (for
	// example the deploy log). The output is captured in Result either way.
	Stdout io.Writer
	Stderr io.Writer
}

// String renders the command for logs and error messages. It is for humans
// only: it is never parsed or executed.
func (c Cmd) String() string {
	parts := append([]string{c.Name}, c.Args...)
	for i, p := range parts {
		if p == "" || strings.ContainsAny(p, " \t\n\"'\\$") {
			parts[i] = fmt.Sprintf("%q", p)
		}
	}
	return strings.Join(parts, " ")
}

// Argv returns the executable followed by its arguments.
func (c Cmd) Argv() []string {
	return append([]string{c.Name}, c.Args...)
}

// Result is the captured output of a finished command.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int // -1 when the process could not be started
}

// Runner runs commands. A non-zero exit status is reported as *ExitError; the
// returned Result is filled in even when err is not nil.
type Runner interface {
	Run(ctx context.Context, c Cmd) (Result, error)
}

// RunnerFunc adapts a function to Runner.
type RunnerFunc func(ctx context.Context, c Cmd) (Result, error)

// Run implements Runner.
func (f RunnerFunc) Run(ctx context.Context, c Cmd) (Result, error) { return f(ctx, c) }

// ExitError reports a command that ran and exited with a non-zero status.
type ExitError struct {
	Cmd    string // Cmd.String()
	Code   int
	Stderr string // captured stderr (capped, see maxCapture)
}

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
	if tail := tailOf(e.Stderr, 500); tail != "" {
		msg += ": " + tail
	}
	return msg
}

// StderrOf returns the captured stderr of err when it wraps an *ExitError.
func StderrOf(err error) string {
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Stderr
	}
	return ""
}

func tailOf(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = "..." + s[len(s)-n:]
	}
	return s
}

// maxCapture bounds what is kept in memory per stream. The writers passed in
// Cmd always get everything.
const maxCapture = 8 << 20

type capWriter struct {
	buf bytes.Buffer
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := maxCapture - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

// Exec is the real Runner, backed by os/exec.
type Exec struct{}

// Run implements Runner. On context cancellation the process gets SIGTERM and
// is killed if it is still alive 10 seconds later.
func (Exec) Run(ctx context.Context, c Cmd) (Result, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second

	var out, errb capWriter
	cmd.Stdout = io.Writer(&out)
	if c.Stdout != nil {
		cmd.Stdout = io.MultiWriter(&out, c.Stdout)
	}
	cmd.Stderr = io.Writer(&errb)
	if c.Stderr != nil {
		cmd.Stderr = io.MultiWriter(&errb, c.Stderr)
	}

	err := cmd.Run()
	res := Result{Stdout: out.buf.Bytes(), Stderr: errb.buf.Bytes()}
	if err == nil {
		return res, nil
	}
	var xe *exec.ExitError
	if errors.As(err, &xe) {
		res.ExitCode = xe.ExitCode()
		if ctx.Err() != nil {
			return res, fmt.Errorf("%s: %w", c.String(), ctx.Err())
		}
		return res, &ExitError{Cmd: c.String(), Code: res.ExitCode, Stderr: string(res.Stderr)}
	}
	res.ExitCode = -1
	return res, fmt.Errorf("%s: %w", c.String(), err)
}
