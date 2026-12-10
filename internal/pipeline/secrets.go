package pipeline

import (
	"context"
	"fmt"
	"io"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/lock"
	"github.com/jfrmorales/quayside/internal/secrets"
)

// Secrets decrypts the secrets of one project without deploying anything and
// never starts containers (disaster-recovery use). Without check it updates
// the central sources and writes the files that differ, under the project
// lock; with check it writes nothing and drift is reported through the bool.
// One line per secret goes to out; plaintext is never printed.
func Secrets(ctx context.Context, d Deps, project string, check bool, out io.Writer) (drift bool, err error) {
	d = d.withDefaults()
	proj, ok := d.Host.Projects[project]
	if !ok {
		return false, fmt.Errorf("unknown project %q", project)
	}
	if len(proj.Secrets) == 0 {
		fmt.Fprintf(out, "%s: no secrets configured\n", project)
		return false, nil
	}
	t, err := loadTree(proj)
	if err != nil {
		return false, err
	}
	items, err := secrets.Resolve(proj, secrets.ResolveOptions{ComposeDir: t.composeDir, Sources: d.Host.SecretSources})
	if err != nil {
		return false, err
	}
	var rep secrets.Report
	if check {
		rep, err = secrets.Check(ctx, items, d.Decryptor)
	} else {
		lk, lerr := lock.Acquire(ctx, lock.Project(d.Host.StateDir, project))
		if lerr != nil {
			return false, fmt.Errorf("project lock: %w", lerr)
		}
		defer lk.Release()
		seen := map[string]bool{}
		for _, s := range proj.Secrets {
			if s.Source == config.SecretSourceRepo || seen[s.Source] {
				continue
			}
			seen[s.Source] = true
			if perr := PullSource(ctx, d, s.Source, d.Host.SecretSources[s.Source]); perr != nil {
				return false, perr
			}
		}
		rep, err = secrets.Apply(ctx, items, d.Decryptor)
	}
	for _, it := range rep.Items {
		switch {
		case !it.Changed:
			fmt.Fprintf(out, "%s: %s: ok\n", project, it.Dest)
		case check:
			fmt.Fprintf(out, "%s: %s: DRIFT %v\n", project, it.Dest, it.Reasons)
		default:
			fmt.Fprintf(out, "%s: %s: updated %v\n", project, it.Dest, it.Reasons)
		}
	}
	if check {
		drift = rep.Changed()
	}
	return drift, err
}
