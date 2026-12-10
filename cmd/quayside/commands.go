package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/deploylog"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/server"
	"github.com/jfrmorales/quayside/internal/store"
	"github.com/spf13/cobra"
)

func (a *app) deployCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "deploy <project>",
		Short: "Run a deploy",
		Long: `Run the deploy pipeline for a project. Without --force, a project whose remote
head is already deployed (and whose last deploy was good) is left alone.
Exit codes: 0 good, 1 failed, 2 good with warnings, 3 rejected before any change.`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			deploylog.IgnoreHangup()
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			out, err := a.runDeploy(c.Context(), c.OutOrStdout(), host, pipeline.Request{Project: args[0], Trigger: "manual"}, force)
			if err != nil {
				return err
			}
			return outcomeError(out)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "redeploy even when the remote head is already deployed")
	return cmd
}

func (a *app) releaseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "release <project>",
		Short: "Leave the hold state after a rollback and deploy the head",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			deploylog.IgnoreHangup()
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			d, closeFn, err := a.mutating(c.Context(), host, c.OutOrStdout(), c.ErrOrStderr())
			if err != nil {
				return err
			}
			defer closeFn()
			out, err := pipeline.Release(c.Context(), d, args[0])
			if err != nil {
				return err
			}
			return outcomeError(out)
		},
	}
}

func (a *app) rollbackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback <project> [<sha>]",
		Short: "Roll back to a previous deploy",
		Long: `Without a sha, list the commits the project can be rolled back to. With a
sha, re-tag the images of that commit, restart from them and put the project in
hold until "quayside release <project>".`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(c *cobra.Command, args []string) error {
			deploylog.IgnoreHangup()
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			d, closeFn, err := a.mutating(c.Context(), host, c.OutOrStdout(), c.ErrOrStderr())
			if err != nil {
				return err
			}
			defer closeFn()
			if _, ok := host.Projects[args[0]]; !ok {
				return &exitError{code: exitRejected, err: fmt.Errorf("unknown project %q", args[0])}
			}
			if len(args) == 1 {
				ts, err := pipeline.ListRollbackTargets(c.Context(), d, args[0])
				if err != nil {
					return err
				}
				if len(ts) == 0 {
					return &exitError{code: exitFailed, err: errors.New("no rollback targets: no commit has a qs tag for every built image")}
				}
				tw := tabwriter.NewWriter(c.OutOrStdout(), 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "SHA\tTAGGED")
				for _, t := range ts {
					fmt.Fprintf(tw, "%s\t%s\n", t.SHA, when(t.Time))
				}
				return tw.Flush()
			}
			out, err := pipeline.Rollback(c.Context(), d, args[0], args[1])
			if err != nil {
				return err
			}
			return outcomeError(out)
		},
	}
}

func (a *app) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [<project>]",
		Short: "Show what runs where, from which commit, last result",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			names, err := selectProjects(host, args)
			if err != nil {
				return err
			}
			st, err := store.Open(c.Context(), host.StateDir)
			if err != nil {
				return err
			}
			defer st.Close()
			tw := tabwriter.NewWriter(c.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "PROJECT\tCURRENT\tLAST GOOD\tHOLD\tLAST RESULT\tWHEN")
			for _, n := range names {
				cur, good, hold := "-", "-", "-"
				if p, err := st.GetProject(c.Context(), n); err == nil {
					cur, good = orDash(short12(p.CurrentSHA)), orDash(short12(p.LastGoodSHA))
					if p.Hold {
						hold = "hold@" + short12(p.HoldSHA)
					}
				} else if !errors.Is(err, store.ErrNotFound) {
					return err
				}
				res, at := "-", "-"
				if d, err := st.LatestDeploy(c.Context(), n); err == nil {
					res = d.Result
					if d.FailedStep != "" {
						res += " (" + d.FailedStep + ")"
					}
					at = when(d.StartedAt)
				} else if !errors.Is(err, store.ErrNotFound) {
					return err
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", n, cur, good, hold, res, at)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			return printQueue(c.Context(), c.OutOrStdout(), host, names)
		},
	}
}

func (a *app) historyCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "history <project>",
		Short: "List the deploys of a project",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			if _, err := selectProjects(host, args); err != nil {
				return err
			}
			st, err := store.Open(c.Context(), host.StateDir)
			if err != nil {
				return err
			}
			defer st.Close()
			ds, err := st.ListDeploys(c.Context(), args[0], limit)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(c.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tSHA\tTRIGGER\tSTARTED\tRESULT\tSTEP")
			for _, d := range ds {
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", d.ID, orDash(short12(d.SHA)), d.Trigger, when(d.StartedAt), d.Result, orDash(d.FailedStep))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "number of deploys to show (0 = all)")
	return cmd
}

func (a *app) logsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logs <project> [<id>]",
		Short: "Show the log of a deploy (default: latest)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(c *cobra.Command, args []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			if _, err := selectProjects(host, args[:1]); err != nil {
				return err
			}
			st, err := store.Open(c.Context(), host.StateDir)
			if err != nil {
				return err
			}
			defer st.Close()
			var d *store.Deploy
			if len(args) == 2 {
				id, perr := strconv.ParseInt(args[1], 10, 64)
				if perr != nil {
					return &exitError{code: exitRejected, err: fmt.Errorf("invalid deploy id %q", args[1])}
				}
				if d, err = st.GetDeploy(c.Context(), id); err == nil && d.Project != args[0] {
					err = store.ErrNotFound
				}
			} else {
				d, err = st.LatestDeploy(c.Context(), args[0])
			}
			if errors.Is(err, store.ErrNotFound) {
				return &exitError{code: exitFailed, err: fmt.Errorf("no such deploy of %s", args[0])}
			}
			if err != nil {
				return err
			}
			f, err := os.Open(d.LogPath)
			if err != nil {
				return &exitError{code: exitFailed, err: fmt.Errorf("deploy %d has no log file: %w", d.ID, err)}
			}
			defer f.Close()
			_, err = io.Copy(c.OutOrStdout(), f)
			return err
		},
	}
}

