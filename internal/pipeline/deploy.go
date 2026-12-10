package pipeline

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/health"
	"github.com/jfrmorales/quayside/internal/hooks"
	"github.com/jfrmorales/quayside/internal/imageref"
	"github.com/jfrmorales/quayside/internal/lock"
	"github.com/jfrmorales/quayside/internal/secrets"
	"github.com/jfrmorales/quayside/internal/store"
)

// tree is a project's checked-out configuration.
type tree struct {
	pf         *config.ProjectFile
	composeDir string
	files      []string // relative to composeDir
}

func (t tree) absFiles() []string {
	out := make([]string, len(t.files))
	for i, f := range t.files {
		out[i] = filepath.Join(t.composeDir, f)
	}
	return out
}

// loadTree reads .quayside.yaml from the working tree of a project. Problems
// are returned as a single error listing all of them.
func loadTree(proj config.Project) (tree, error) {
	pf, _, ps, err := config.LoadProjectFile(proj.Path)
	if err != nil {
		return tree{}, err
	}
	if len(ps) > 0 {
		lines := make([]string, len(ps))
		for i, p := range ps {
			lines[i] = p.String()
		}
		return tree{}, &configError{strings.Join(lines, "; ")}
	}
	return tree{pf: pf, composeDir: filepath.Join(proj.Path, pf.Compose.Dir), files: pf.Compose.Files}, nil
}

type configError struct{ msg string }

func (e *configError) Error() string { return "invalid " + config.ProjectFileName + ": " + e.msg }

// Deploy runs the pipeline for req.Project. The error is non-nil only when
// the run could not even be recorded (store or log failure); every other
// outcome, failures included, is in the Outcome.
func Deploy(ctx context.Context, d Deps, req Request) (Outcome, error) {
	d = d.withDefaults()
	s, early, err := d.begin(ctx, req.Project, req.Trigger)
	if s == nil {
		if early == nil {
			return Outcome{Project: req.Project, Result: store.ResultFailed}, err
		}
		return *early, err
	}
	defer s.close()
	s.pin = req.Pin
	return s.deploy(ctx), nil
}

// MessageUpToDate is the Outcome message of a deploy that DeployIfNeeded
// skipped because nothing changed.
const MessageUpToDate = "up to date"

// DeployIfNeeded runs Deploy unless force is false and the remote head is
// already deployed with a good result (see UpToDate). A skipped deploy has
// no store row and no log: its Outcome is succeeded with MessageUpToDate. When
// the remote cannot be asked, it deploys anyway.
func DeployIfNeeded(ctx context.Context, d Deps, req Request, force bool) (Outcome, error) {
	if _, ok := d.Host.Projects[req.Project]; ok && !force {
		var sha string
		var upToDate bool
		var err error
		if req.Pin != "" {
			// The gate chose the commit: compare with it, not with the head.
			sha, upToDate = req.Pin, deployedGood(ctx, d, req.Project, req.Pin)
		} else {
			sha, upToDate, err = UpToDate(ctx, d, req.Project)
		}
		switch {
		case err != nil:
			if d.Stdout != nil {
				fmt.Fprintf(d.Stdout, "cannot check the remote head (%v); deploying anyway\n", err)
			}
		case upToDate:
			if d.Stdout != nil {
				fmt.Fprintf(d.Stdout, "%s is up to date at %.12s; use --force to redeploy it\n", req.Project, sha)
			}
			return Outcome{Project: req.Project, SHA: sha, Result: store.ResultSucceeded, Message: MessageUpToDate}, nil
		}
	}
	return Deploy(ctx, d, req)
}

// deployedGood reports whether sha is the deployed commit of project and its
// last deploy was good.
func deployedGood(ctx context.Context, d Deps, project, sha string) bool {
	p, err := d.Store.GetProject(ctx, project)
	if err != nil || p.Hold || p.CurrentSHA != sha {
		return false
	}
	last, err := d.Store.LatestDeploy(ctx, project)
	return err == nil && (last.Result == store.ResultSucceeded || last.Result == store.ResultWarning)
}

