// Package hooks runs the pre-deploy, post-deploy and smoke-test hooks of a
// project, either as executables in .quayside/hooks or through the embedded
// legacy bash shim.
package hooks

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Phase is a hook phase.
type Phase string

const (
	PreDeploy  Phase = "pre-deploy"
	PostDeploy Phase = "post-deploy"
	SmokeTest  Phase = "smoke-test"
)

// legacyUndefinedExit is the exit code the shim uses when the sourced file
// does not define the phase function.
const legacyUndefinedExit = 87

// killGrace is how long a process group gets between SIGTERM and SIGKILL.
const killGrace = 10 * time.Second

//go:embed shim.sh
var legacyShim string

// Function returns the legacy bash function name for the phase.
func (p Phase) Function() string { return strings.ReplaceAll(string(p), "-", "_") }

// Valid reports whether p is a known phase.
func (p Phase) Valid() bool { return p == PreDeploy || p == PostDeploy || p == SmokeTest }

// Env is the per-run context exposed to hooks.
type Env struct {
	Project     string
	SHA         string
	PrevSHA     string
	Branch      string
	ComposeDir  string
	ComposeFile []string // absolute or compose-dir relative; joined with ":"
	ProjectName string   // COMPOSE_PROJECT_NAME, optional
	DeployID    string
}

// Runner runs hooks for one project.
type Runner struct {
	RepoRoot   string        // repository root holding .quayside/hooks
	LegacyBash string        // hooks.legacy_bash, relative to RepoRoot; "" = off
	Timeout    time.Duration // 0 = no timeout
	Logf       func(format string, args ...any)
	// KillGrace overrides the SIGTERM to SIGKILL delay (tests only).
	KillGrace time.Duration
}

func (r *Runner) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// Run runs the hook for phase. ran is false (with a nil error) when the
// project does not define the phase.
func (r *Runner) Run(ctx context.Context, phase Phase, env Env, out io.Writer) (ran bool, err error) {
	if !phase.Valid() {
		return false, fmt.Errorf("unknown hook phase %q", phase)
	}
	if out == nil {
		out = io.Discard
	}
	path := filepath.Join(r.RepoRoot, ".quayside", "hooks", string(phase))
	fi, statErr := os.Stat(path)
	switch {
	case statErr == nil:
		if fi.IsDir() {
			return false, fmt.Errorf("hook %s is a directory", path)
		}
		if fi.Mode().Perm()&0o111 == 0 {
			return false, fmt.Errorf("hook %s exists but is not executable (chmod +x it)", path)
		}
		if r.LegacyBash != "" {
			r.logf("%s: using %s; ignoring legacy_bash %s", phase, path, r.LegacyBash)
		}
		return true, r.exec(ctx, phase, env, out, exec.Command(path))
	case !errors.Is(statErr, os.ErrNotExist):
		return false, fmt.Errorf("stat hook %s: %w", path, statErr)
	}
	if r.LegacyBash == "" {
		return false, nil
	}
	file := filepath.Join(r.RepoRoot, r.LegacyBash)
	if _, err := os.Stat(file); err != nil {
		return false, fmt.Errorf("legacy hooks file: %w", err)
	}
	cmd := exec.Command("bash", "-c", legacyShim, "quayside-shim", file, phase.Function())
	err = r.exec(ctx, phase, env, out, cmd)
	var ee *exitError
	if errors.As(err, &ee) && ee.code == legacyUndefinedExit {
		return false, nil
	}
	return true, err
}

type exitError struct {
	code  int
	phase Phase
}

func (e *exitError) Error() string {
	return fmt.Sprintf("%s hook exited with status %d", e.phase, e.code)
}

func (r *Runner) environ(phase Phase, e Env) []string {
	var env []string
	for _, k := range []string{"PATH", "HOME", "USER", "LANG", "DOCKER_HOST", "DOCKER_CONFIG"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env,
		"QUAYSIDE_PROJECT="+e.Project,
		"QUAYSIDE_SHA="+e.SHA,
		"QUAYSIDE_PREV_SHA="+e.PrevSHA,
		"QUAYSIDE_BRANCH="+e.Branch,
		"QUAYSIDE_COMPOSE_DIR="+e.ComposeDir,
		"COMPOSE_FILE="+strings.Join(e.ComposeFile, ":"),
		"QUAYSIDE_PHASE="+string(phase),
		"QUAYSIDE_DEPLOY_ID="+e.DeployID,
	)
	if e.ProjectName != "" {
		env = append(env, "COMPOSE_PROJECT_NAME="+e.ProjectName)
	}
	return env
}

func (r *Runner) exec(ctx context.Context, phase Phase, e Env, out io.Writer, cmd *exec.Cmd) error {
	grace := r.KillGrace
	if grace == 0 {
		grace = killGrace
	}
	cmd.Dir = e.ComposeDir
	cmd.Env = r.environ(phase, e)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// WaitDelay makes Wait return even if a grandchild keeps the output
	// pipe open after the group is killed.
	cmd.WaitDelay = grace + 2*time.Second

	runCtx := ctx
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s hook: %w", phase, err)
	}
	pgid := cmd.Process.Pid
	done := make(chan struct{})
	finished := make(chan struct{})
	var killedBy error
	go func() {
		defer close(finished)
		select {
		case <-done:
		case <-runCtx.Done():
			killedBy = runCtx.Err()
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			t := time.NewTimer(grace)
			defer t.Stop()
			select {
			case <-done:
			case <-t.C:
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}
	}()
	waitErr := cmd.Wait()
	close(done)
	<-finished
	// After a timeout or cancel, nothing may survive in the group.
	if killedBy != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		if errors.Is(killedBy, context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%s hook timed out after %s", phase, r.Timeout)
		}
		return fmt.Errorf("%s hook cancelled: %w", phase, ctx.Err())
	}
	if waitErr == nil || errors.Is(waitErr, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return nil
	}
	var xe *exec.ExitError
	if errors.As(waitErr, &xe) {
		return &exitError{code: xe.ExitCode(), phase: phase}
	}
	return fmt.Errorf("%s hook: %w", phase, waitErr)
}