func (a *app) secretsCmd() *cobra.Command {
	var check, all bool
	cmd := &cobra.Command{
		Use:   "secrets [<project>]",
		Short: "Decrypt secrets only, never deploy",
		Long: `Decrypt the secrets of a project (or of every project) and write them, without
touching containers. With --check nothing is written: the exit status is 1 when
a file on disk differs from what its source decrypts to.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			if all && len(args) > 0 {
				return &exitError{code: exitRejected, err: errors.New("give a project or --all, not both")}
			}
			names, err := selectProjects(host, args)
			if err != nil {
				return err
			}
			d, closeFn, err := openDeps(c.Context(), host, nil)
			if err != nil {
				return err
			}
			defer closeFn()
			drift, failed := false, false
			for _, n := range names {
				dr, err := pipeline.Secrets(c.Context(), d, n, check, c.OutOrStdout())
				if err != nil {
					fmt.Fprintf(c.ErrOrStderr(), "%s: %v\n", n, err)
					failed = true
				}
				drift = drift || dr
			}
			switch {
			case failed:
				return &exitError{code: exitFailed}
			case drift:
				return &exitError{code: exitFailed, err: errors.New("secrets drifted from their sources")}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "compare with what is on disk and write nothing; exit 1 on drift")
	cmd.Flags().BoolVar(&all, "all", false, "every project (the default when no project is given)")
	return cmd
}

func (a *app) pruneCmd() *cobra.Command {
	var dry bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove unused images and build cache",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			d, closeFn, err := openDeps(c.Context(), host, nil)
			if err != nil {
				return err
			}
			defer closeFn()
			if err := pipeline.Prune(c.Context(), d, dry, c.OutOrStdout()); err != nil {
				return &exitError{code: exitFailed, err: err}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&dry, "dry-run", false, "only report what would be removed")
	return cmd
}

// parseDispatch validates SSH_ORIGINAL_COMMAND: exactly one token, equal to a
// configured project name. The token is only ever compared and passed on as a
// plain string; no shell sees it.
func parseDispatch(raw string, host *config.Host) (string, error) {
	fields := strings.Fields(raw)
	switch len(fields) {
	case 0:
		return "", errors.New("no project given")
	case 1:
	default:
		return "", fmt.Errorf("expected exactly one project name, got %d words", len(fields))
	}
	if _, ok := host.Projects[fields[0]]; !ok {
		return "", errors.New("unknown project")
	}
	return fields[0], nil
}

func (a *app) sshDispatchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ssh-dispatch",
		Short: "Forced-command entry point for the CI SSH key",
		Long: `Reads SSH_ORIGINAL_COMMAND, which must be exactly one word naming a project of
the host config, and deploys that project. Anything else is rejected (exit 3)
and logged.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			deploylog.IgnoreHangup()
			host, err := a.loadHost(c.ErrOrStderr())
			if err != nil {
				return err
			}
			raw := a.getenv("SSH_ORIGINAL_COMMAND")
			project, err := parseDispatch(raw, host)
			if err != nil {
				logRejection(host, raw, err.Error())
				return &exitError{code: exitRejected, err: fmt.Errorf("rejected: %v", err)}
			}
			out, err := a.runDeploy(c.Context(), c.OutOrStdout(), host, pipeline.Request{Project: project, Trigger: "ssh"}, false)
			if err != nil {
				return err
			}
			return outcomeError(out)
		},
	}
}

// selectProjects resolves the projects a command works on: the one named, or
// every project (sorted) when there is no argument.
func selectProjects(host *config.Host, args []string) ([]string, error) {
	if len(args) > 0 {
		if _, ok := host.Projects[args[0]]; !ok {
			return nil, &exitError{code: exitRejected, err: fmt.Errorf("unknown project %q", args[0])}
		}
		return args[:1], nil
	}
	names := make([]string, 0, len(host.Projects))
	for n := range host.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

// printQueue shows the daemon's running and pending deploys of the given
// projects. Without a daemon it prints nothing.
func printQueue(ctx context.Context, out io.Writer, host *config.Host, names []string) error {
	cl := server.Client{Path: server.SocketPath(host.StateDir)}
	es, err := cl.Queue(ctx)
	if errors.Is(err, server.ErrNoDaemon) {
		return nil
	}
	if err != nil {
		fmt.Fprintf(out, "\ndaemon: cannot read the queue: %v\n", err)
		return nil
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var rows []server.Entry
	for _, e := range es {
		if want[e.Project] {
			rows = append(rows, e)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "QUEUE\tSTATE\tTRIGGER\tSHA\tSINCE")
	for _, e := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Project, e.State, e.Trigger, orDash(short12(e.SHA)), when(e.QueuedAt))
	}
	return tw.Flush()
}

func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05Z")
}