func (s *session) deploy(ctx context.Context) Outcome {
	d, proj := s.d, s.proj

	// Hold: a rolled-back project is not deployed until released.
	s.step(StepHold)
	switch p, err := d.Store.GetProject(ctx, s.project); {
	case err == nil && p.Hold:
		return s.reject(StepHold, fmt.Sprintf("project is in hold (rolled back to %s); run `quayside release %s` to deploy the head",
			short(p.HoldSHA), s.project))
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return s.fail(StepHold, err)
	}

	// 2. branch
	s.step(StepBranch)
	branch := proj.Branch
	if branch == "" {
		b, err := d.Git.DefaultBranch(ctx, proj.Path)
		if err != nil {
			return s.fail(StepBranch, err)
		}
		branch = b
	}
	s.logf("branch %s", branch)

	// 3. sync
	s.step(StepSync)
	if s.pin != "" {
		s.logf("pinned to %s", short(s.pin))
	}
	sha, prev, err := d.Git.Sync(ctx, proj.Path, branch, s.pin)
	if err != nil {
		return s.fail(StepSync, err)
	}
	s.sha, s.prev = sha, prev
	_ = d.Store.SetDeploySHA(ctx, s.id, sha, prev)
	s.logf("%s -> %s", short(prev), short(sha))

	// 4. config from the synced tree
	s.step(StepConfig)
	t, err := loadTree(proj)
	if err != nil {
		var ce *configError
		if errors.As(err, &ce) {
			return s.reject(StepConfig, err.Error())
		}
		return s.fail(StepConfig, err)
	}

	// 5. secrets
	s.step(StepSecrets)
	if err := s.applySecrets(ctx, t); err != nil {
		return s.fail(StepSecrets, err)
	}

	hr := d.Hooks(hooks.Runner{
		RepoRoot: proj.Path, LegacyBash: t.pf.Hooks.LegacyBash,
		Timeout: t.pf.Hooks.Timeout.D(), Logf: s.logf,
	})
	henv := hooks.Env{
		Project: s.project, SHA: sha, PrevSHA: prev, Branch: branch,
		ComposeDir: t.composeDir, ComposeFile: t.absFiles(), DeployID: fmt.Sprint(s.id),
	}
	runHook := func(phase hooks.Phase) error {
		s.step(string(phase))
		ran, err := hr.Run(ctx, phase, henv, s.out)
		if err == nil && !ran {
			s.logf("no %s hook", phase)
		}
		return err
	}

	// 6. pre-deploy: nothing has changed yet, so a failure aborts cleanly.
	if err := runHook(hooks.PreDeploy); err != nil {
		return s.fail(string(hooks.PreDeploy), err)
	}

	cmp := d.Compose(ComposeSpec{Dir: t.composeDir, Files: t.files, Stdout: s.out, Stderr: s.out})
	s.step(StepCompose)
	model, err := cmp.Config(ctx)
	if err != nil {
		return s.fail(StepCompose, err)
	}
	built, err := model.BuiltImages()
	if err != nil {
		return s.fail(StepCompose, err)
	}
	for _, b := range built {
		s.logf("built image: %s (service %s)", b.Ref(), b.Service)
	}

	// 7-9. build, serialized by the global build lock.
	s.step(StepBuild)
	if err := s.build(ctx, cmp); err != nil {
		return s.fail(StepBuild, err)
	}

	// 10. up
	s.step(StepUp)
	s.upDone = true // from here on the containers may have changed
	removed, err := compose.UpWithRecovery(ctx, cmp, d.Engine, compose.UpOpts{NoBuild: true})
	if len(removed) > 0 {
		s.logf("removed stale containers that blocked the name: %s", strings.Join(removed, ", "))
	}
	if err != nil {
		return s.fail(StepUp, err)
	}

	// 11. health gate
	s.step(StepHealth)
	if msg, err := s.gate(ctx, cmp, t.pf.Health); err != nil {
		return s.fail(StepHealth, err)
	} else if msg != "" {
		s.warn("%s", msg)
	}

	// 12. post-deploy and smoke-test: a failure is red and nothing is tagged.
	for _, ph := range []hooks.Phase{hooks.PostDeploy, hooks.SmokeTest} {
		if err := runHook(ph); err != nil {
			return s.fail(string(ph), err)
		}
	}

	// 13. tag the built images so that there is something to roll back to.
	s.step(StepTag)
	if len(built) == 0 {
		s.logf("no built images: nothing to tag (git revert is the rollback)")
		for _, svc := range model.Services {
			if !svc.HasBuild && !imageref.IsDigestPinned(svc.Image) {
				s.warn("service %s uses image %q, which is neither built here nor pinned by digest", svc.Name, svc.Image)
			}
		}
	} else if err := s.tagAndRetain(ctx, built, t.pf.Rollback.Keep); err != nil {
		return s.fail(StepTag, err)
	}

	// 14. prune under the build lock. Housekeeping never fails a good deploy.
	s.step(StepPrune)
	if err := Prune(ctx, d, false, s.out); err != nil {
		s.logf("prune: %v", err)
	}

	// 15. record
	s.step(StepRecord)
	if err := d.Store.SetCurrent(ctx, s.project, sha, true); err != nil {
		return s.fail(StepRecord, err)
	}
	if len(s.warnings) > 0 {
		return s.finish(store.ResultWarning, "", strings.Join(s.warnings, "; "))
	}
	return s.finish(store.ResultSucceeded, "", "")
}

