package pipeline

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/retention"
)

// QSTag returns the rollback tag of a sha for a repository: "<repo>:qs-<sha12>".
func QSTag(repo, sha string) string { return repo + ":" + retention.QSTagPrefix + short(sha) }

// repos returns the distinct repositories of the built images, in order.
func repos(built []compose.BuiltImage) []string {
	var out []string
	seen := map[string]bool{}
	for _, b := range built {
		if !seen[b.Repository] {
			seen[b.Repository] = true
			out = append(out, b.Repository)
		}
	}
	return out
}

// tagAndRetain tags every built image <repo>:qs-<sha12> and then keeps only
// the newest keep qs tags per repository. All built images must be tagged,
// otherwise the deploy is red: there would be nothing to roll back to.
func (s *session) tagAndRetain(ctx context.Context, built []compose.BuiltImage, keep int) error {
	eng := s.d.Engine
	done := map[string]bool{}
	for _, b := range built {
		dst := QSTag(b.Repository, s.sha)
		if done[dst] {
			continue
		}
		done[dst] = true
		if err := eng.Tag(ctx, b.Ref(), dst); err != nil {
			return fmt.Errorf("tag %s as %s: %w", b.Ref(), dst, err)
		}
		s.logf("tagged %s", dst)
	}

	imgs, err := eng.ListImages(ctx)
	if err != nil {
		s.logf("retention: list images: %v", err)
		return nil // the tags exist; only the cleanup is skipped
	}
	for _, repo := range repos(built) {
		tags := qsTags(imgs, repo)
		for _, name := range retention.TagsToPrune(tags, keep) {
			if name == retention.QSTagPrefix+short(s.sha) {
				continue // never drop the tag just made
			}
			ref := repo + ":" + name
			if err := eng.RemoveTag(ctx, ref); err != nil {
				s.logf("retention: cannot remove %s: %v", ref, err)
				continue
			}
			s.logf("retention: removed %s", ref)
		}
	}
	return nil
}

// qsTags lists the qs-* tags of repo with the time each was last applied.
func qsTags(imgs []docker.Image, repo string) []retention.Tag {
	prefix := repo + ":" + retention.QSTagPrefix
	seen := map[string]int{}
	var out []retention.Tag
	for _, img := range imgs {
		for _, rt := range img.RepoTags {
			if !strings.HasPrefix(rt, prefix) {
				continue
			}
			name := strings.TrimPrefix(rt, repo+":")
			if i, ok := seen[name]; ok {
				if img.LastTagTime.After(out[i].LastTagTime) {
					out[i].LastTagTime = img.LastTagTime
				}
				continue
			}
			seen[name] = len(out)
			out = append(out, retention.Tag{Name: name, LastTagTime: img.LastTagTime})
		}
	}
	return out
}

// Target is a point a project can be rolled back to.
type Target struct {
	SHA  string // first 12 characters of the commit
	Tag  string // "qs-<sha12>"
	Time time.Time
}

// targets returns the qs tags present for every built image, newest first.
func targets(imgs []docker.Image, built []compose.BuiltImage) []Target {
	rs := repos(built)
	if len(rs) == 0 {
		return nil
	}
	var common map[string]time.Time
	for _, repo := range rs {
		cur := map[string]time.Time{}
		for _, t := range qsTags(imgs, repo) {
			cur[t.Name] = t.LastTagTime
		}
		if common == nil {
			common = cur
			continue
		}
		for name := range common {
			if _, ok := cur[name]; !ok {
				delete(common, name)
			}
		}
	}
	out := make([]Target, 0, len(common))
	for name, at := range common {
		out = append(out, Target{SHA: strings.TrimPrefix(name, retention.QSTagPrefix), Tag: name, Time: at})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.After(out[j].Time)
		}
		return out[i].Tag > out[j].Tag
	})
	return out
}

// PruneMinAge is how long an unused image must have been untouched before
// prune removes it.
const PruneMinAge = 24 * time.Hour
