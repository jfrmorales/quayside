package main

import (
	"fmt"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/spf13/cobra"
)

type app struct {
	env        config.Env
	getenv     func(string) string
	configFlag string
}

func newRootCmd(env config.Env, getenv func(string) string) *cobra.Command {
	a := &app{env: env, getenv: getenv}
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
		stub("deploy <project>", "Run a deploy"),
		stub("rollback <project> [<sha>]", "Roll back to a previous deploy"),
		stub("status [<project>]", "Show what runs where, from which commit, last result"),
		stub("history <project>", "List the deploys of a project"),
		stub("logs <project> [<id>]", "Show the log of a deploy (default: latest)"),
		stub("secrets [<project>]", "Decrypt secrets only, never deploy"),
		stub("prune", "Remove unused images and build cache"),
		stub("ssh-dispatch", "Forced-command entry point for the CI SSH key"),
		stub("release <project>", "Leave the hold state after a rollback and deploy the head"),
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
