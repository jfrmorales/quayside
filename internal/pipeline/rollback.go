package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/store"
)

// RollbackWarnings are printed (and logged) after a rollback: what it does
// not undo.
var RollbackWarnings = []string{
	"database migrations were NOT reverted",
	"the code in the working tree was NOT changed: it still holds the newer commit",
	"secrets were NOT touched",
}

// rollbackInfo loads what a rollback needs: the tree and the built images.
func (d Deps) rollbackInfo(ctx context.Context, project string) (tree, compose.Compose, []compose.BuiltImage, error) {
	proj, ok := d.Host.Projects[project]
	if !ok {
		return tree{}, nil, nil, fmt.Errorf("unknown project %q", project)
	}
	t, err := loadTree(proj)
	if err != nil {
		return tree{}, nil, nil, err
	}
	cmp := d.Compose(ComposeSpec{Dir: t.composeDir, Files: t.files})
	model, err := cmp.Config(ctx)
	if err != nil {
		return tree{}, nil, nil, err
	}
	built, err := model.BuiltImages()
	if err != nil {
		return tree{}, nil, nil, err
	}
	return t, cmp, built, nil
}

// ListRollbackTargets lists the commits whose qs-<sha12> tag exists for every
// built image of the project, newest first.
func ListRollbackTargets(ctx context.Context, d Deps, project string) ([]Target, error) {
	d = d.withDefaults()
	_, _, built, err := d.rollbackInfo(ctx, project)
	if err != nil {
		return nil, err
	}
	imgs, err := d.Engine.ListImages(ctx)
	if err != nil {
		return nil, err
	}
	return targets(imgs, built), nil
}

// Rollback re-tags every built image <repo>:qs-<sha12> to its compose tag and
// restarts the project from those images, without building or pulling. It is
// all or nothing: when one image lacks its qs tag nothing is changed. A
// rollback puts the project in hold; Release leaves it.
func Rollback(ctx context.Context, d Deps, project, sha string) (Outcome, error) {
	d = d.withDefaults()
	sha = strings.ToLower(strings.TrimSpace(sha))
	s, early, err := d.begin(ctx, project, "rollback")
	if s == nil {
		if early == nil {
			return Outcome{Project: project, Result: store.ResultFailed}, err
		}
		return *early, err
	}
	defer s.close()
	return s.rollback(ctx, sha), nil
}

