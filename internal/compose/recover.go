package compose

import (
	"context"
	"fmt"
	"regexp"

	"github.com/jfrmorales/quayside/internal/execx"
)

var (
	// Engine message, with or without compose's prefix and JSON escaping:
	//   Conflict. The container name "/web" is already in use by container "3f1d...". You have to remove (or rename) ...
	// Older engines say `The name` instead of `The container name`.
	nameClashRe = regexp.MustCompile(`Conflict\. The (?:container )?name \\*"/?([^"\\]+)\\*" is already in use by container \\*"[0-9a-fA-F]+\\*"`)
	// Compose races with a container that vanished while it recreated it.
	noSuchRe = regexp.MustCompile(`No such container: ([0-9A-Za-z][0-9A-Za-z_.-]*)`)
)

// RecoverNameClash extracts from the stderr of a failed `up` the containers
// that block it. For a name conflict it returns the container name (without
// the leading slash); for "No such container: <id>" it returns that id. Each
// entry appears once, in order of appearance. The caller must check what each
// entry is before removing anything.
func RecoverNameClash(stderr string) []string {
	type hit struct {
		pos  int
		name string
	}
	var hits []hit
	for _, m := range nameClashRe.FindAllStringSubmatchIndex(stderr, -1) {
		hits = append(hits, hit{m[0], stderr[m[2]:m[3]]})
	}
	for _, m := range noSuchRe.FindAllStringSubmatchIndex(stderr, -1) {
		hits = append(hits, hit{m[0], stderr[m[2]:m[3]]})
	}
	// Merge the two kinds in order of appearance.
	for i := 1; i < len(hits); i++ {
		for j := i; j > 0 && hits[j].pos < hits[j-1].pos; j-- {
			hits[j], hits[j-1] = hits[j-1], hits[j]
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, h := range hits {
		if !seen[h.name] {
			seen[h.name] = true
			out = append(out, h.name)
		}
	}
	return out
}

// ContainerManager is the part of docker.Engine that recovery needs.
type ContainerManager interface {
	ContainerState(ctx context.Context, ref string) (state string, found bool, err error)
	RemoveContainer(ctx context.Context, ref string) error
}

// removable lists the docker states in which a container is certainly not
// doing anything and may be removed.
func removable(state string) bool {
	switch state {
	case "exited", "created", "dead":
		return true
	}
	return false
}

// UpWithRecovery runs Up and, when it fails on a container name clash,
// removes the conflicting containers that are not running and retries Up
// exactly once. A container in any state other than exited, created or dead
// is never removed. removed lists what was removed. When nothing could be
// freed the original error is returned without a retry.
func UpWithRecovery(ctx context.Context, c Compose, m ContainerManager, o UpOpts) (removed []string, err error) {
	err = c.Up(ctx, o)
	if err == nil {
		return nil, nil
	}
	candidates := RecoverNameClash(execx.StderrOf(err))
	if len(candidates) == 0 {
		return nil, err
	}
	retry := false
	for _, ref := range candidates {
		state, found, serr := m.ContainerState(ctx, ref)
		if serr != nil {
			return removed, fmt.Errorf("%w (recovery: inspect %s: %v)", err, ref, serr)
		}
		switch {
		case !found:
			retry = true // already gone: the clash may have been transient
		case removable(state):
			if rerr := m.RemoveContainer(ctx, ref); rerr != nil {
				return removed, fmt.Errorf("%w (recovery: remove %s: %v)", err, ref, rerr)
			}
			removed = append(removed, ref)
			retry = true
		}
	}
	if !retry {
		return nil, err
	}
	if err2 := c.Up(ctx, o); err2 != nil {
		return removed, fmt.Errorf("compose up failed again after removing %v: %w", removed, err2)
	}
	return removed, nil
}
