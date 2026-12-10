package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/forge"
	"github.com/jfrmorales/quayside/internal/gitops"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

// Checker reads the CI verdict of a commit; *forge.Client implements it.
type Checker interface {
	Check(ctx context.Context, repo, sha string) (forge.Verdict, string, error)
}

// Gate waits until the head of a gated project has a green CI, and returns
// that commit so the deploy is pinned to it: a push that lands meanwhile
// cannot slip an unchecked commit in.
type Gate struct {
	Git gitops.Git
	// Every is how often the statuses are read while CI runs (15s when 0).
	Every time.Duration
	// NoneGrace is how long a commit with no status at all is given for its
	// CI to start before it counts as skipped by the CI (3m when 0).
	NoneGrace time.Duration
	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
}

// GateResult is the outcome of Gate.Wait.
type GateResult struct {
	Pin     string // the green commit; empty unless Verdict is Green
	Verdict forge.Verdict
	Detail  string
}

func (g *Gate) defaults() {
	if g.Every <= 0 {
		g.Every = 15 * time.Second
	}
	if g.NoneGrace <= 0 {
		g.NoneGrace = 3 * time.Minute
	}
	if g.Now == nil {
		g.Now = time.Now
	}
	if g.Sleep == nil {
		g.Sleep = pipeline.RealClock{}.Sleep
	}
}

// Wait follows the head of proj's branch until its CI is green or red, the
// commit turns out to have no CI, or wait runs out (Pending).
func (g *Gate) Wait(ctx context.Context, c Checker, proj config.Project, wait time.Duration) (GateResult, error) {
	g.defaults()
	repo, err := config.RepoPath(proj.ForgeRepo, proj.Repo)
	if err != nil {
		return GateResult{}, err
	}
	branch := proj.Branch
	if branch == "" {
		if branch, err = g.Git.DefaultBranch(ctx, proj.Path); err != nil {
			return GateResult{}, err
		}
	}
	deadline := g.Now().Add(wait)
	var head string
	var seen time.Time
	for {
		h, err := g.Git.RemoteHead(ctx, proj.Path, branch)
		if err != nil {
			return GateResult{}, err
		}
		if h != head {
			head, seen = h, g.Now() // a new push restarts the grace period
		}
		v, detail, err := c.Check(ctx, repo, head)
		if err != nil {
			return GateResult{}, err
		}
		switch {
		case v == forge.Green:
			return GateResult{Pin: head, Verdict: v, Detail: detail}, nil
		case v == forge.Red:
			return GateResult{Verdict: v, Detail: detail}, nil
		case v == forge.None && g.Now().Sub(seen) >= g.NoneGrace:
			return GateResult{Verdict: v, Detail: detail}, nil
		case !g.Now().Before(deadline):
			return GateResult{Verdict: forge.Pending, Detail: "gave up " + detail}, nil
		}
		if err := g.Sleep(ctx, g.Every); err != nil {
			return GateResult{}, err
		}
	}
}

// Gated reports whether a request goes through the CI gate: a gated project
// triggered by the webhook or the poller. Manual and SSH deploys are not
// gated, because whoever called them already decided.
func Gated(proj config.Project, trigger string) bool {
	return proj.Gate == config.GateCI && (trigger == "webhook" || trigger == "poll")
}

// Reporter writes a deploy's result as a commit status.
type Reporter interface {
	SetStatus(ctx context.Context, repo, sha string, state forge.State, description, targetURL string) error
}

// Report posts the outcome of a recorded deploy as the "quayside/deploy"
// status of its commit. Runs without a store row or without a sha (rejected
// before the sync, up to date, skipped by the gate) are not reported.
func Report(ctx context.Context, r Reporter, proj config.Project, statusURL string, project string, o pipeline.Outcome) error {
	if o.DeployID == 0 || o.SHA == "" {
		return nil
	}
	repo, err := config.RepoPath(proj.ForgeRepo, proj.Repo)
	if err != nil {
		return err
	}
	var state forge.State
	switch o.Result {
	case store.ResultSucceeded:
		state = forge.StateSuccess
	case store.ResultWarning:
		state = forge.StateSuccess
	case store.ResultAborted:
		state = forge.StateError
	default:
		state = forge.StateFailure
	}
	desc := fmt.Sprintf("deploy #%d %s", o.DeployID, o.Result)
	if o.FailedStep != "" {
		desc += " at " + o.FailedStep
	}
	if o.Result == store.ResultWarning && len(o.Warnings) > 0 {
		desc += ": " + o.Warnings[0]
	}
	target := ""
	if statusURL != "" {
		target = fmt.Sprintf("%s/p/%s/deploys/%d", strings.TrimRight(statusURL, "/"), project, o.DeployID)
	}
	return r.SetStatus(ctx, repo, o.SHA, state, desc, target)
}