func (s *session) rollback(ctx context.Context, arg string) Outcome {
	d := s.d
	s.step(StepConfig)
	t, cmp, built, err := d.rollbackInfo(ctx, s.project)
	if err != nil {
		return s.fail(StepConfig, err)
	}
	if arg == "" {
		return s.reject(StepValidate, "a sha is required")
	}
	if len(built) == 0 {
		return s.fail(StepCheck, errors.New("the project has no built images, so there is nothing to roll back to (use git revert)"))
	}

	// Resolve an abbreviated sha against the tags that exist, and a full sha
	// to its first 12 characters.
	s.step(StepCheck)
	sha12 := short(arg)
	if len(arg) < 12 {
		imgs, err := d.Engine.ListImages(ctx)
		if err != nil {
			return s.fail(StepCheck, err)
		}
		var match []string
		for _, tg := range targets(imgs, built) {
			if strings.HasPrefix(tg.SHA, arg) {
				match = append(match, tg.SHA)
			}
		}
		if len(match) != 1 {
			return s.fail(StepCheck, fmt.Errorf("sha %q matches %d rollback targets (need exactly 1)", arg, len(match)))
		}
		sha12 = match[0]
	}
	s.sha = s.fullSHA(ctx, sha12)
	cur, _ := d.Store.GetProject(ctx, s.project)
	if cur != nil {
		s.prev = cur.CurrentSHA
	}
	_ = d.Store.SetDeploySHA(ctx, s.id, s.sha, s.prev)

	var missing []string
	for _, repo := range repos(built) {
		ref := QSTag(repo, sha12)
		ok, err := d.Engine.ImageExists(ctx, ref)
		if err != nil {
			return s.fail(StepCheck, err)
		}
		if !ok {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		return s.fail(StepCheck, fmt.Errorf("cannot roll back to %s, missing: %s (nothing was changed)", sha12, strings.Join(missing, ", ")))
	}

	s.step(StepRetag)
	for _, b := range built {
		src := QSTag(b.Repository, sha12)
		if err := d.Engine.Tag(ctx, src, b.Ref()); err != nil {
			return s.fail(StepRetag, fmt.Errorf("tag %s as %s: %w", src, b.Ref(), err))
		}
		s.logf("tagged %s as %s", src, b.Ref())
	}
	// Images have changed from here on: the next push must not silently undo
	// this, whatever the outcome of the restart.
	if err := d.Store.SetHold(ctx, s.project, s.sha); err != nil {
		return s.fail(StepSetupHold, err)
	}

	s.step(StepUp)
	s.upDone = true
	cmp = d.Compose(ComposeSpec{Dir: t.composeDir, Files: t.files, Stdout: s.out, Stderr: s.out})
	if _, err := cmp.Config(ctx); err != nil { // sets the project name for Containers
		return s.fail(StepUp, err)
	}
	removed, err := compose.UpWithRecovery(ctx, cmp, d.Engine, compose.UpOpts{NoBuild: true, PullNever: true})
	if len(removed) > 0 {
		s.logf("removed stale containers that blocked the name: %s", strings.Join(removed, ", "))
	}
	if err != nil {
		return s.fail(StepUp, err)
	}

	s.step(StepHealth)
	if msg, err := s.gate(ctx, cmp, t.pf.Health); err != nil {
		return s.fail(StepHealth, err)
	} else if msg != "" {
		s.warn("%s", msg)
	}

	s.step(StepRecord)
	if err := d.Store.SetCurrent(ctx, s.project, s.sha, true); err != nil {
		return s.fail(StepRecord, err)
	}
	s.logf("project %s is in hold at %s; run `quayside release %s` to deploy the head again", s.project, short(s.sha), s.project)
	for _, w := range RollbackWarnings {
		s.logf("WARNING: %s", w)
	}
	if len(s.warnings) > 0 {
		return s.finish(store.ResultWarning, "", strings.Join(s.warnings, "; "))
	}
	return s.finish(store.ResultSucceeded, "", "")
}

// fullSHA expands a 12-character sha from the deploy history; it keeps the
// short form when no deploy of the project has it.
func (s *session) fullSHA(ctx context.Context, sha12 string) string {
	ds, err := s.d.Store.ListDeploys(ctx, s.project, 0)
	if err == nil {
		for _, dp := range ds {
			if len(dp.SHA) > len(sha12) && strings.HasPrefix(dp.SHA, sha12) {
				return dp.SHA
			}
		}
	}
	return sha12
}

// Release clears the hold of a project and then runs a normal deploy.
func Release(ctx context.Context, d Deps, project string) (Outcome, error) {
	d = d.withDefaults()
	if _, ok := d.Host.Projects[project]; !ok {
		return Outcome{Project: project, Result: store.ResultRejected, FailedStep: StepValidate,
			Message: fmt.Sprintf("unknown project %q", project)}, nil
	}
	if err := d.Store.ReleaseHold(ctx, project); err != nil {
		return Outcome{Project: project, Result: store.ResultFailed}, fmt.Errorf("release hold: %w", err)
	}
	return Deploy(ctx, d, Request{Project: project, Trigger: "release"})
}

// UpToDate reports whether the remote head of the project is the sha that is
// deployed and the last deploy of the project was good, so a plain deploy
// would change nothing. A project in hold is never up to date.
func UpToDate(ctx context.Context, d Deps, project string) (sha string, upToDate bool, err error) {
	d = d.withDefaults()
	proj, ok := d.Host.Projects[project]
	if !ok {
		return "", false, fmt.Errorf("unknown project %q", project)
	}
	branch := proj.Branch
	if branch == "" {
		if branch, err = d.Git.DefaultBranch(ctx, proj.Path); err != nil {
			return "", false, err
		}
	}
	sha, err = d.Git.RemoteHead(ctx, proj.Path, branch)
	if err != nil {
		return "", false, err
	}
	p, err := d.Store.GetProject(ctx, project)
	if errors.Is(err, store.ErrNotFound) {
		return sha, false, nil
	}
	if err != nil {
		return sha, false, err
	}
	if p.Hold || p.CurrentSHA != sha {
		return sha, false, nil
	}
	last, err := d.Store.LatestDeploy(ctx, project)
	if errors.Is(err, store.ErrNotFound) {
		return sha, false, nil
	}
	if err != nil {
		return sha, false, err
	}
	return sha, last.Result == store.ResultSucceeded || last.Result == store.ResultWarning, nil
}
