package execx

import (
	"context"
	"fmt"
	"reflect"
	"sync"
)

// TB is the subset of testing.TB that Fake needs.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
}

// Step is one scripted command: the exact argv that must be run next and what
// the command then does.
type Step struct {
	Argv     []string // executable followed by its arguments, matched exactly
	Dir      string   // checked only when not empty
	Stdout   string
	Stderr   string
	ExitCode int   // non-zero makes Run return an *ExitError
	Err      error // returned as is (for example a start failure); wins over ExitCode
}

// Fake is a Runner that plays a script. Every call must match the next step
// exactly, otherwise the test fails and Run returns an error.
type Fake struct {
	t     TB
	mu    sync.Mutex
	steps []Step
	Calls []Cmd // every command received, in order
}

// NewFake returns a Fake that expects the given steps in order.
func NewFake(t TB, steps ...Step) *Fake { return &Fake{t: t, steps: steps} }

// Run implements Runner.
func (f *Fake) Run(_ context.Context, c Cmd) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t.Helper()
	f.Calls = append(f.Calls, c)
	if len(f.steps) == 0 {
		f.t.Errorf("execx.Fake: unexpected command %s", c)
		return Result{ExitCode: -1}, fmt.Errorf("execx.Fake: unexpected command %s", c)
	}
	s := f.steps[0]
	f.steps = f.steps[1:]
	if !reflect.DeepEqual(s.Argv, c.Argv()) {
		f.t.Errorf("execx.Fake: argv mismatch\n got: %q\nwant: %q", c.Argv(), s.Argv)
		return Result{ExitCode: -1}, fmt.Errorf("execx.Fake: argv mismatch: %s", c)
	}
	if s.Dir != "" && s.Dir != c.Dir {
		f.t.Errorf("execx.Fake: dir mismatch for %s: got %q want %q", c, c.Dir, s.Dir)
	}
	if s.Err != nil {
		return Result{ExitCode: -1}, s.Err
	}
	if c.Stdout != nil {
		_, _ = c.Stdout.Write([]byte(s.Stdout))
	}
	if c.Stderr != nil {
		_, _ = c.Stderr.Write([]byte(s.Stderr))
	}
	res := Result{Stdout: []byte(s.Stdout), Stderr: []byte(s.Stderr), ExitCode: s.ExitCode}
	if s.ExitCode != 0 {
		return res, &ExitError{Cmd: c.String(), Code: s.ExitCode, Stderr: s.Stderr}
	}
	return res, nil
}

// AssertDone fails the test when scripted steps were not consumed.
func (f *Fake) AssertDone() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t.Helper()
	if n := len(f.steps); n > 0 {
		f.t.Errorf("execx.Fake: %d scripted step(s) not run, next: %q", n, f.steps[0].Argv)
	}
}
