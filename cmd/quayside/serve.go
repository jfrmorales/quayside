package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/execx"
	"github.com/jfrmorales/quayside/internal/forge"
	"github.com/jfrmorales/quayside/internal/gitops"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/server"
	"github.com/jfrmorales/quayside/internal/store"
	"github.com/jfrmorales/quayside/internal/web"
	"github.com/spf13/cobra"
)

func (a *app) serveCmd() *cobra.Command {
	var listen string
	var grace time.Duration
	var noPoll bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the daemon: webhook, poller, deploy queue and dashboard",
		Long: `Run the daemon. It owns every deploy: webhooks (POST /hooks/<project>), the
poller and "quayside deploy" from the CLI all go through one queue, with one
deploy per project at a time. Triggers that arrive while a project deploys
collapse into a single pending deploy.

The HTTP listener serves the read-only dashboard and the webhook. Its address
is --listen, else listen.addr of the host config, else 127.0.0.1:9180. The
dashboard has no authentication: bind it to a loopback or private interface.

The CLI talks to the daemon over <state_dir>/quayside.sock.

SIGHUP (or "quayside reload") rereads the host config; an invalid one is
refused and the old one stays. SIGTERM stops taking work and waits up to
--grace for running deploys; a second SIGTERM aborts them.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			addr := listen
			if addr == "" {
				addr = host.Listen.Addr
			}
			if addr == "" {
				addr = web.DefaultAddr
			}
			return a.serve(c.Context(), host, addr, grace, !noPoll, c.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "HTTP address (default listen.addr of the host config, else "+web.DefaultAddr+")")
	cmd.Flags().DurationVar(&grace, "grace", 10*time.Minute, "how long a stop waits for running deploys before aborting them")
	cmd.Flags().BoolVar(&noPoll, "no-poll", false, "do not poll the remotes (webhooks and the CLI only)")
	return cmd
}

func (a *app) serve(ctx context.Context, host *config.Host, addr string, grace time.Duration, poll bool, errOut io.Writer) error {
	logger := log.New(errOut, "", log.LstdFlags)
	configPath := config.HostConfigPath(a.configFlag, a.env, a.getenv)

	var cur atomic.Pointer[config.Host]
	cur.Store(host)
	hostNow := cur.Load

	st, err := store.Open(ctx, host.StateDir)
	if err != nil {
		return fmt.Errorf("open state: %w", err)
	}
	defer st.Close()
	abortStale(ctx, host, st, errOut)

	sock, err := server.ListenSocket(server.SocketPath(host.StateDir))
	if err != nil {
		return &exitError{code: exitFailed, err: err}
	}
	defer sock.Close()
	ln, err := web.Listen(ctx, addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	defer ln.Close()

	// Deploys run on their own context: a stop first lets them finish.
	jobCtx, abortJobs := context.WithCancel(context.WithoutCancel(ctx))
	defer abortJobs()
	git := gitops.New()
	gate := &server.Gate{Git: git}
	queue := server.NewQueue(jobCtx, func(ctx context.Context, r server.Request, onStart func(int64, string)) (pipeline.Outcome, error) {
		host := hostNow()
		req := pipeline.Request{Project: r.Project, Trigger: r.Trigger}
		proj, known := host.Projects[r.Project]
		fc := forge.New(host.Forge)
		if known && server.Gated(proj, r.Trigger) {
			res, err := server.GateResult{}, error(nil)
			if fc == nil {
				err = errors.New("no forge configured")
			} else {
				res, err = gate.Wait(ctx, fc, proj, host.Forge.GateWait.D())
			}
			switch {
			case err != nil:
				logger.Printf("deploy %s (%s): gate: %v; not deploying", r.Project, r.Trigger, err)
				return pipeline.Outcome{Project: r.Project, Result: pipeline.ResultSkipped, Message: "gate: " + err.Error()}, nil
			case res.Verdict != forge.Green:
				logger.Printf("deploy %s (%s): gate: CI %s (%s); not deploying", r.Project, r.Trigger, res.Verdict, res.Detail)
				return pipeline.Outcome{Project: r.Project, Result: pipeline.ResultSkipped, Message: "gate: CI " + string(res.Verdict) + ": " + res.Detail}, nil
			}
			req.Pin = res.Pin
		}
		d := wireDeps(host, st, nil)
		d.OnStart = onStart
		out, err := pipeline.DeployIfNeeded(ctx, d, req, r.Force)
		if known && fc != nil && host.Forge.Report {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			if rerr := server.Report(rctx, fc, proj, host.Forge.StatusURL, r.Project, out); rerr != nil {
				logger.Printf("deploy %s: commit status: %v", r.Project, rerr)
			}
			cancel()
		}
		switch {
		case err != nil:
			logger.Printf("deploy %s (%s): %v", r.Project, r.Trigger, err)
		case out.LogPath == "":
			logger.Printf("deploy %s (%s): %s %s", r.Project, r.Trigger, out.Result, out.Message)
		default:
			logger.Printf("deploy %s (%s): #%d %s %.12s %s", r.Project, r.Trigger, out.DeployID, out.Result, out.SHA, out.FailedStep)
		}
		return out, err
	})

	reload := func() error {
		h, ps, err := config.LoadHost(configPath, a.env)
		if err != nil {
			return fmt.Errorf("read host config: %w", err)
		}
		if len(ps) > 0 {
			return fmt.Errorf("invalid host config, keeping the old one:\n%s", ps.Error())
		}
		old := hostNow()
		if h.StateDir != old.StateDir {
			return errors.New("state_dir changed: restart the daemon to apply it; keeping the old config")
		}
		if h.Listen.Addr != old.Listen.Addr {
			logger.Printf("reload: listen.addr changed; it applies on the next restart")
		}
		cur.Store(h)
		logger.Printf("reload: host config reread, %d project(s)", len(h.Projects))
		return nil
	}

	srv, err := web.New(web.Options{
		HostFunc: hostNow,
		Store:    st,
		Targets: func(ctx context.Context, p string) ([]pipeline.Target, error) {
			return pipeline.ListRollbackTargets(ctx, pipeline.Deps{
				Host: hostNow(),
				Compose: func(s pipeline.ComposeSpec) compose.Compose {
					return compose.NewCLI(execx.Exec{}, compose.Project{Dir: s.Dir, Files: s.Files})
				},
				Engine: docker.NewCLI(execx.Exec{}),
			}, p)
		},
		TargetsTTL: 30 * time.Second,
		Version:    version,
		ConfigPath: configPath,
	})
	if err != nil {
		return err
	}
	srv.Mux().Handle(server.Pattern, &server.Webhook{Host: hostNow, Git: git, Submit: queue.Submit, Log: logger})
	api := &server.API{Host: hostNow, Submit: queue.Submit, Queue: queue.Snapshot, Reload: reload}

	// Front ends stop on the first signal; deploys get the grace period.
	frontCtx, stopFront := context.WithCancel(ctx)
	defer stopFront()
	errc := make(chan error, 2)
	go func() { errc <- web.Serve(frontCtx, ln, srv.Handler(), log.New(errOut, "web: ", log.LstdFlags)) }()
	go func() { errc <- server.ServeSocket(frontCtx, sock, api.Handler()) }()
	if poll {
		p := &server.Poller{Host: hostNow, Git: git, Store: st, Submit: queue.Submit, Busy: queue.Busy, Log: logger,
			Gate: func(ctx context.Context, proj config.Project, sha string) (bool, string) {
				fc := forge.New(hostNow().Forge)
				if fc == nil {
					return false, "no forge configured for the gate"
				}
				repo, err := config.RepoPath(proj.ForgeRepo, proj.Repo)
				if err != nil {
					return false, err.Error()
				}
				v, detail, err := fc.Check(ctx, repo, sha)
				if err != nil {
					return false, "cannot read the CI status: " + err.Error()
				}
				return v == forge.Green, "CI " + string(v) + ": " + detail
			}}
		go p.Run(frontCtx)
	}
	warnWebhookSecrets(host, logger)
	polling := "off"
	if poll {
		polling = "every " + host.PollInterval.String()
	}
	logger.Printf("quayside %s serving: http://%s, socket %s, %d project(s), polling %s",
		version, ln.Addr(), server.SocketPath(host.StateDir), len(host.Projects), polling)

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	var runErr error
loop:
	for {
		select {
		case <-hup:
			if err := reload(); err != nil {
				logger.Printf("reload: %v", err)
			}
		case err := <-errc:
			runErr = err // a listener died: stop like on a signal
			break loop
		case <-ctx.Done():
			break loop
		}
	}

	// Stop: no new work, then wait for the running deploys.
	queue.Drain()
	stopFront()
	term := make(chan os.Signal, 1)
	signal.Notify(term, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(term)
	waitCtx, cancelWait := context.WithTimeout(context.Background(), grace)
	defer cancelWait()
	go func() {
		select {
		case <-term:
			logger.Printf("second signal: aborting running deploys")
			cancelWait()
		case <-waitCtx.Done():
		}
	}()
	logger.Printf("stopping: waiting up to %s for running deploys", grace)
	if err := queue.Wait(waitCtx); err != nil {
		abortJobs()
		// The pipeline records an aborted run quickly once cancelled.
		ctx2, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = queue.Wait(ctx2)
		cancel()
	}
	logger.Printf("stopped")
	return runErr
}

// warnWebhookSecrets logs projects whose webhook secret cannot be used, so a
// misconfiguration shows at start and not at the first push.
func warnWebhookSecrets(host *config.Host, logger *log.Logger) {
	for name, p := range host.Projects {
		if p.WebhookSecretFile == "" {
			continue
		}
		fi, err := os.Stat(p.WebhookSecretFile)
		switch {
		case err != nil:
			logger.Printf("warning: %s: webhook secret: %v", name, err)
		case fi.Mode().Perm()&0o077 != 0:
			logger.Printf("warning: %s: webhook secret %s is readable by others (mode %04o)", name, p.WebhookSecretFile, fi.Mode().Perm())
		}
	}
}

func (a *app) reloadCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reload",
		Short: "Make the daemon reread the host config",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			cl := server.Client{Path: server.SocketPath(host.StateDir)}
			if err := cl.Reload(c.Context()); err != nil {
				if errors.Is(err, server.ErrNoDaemon) {
					err = fmt.Errorf("%w (socket %s)", err, cl.Path)
				}
				return &exitError{code: exitFailed, err: err}
			}
			fmt.Fprintln(c.OutOrStdout(), "reloaded")
			return nil
		},
	}
}
