package main

import (
	"context"
	"fmt"
	"io"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/spf13/cobra"
)

type app struct {
	env        config.Env
	getenv     func(string) string
	configFlag string

	// runDeploy runs one deploy of a project; tests replace it.
	runDeploy func(ctx context.Context, out io.Writer, host *config.Host, req pipeline.Request, force bool) (pipeline.Outcome, error)
}

func newApp(env config.Env, getenv func(string) string) *app {
	a := &app{env: env, getenv: getenv}
	a.runDeploy = a.realDeploy
	return a
}

func newRootCmd(env config.Env, getenv func(string) string) *cobra.Command {
	return newApp(env, getenv).rootCmd()
}

func (a *app) rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "quayside",
		Short:         "GitOps deployments of plain docker compose on a single host",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&a.configFlag, "config", "",
		"host config file (default $QUAYSIDE_CONFIG or ~/.config/quayside/config.yaml)")

	root.AddCommand(
		a.validateCmd(),
		versionCmd(),
		a.serveCmd(),
		a.reloadCmd(),
		a.deployCmd(),
		a.rollbackCmd(),
		a.statusCmd(),
		a.historyCmd(),
		a.logsCmd(),
		a.secretsCmd(),
		a.pruneCmd(),
		a.sshDispatchCmd(),
		a.releaseCmd(),
		a.webCmd(),
	)
	return root
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(c *cobra.Command, _ []string) {
			fmt.Fprintln(c.OutOrStdout(), version)
		},
	}
}
