package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/lock"
	"github.com/jfrmorales/quayside/internal/retention"
)

// Prune removes images that no container uses, that carry no qs-* tag and
// that are older than PruneMinAge, then trims the build cache of every buildx
// builder to Host.BuildxKeepStorage. It runs under a build slot so it never
// removes an image between another project's build and its up. With dryRun it
// only reports. Failures of single steps are collected and returned together;
// the remaining steps still run.
func Prune(ctx context.Context, d Deps, dryRun bool, out io.Writer) error {
	d = d.withDefaults()
	if out == nil {
		out = io.Discard
	}
	lk, err := lock.AcquireBuild(ctx, d.Host.StateDir, d.Host.BuildConcurrency)
	if err != nil {
		return fmt.Errorf("build slot: %w", err)
	}
	defer lk.Release()

	var errs []error
	imgs, err := d.Engine.ListImages(ctx)
	if err == nil {
		var used map[string]struct{}
		if used, err = d.Engine.ContainersUsingImages(ctx); err == nil {
			for _, img := range retention.ImagesToPrune(imgs, used, d.Clock.Now(), PruneMinAge) {
				if dryRun {
					fmt.Fprintf(out, "would remove image %s %v\n", img.ID, img.RepoTags)
					continue
				}
				if rerr := d.Engine.RemoveImage(ctx, img.ID); rerr != nil {
					errs = append(errs, fmt.Errorf("remove image %s: %w", img.ID, rerr))
					continue
				}
				fmt.Fprintf(out, "removed image %s %v\n", img.ID, img.RepoTags)
			}
		}
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("image inventory: %w", err))
	}

	builders, err := d.Engine.Builders(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list builders: %w", err))
	}
	keep := d.Host.BuildxKeepStorage
	if keep == "" {
		keep = config.DefaultBuildxKeepStorage
	}
	for _, b := range builders {
		if dryRun {
			fmt.Fprintf(out, "would prune the build cache of builder %s down to %s\n", b, keep)
			continue
		}
		if perr := d.Engine.BuildxPrune(ctx, b, keep); perr != nil {
			errs = append(errs, fmt.Errorf("buildx prune %s: %w", b, perr))
			continue
		}
		fmt.Fprintf(out, "pruned the build cache of builder %s down to %s\n", b, keep)
	}
	return errors.Join(errs...)
}
