package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/execx"
	"github.com/jfrmorales/quayside/internal/gitops"
	"github.com/jfrmorales/quayside/internal/lock"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/secrets"
	"github.com/jfrmorales/quayside/internal/server"
	"github.com/jfrmorales/quayside/internal/store"
)

// loadHost reads and validates the host config. Anything wrong with it is an
// exit-code-3 rejection.
func (a *app) loadHost(errOut io.Writer) (*config.Host, error) {
	path := config.HostConfigPath(a.configFlag, a.env, a.getenv)
	host, ps, err := config.LoadHost(path, a.env)
	if err != nil {
		return nil, &exitError{code: exitRejected, err: fmt.Errorf("read host config: %w", err)}
	}
	if len(ps) > 0 {
		for _, p := range ps {
			fmt.Fprintf(errOut, "%s: %s\n", path, p)
		}
		return nil, &exitError{code: exitRejected, err: fmt.Errorf("invalid host config: %d problem(s), see `quayside validate`", len(ps))}
	}
	return host, nil
}

// lazyDecryptor builds the sops decryptor on first use, so that commands and
// projects without secrets do not need an age key.
type lazyDecryptor struct {
	ageKeyFile string
	once       sync.Once
	dec        secrets.Decryptor
	err        error
}

func (l *lazyDecryptor) Decrypt(ctx context.Context, path string) ([]byte, error) {
	l.once.Do(func() { l.dec, l.err = secrets.NewSopsDecryptor(l.ageKeyFile) })
	if l.err != nil {
		return nil, l.err
	}
	return l.dec.Decrypt(ctx, path)
}

// openDeps opens the store and wires the real effects. The returned function
// closes the store.
func openDeps(ctx context.Context, host *config.Host, out io.Writer) (pipeline.Deps, func(), error) {
	st, err := store.Open(ctx, host.StateDir)
	if err != nil {
		return pipeline.Deps{}, nil, fmt.Errorf("open state: %w", err)
	}
	d := wireDeps(host, st, out)
	return d, func() { st.Close() }, nil
}

// wireDeps connects the pipeline to the real git, compose, docker and sops.
func wireDeps(host *config.Host, st *store.Store, out io.Writer) pipeline.Deps {
	run := execx.Exec{}
	return pipeline.Deps{
		Host: host,
		Git:  gitops.New(),
		Compose: func(s pipeline.ComposeSpec) compose.Compose {
			return compose.NewCLI(run, compose.Project{Dir: s.Dir, Files: s.Files, Stdout: s.Stdout, Stderr: s.Stderr})
		},
		Engine:    docker.NewCLI(run),
		Decryptor: &lazyDecryptor{ageKeyFile: host.AgeKeyFile},
		Store:     st,
		Clock:     pipeline.RealClock{},
		Stdout:    out,
	}
}

// abortStale marks the runs that died halfway as aborted: a row in running
// whose project lock is free belongs to no live process.
func abortStale(ctx context.Context, host *config.Host, st interface {
	AbortStale(context.Context, func(string) bool) (int, error)
}, out io.Writer) {
	n, err := st.AbortStale(ctx, func(project string) bool {
		lk, err := lock.TryAcquire(lock.Project(host.StateDir, project))
		if err != nil {
			return true // held, or unknown: leave the row alone
		}
		lk.Release()
		return false
	})
	if err != nil {
		fmt.Fprintf(out, "warning: cannot clean up interrupted deploys: %v\n", err)
	} else if n > 0 {
		fmt.Fprintf(out, "marked %d interrupted deploy(s) as aborted\n", n)
	}
}

// mutating prepares a command that changes things: it opens the store and
// cleans up stale rows.
func (a *app) mutating(ctx context.Context, host *config.Host, out, errOut io.Writer) (pipeline.Deps, func(), error) {
	d, closeFn, err := openDeps(ctx, host, out)
	if err != nil {
		return d, nil, err
	}
	if st, ok := d.Store.(*store.Store); ok {
		abortStale(ctx, host, st, errOut)
	}
	return d, closeFn, nil
}

// realDeploy is the default runDeploy. With a daemon running, the deploy
// joins its queue; without one, it runs in this process under the same file
// locks.
func (a *app) realDeploy(ctx context.Context, out io.Writer, host *config.Host, req pipeline.Request, force bool) (pipeline.Outcome, error) {
	cl := server.Client{Path: server.SocketPath(host.StateDir)}
	o, err := cl.Deploy(ctx, server.DeployRequest{Project: req.Project, Trigger: req.Trigger, Force: force}, out)
	if !errors.Is(err, server.ErrNoDaemon) {
		return o, err
	}
	d, closeFn, err := a.mutating(ctx, host, out, os.Stderr)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	defer closeFn()
	return pipeline.DeployIfNeeded(ctx, d, req, force)
}

// outcomeError turns an Outcome into the command's exit status. The deploy
// log already shows what happened; only outcomes without a log (rejected
// before anything started) need their message printed.
func outcomeError(o pipeline.Outcome) error {
	code := o.ExitCode()
	if code == 0 {
		return nil
	}
	var err error
	if o.LogPath == "" && o.Message != "" {
		err = errors.New(o.Message)
	}
	return &exitError{code: code, err: err}
}

// logRejection appends a rejected ssh-dispatch request to the state dir, with
// the raw command quoted and capped so that it cannot forge log lines.
func logRejection(host *config.Host, raw, reason string) {
	if len(raw) > 200 {
		raw = raw[:200] + "..."
	}
	dir := filepath.Join(host.StateDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "ssh-dispatch.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s rejected %q: %s\n", time.Now().UTC().Format(time.RFC3339), raw, reason)
}
