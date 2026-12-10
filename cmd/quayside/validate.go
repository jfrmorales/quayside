package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/spf13/cobra"
)

func (a *app) validateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Lint the host config and every project's .quayside.yaml",
		Long: `Lint the host config and every project's .quayside.yaml. A project whose
path does not exist is a problem. Prints one problem per line. Exits 0 when there are none and
3 when there is any.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			path := config.HostConfigPath(a.configFlag, a.env, a.getenv)
			problems, err := validateAll(path, a.env, c.OutOrStdout(), c.ErrOrStderr())
			if err != nil {
				return &exitError{code: exitRejected, err: err}
			}
			if problems > 0 {
				return &exitError{code: exitRejected, err: fmt.Errorf("%d problem(s) found", problems)}
			}
			fmt.Fprintln(c.OutOrStdout(), "ok")
			return nil
		},
	}
}

// validateAll validates the host config at path and every project.
// Problems go to out, one per line, prefixed with the file they come from.
// It returns the problem count. errOut is reserved for notes.
func validateAll(path string, env config.Env, out, errOut io.Writer) (int, error) {
	host, ps, err := config.LoadHost(path, env)
	if err != nil {
		return 0, fmt.Errorf("read host config: %w", err)
	}
	count := report(out, path, ps)

	names := make([]string, 0, len(host.Projects))
	for n := range host.Projects {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		root := host.Projects[name].Path
		if root == "" {
			continue // already reported as a host problem
		}
		st, err := os.Stat(root)
		if err != nil || !st.IsDir() {
			count++
			fmt.Fprintf(out, "%s: projects.%s.path: %s does not exist or is not a directory\n", path, name, root)
			continue
		}
		_, _, pps, err := config.LoadProjectFile(root)
		if err != nil {
			count++
			fmt.Fprintf(out, "%s: project %s: %v\n", root, name, err)
			continue
		}
		count += report(out, filepath.Join(root, config.ProjectFileName), pps)
	}
	return count, nil
}

func report(out io.Writer, file string, ps config.Problems) int {
	for _, p := range ps {
		fmt.Fprintf(out, "%s: %s\n", file, p)
	}
	return len(ps)
}