// applySecrets updates the central sources the project uses, then decrypts
// and writes its secrets. The decrypted values are registered with the
// redactor before anything else can print.
func (s *session) applySecrets(ctx context.Context, t tree) error {
	d := s.d
	if len(s.proj.Secrets) == 0 {
		s.logf("no secrets configured")
		return nil
	}
	if err := s.pullSources(ctx); err != nil {
		return err
	}
	items, err := secrets.Resolve(s.proj, secrets.ResolveOptions{ComposeDir: t.composeDir, Sources: d.Host.SecretSources})
	if err != nil {
		return err
	}
	rep, err := secrets.Apply(ctx, items, d.Decryptor)
	s.addValues(rep.Values...)
	for _, it := range rep.Items {
		state := "unchanged"
		if it.Changed {
			state = "updated"
		}
		s.logf("secret %s: %s", it.Dest, state)
	}
	return err
}

// pullSources fast-forwards every central secrets source the project uses,
// each under that source's own lock.
func (s *session) pullSources(ctx context.Context) error {
	seen := map[string]bool{}
	for _, sec := range s.proj.Secrets {
		if sec.Source == config.SecretSourceRepo || seen[sec.Source] {
			continue
		}
		seen[sec.Source] = true
		src := s.d.Host.SecretSources[sec.Source]
		if err := PullSource(ctx, s.d, sec.Source, src); err != nil {
			return err
		}
		s.logf("secrets source %s up to date", sec.Source)
	}
	return nil
}

// PullSource fast-forwards one central secrets source under its lock.
func PullSource(ctx context.Context, d Deps, name string, src config.SecretSource) error {
	lk, err := lock.Acquire(ctx, lock.SecretsSource(d.Host.StateDir, name))
	if err != nil {
		return fmt.Errorf("lock secrets source %s: %w", name, err)
	}
	defer lk.Release()
	if _, err := d.Git.PullFFOnly(ctx, src.Path); err != nil {
		return fmt.Errorf("update secrets source %s: %w", name, err)
	}
	return nil
}

// build takes a build slot, builds with --pull and releases the slot.
func (s *session) build(ctx context.Context, cmp compose.Compose) error {
	lk, err := lock.AcquireBuild(ctx, s.d.Host.StateDir, s.d.Host.BuildConcurrency)
	if err != nil {
		return fmt.Errorf("build slot: %w", err)
	}
	defer lk.Release()
	return cmp.Build(ctx, true)
}

// gate polls the project's containers until the health gate decides. It
// returns a warning text when the deploy passed with a caveat.
func (s *session) gate(ctx context.Context, cmp compose.Compose, h config.Health) (warning string, err error) {
	opt := health.Options{Timeout: h.Timeout.D(), StableAfter: h.StableAfter.D(), MaxRestarts: h.MaxRestarts}
	clk := s.d.Clock
	start := clk.Now()
	cs, err := cmp.Containers(ctx)
	if err != nil {
		return "", err
	}
	base := health.NewBaseline(cs)
	last := ""
	for {
		res := health.Evaluate(cs, base, start, clk.Now(), opt)
		if sum := summarize(res); sum != last {
			last = sum
			s.logf("health: %s", sum)
		}
		switch res.Decision {
		case health.Pass:
			return "", nil
		case health.PassWithWarning:
			return "health still starting at the timeout (" + opt.Timeout.String() + "): " + failing(res, health.Wait), nil
		case health.Failed:
			why := failing(res, health.Fail)
			if why == "" {
				why = res.Reason
			}
			return "", fmt.Errorf("health gate failed: %s", why)
		}
		if err := clk.Sleep(ctx, s.d.PollInterval); err != nil {
			return "", err
		}
		if cs, err = cmp.Containers(ctx); err != nil {
			return "", err
		}
	}
}

func summarize(r health.Result) string {
	if len(r.Containers) == 0 {
		return string(r.Decision) + ": " + r.Reason
	}
	parts := make([]string, len(r.Containers))
	for i, v := range r.Containers {
		parts[i] = fmt.Sprintf("%s=%s (%s)", v.Name, v.Status, v.Reason)
	}
	return string(r.Decision) + ": " + strings.Join(parts, ", ")
}

func failing(r health.Result, st health.Status) string {
	var parts []string
	for _, v := range r.Containers {
		if v.Status == st {
			parts = append(parts, v.Name+": "+v.Reason)
		}
	}
	return strings.Join(parts, "; ")
}
