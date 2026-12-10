// Package retention decides what housekeeping removes. It is pure: it
// receives inventories and returns names, and never runs anything.
package retention

import (
	"sort"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/docker"
)

// QSTagPrefix starts the tags quayside puts on images it may roll back to.
const QSTagPrefix = "qs-"

// Tag is a ":qs-<sha>" tag of one repository with the time it was last
// applied.
type Tag struct {
	Name        string // tag name, for example "qs-1a2b3c4"
	LastTagTime time.Time
}

// TagsToPrune returns the names of the tags to delete so that only the keep
// most recent remain. A zero LastTagTime counts as the oldest; ties are
// broken by name so the result is deterministic. A negative keep is treated
// as 0. The result is ordered from the newest to the oldest of the tags to
// delete.
func TagsToPrune(existing []Tag, keep int) []string {
	if keep < 0 {
		keep = 0
	}
	if len(existing) <= keep {
		return nil
	}
	sorted := append([]Tag(nil), existing...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].LastTagTime.Equal(sorted[j].LastTagTime) {
			return sorted[i].LastTagTime.After(sorted[j].LastTagTime)
		}
		return sorted[i].Name > sorted[j].Name
	})
	out := make([]string, 0, len(sorted)-keep)
	for _, t := range sorted[keep:] {
		out = append(out, t.Name)
	}
	return out
}

// HasQSTag reports whether any of the repo tags ("repo:tag") is a qs-* tag.
func HasQSTag(repoTags []string) bool {
	for _, rt := range repoTags {
		if strings.HasPrefix(tagOf(rt), QSTagPrefix) {
			return true
		}
	}
	return false
}

// tagOf returns the tag of "repo:tag". A colon before the last slash is a
// registry port, not a tag separator.
func tagOf(ref string) string {
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.LastIndex(ref, "/") > i {
		return ""
	}
	return ref[i+1:]
}

// ImagesToPrune applies the housekeeping rule: an image is removed when no
// container uses it (inUse holds image IDs), it carries no qs-* tag, and its
// LastTagTime is more than minAge before now. A zero LastTagTime (never
// tagged) counts as old. A LastTagTime in the future does not.
func ImagesToPrune(images []docker.Image, inUse map[string]struct{}, now time.Time, minAge time.Duration) []docker.Image {
	var out []docker.Image
	for _, img := range images {
		if img.ID == "" {
			continue
		}
		if _, used := inUse[img.ID]; used {
			continue
		}
		if HasQSTag(img.RepoTags) {
			continue
		}
		if !img.LastTagTime.IsZero() && now.Sub(img.LastTagTime) <= minAge {
			continue
		}
		out = append(out, img)
	}
	return out
}
