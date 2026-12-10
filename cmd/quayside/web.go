package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/execx"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
	"github.com/jfrmorales/quayside/internal/web"
	"github.com/spf13/cobra"
)

func (a *app) webCmd() *cobra.Command {
	var listen string
	cmd := &cobra.Command{
		Use:   "web",
		Short: "Serve the read-only dashboard",
		Long: `Serve a read-only web dashboard: projects, deploy history, deploy logs and
rollback targets. It only reads: it never deploys, never takes a deploy lock
and never touches the state of interrupted runs.

The address is --listen, else listen.addr of the host config, else
127.0.0.1:9180. There is no authentication: bind it to a loopback or private
interface only. A not-yet-configured address (a VPN interface that comes up
later) can be bound on Linux.`,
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
			st, err := store.Open(c.Context(), host.StateDir)
			if err != nil {
				return fmt.Errorf("open state: %w", err)
			}
			defer st.Close()

			// Only ListRollbackTargets runs through these deps: it asks the
			// compose config and the docker image list, and changes nothing.
			deps := pipeline.Deps{
				Host: host,
				Compose: func(s pipeline.ComposeSpec) compose.Compose {
					return compose.NewCLI(execx.Exec{}, compose.Project{Dir: s.Dir, Files: s.Files})
				},
				Engine: docker.NewCLI(execx.Exec{}),
			}
			srv, err := web.New(web.Options{
				Host:  host,
				Store: st,
				Targets: func(ctx context.Context, p string) ([]pipeline.Target, error) {
					return pipeline.ListRollbackTargets(ctx, deps, p)
				},
				TargetsTTL: 30 * time.Second,
				Version:    version,
				ConfigPath: config.HostConfigPath(a.configFlag, a.env, a.getenv),
			})
			if err != nil {
				return err
			}
			ln, err := web.Listen(c.Context(), addr)
			if err != nil {
				return fmt.Errorf("listen on %s: %w", addr, err)
			}
			fmt.Fprintf(c.ErrOrStderr(), "quayside dashboard listening on http://%s\n", ln.Addr())
			return web.Serve(c.Context(), ln, srv.Handler(), log.New(c.ErrOrStderr(), "web: ", log.LstdFlags))
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "address to listen on (default listen.addr of the host config, else "+web.DefaultAddr+")")
	return cmd
}
