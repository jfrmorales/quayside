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
		stub("serve", "Run the daemon: webhook listener, poller, queue, workers (v0.2)"),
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

// stub builds a command that exists in the CLI shape but is not implemented
// yet. It accepts any arguments and flags so that the error is always the same.
func stub(use, short string) *cobra.Command {
	cmd := &cobra.Command{
		Use:                use,
		Short:              short,
		Args:               cobra.ArbitraryArgs,
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		RunE: func(c *cobra.Command, _ []string) error {
			return &exitError{code: exitFailed, err: fmt.Errorf("%s: not implemented yet", c.Name())}
		},
	}
	return cmd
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
