package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/gitops"
	"github.com/jfrmorales/quayside/internal/store"
)

// PollStore is the part of the store the poller reads.
type PollStore interface {
	GetProject(ctx context.Context, project string) (*store.Project, error)
	LatestDeploy(ctx context.Context, project string) (*store.Deploy, error)
}

// Poller is the safety net for lost webhooks, and the only trigger on a host
// the forge cannot reach. Every interval it asks each remote for its head and
// queues the projects whose head needs a deploy (see NeedsDeploy).
type Poller struct {
	Host   func() *config.Host
	Git    gitops.Git
	Store  PollStore
	Submit func(Request) (*Job, Disposition)
	// Busy reports whether the queue already has the project; a busy project
	// is skipped, since its deploy fetches the newest head anyway.
	Busy func(project string) bool
	Log  *log.Logger
	// Gate, when set, is asked before queueing a gated project (see Gated):
	// only a commit whose CI is green is queued. A pending CI is asked again
	// on the next pass.
	Gate func(ctx context.Context, proj config.Project, sha string) (ok bool, why string)
	// said remembers the last gate message per project, so a red commit is
	// logged once and not on every pass.
	said map[string]string
	// Timeout bounds the git calls for one project; 30s when 0.
	Timeout time.Duration
}

func (p *Poller) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log.Printf(format, args...)
	}
}

// Run polls at once, then every poll_interval of the current host config,
// until ctx is done.
func (p *Poller) Run(ctx context.Context) {
	for {
		p.Once(ctx)
		t := time.NewTimer(p.Host().PollInterval.D())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Once runs one pass over every project, in name order.
func (p *Poller) Once(ctx context.Context) {
	host := p.Host()
	names := make([]string, 0, len(host.Projects))
	for n := range host.Projects {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if ctx.Err() != nil {
			return
		}
		if p.Busy != nil && p.Busy(n) {
			continue
		}
		sha, why, err := p.check(ctx, n, host.Projects[n])
		if err != nil {
			p.logf("poll %s: %v", n, err)
			continue
		}
		if why == "" {
			continue
		}
		proj := host.Projects[n]
		if p.Gate != nil && Gated(proj, "poll") {
			ok, gwhy := p.Gate(ctx, proj, sha)
			if !ok {
				if p.said == nil {
					p.said = map[string]string{}
				}
				if msg := fmt.Sprintf("%.12s %s", sha, gwhy); p.said[n] != msg {
					p.said[n] = msg
					p.logf("poll %s: not deploying %s", n, msg)
				}
				continue
			}
		}
		j, disp := p.Submit(Request{Project: n, Trigger: "poll", SHA: sha})
		if disp == Draining {
			return
		}
		p.logf("poll %s: %s at %.12s -> %s (job %d)", n, why, sha, disp, j.ID)
	}
}

func (p *Poller) check(ctx context.Context, name string, proj config.Project) (sha, why string, err error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	state, err := p.Store.GetProject(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", "", err
	}
	if state != nil && state.Hold {
		return "", "", nil // nothing is deployed in hold, so do not even ask
	}
	branch := proj.Branch
	if branch == "" {
		if branch, err = p.Git.DefaultBranch(ctx, proj.Path); err != nil {
			return "", "", err
		}
	}
	if sha, err = p.Git.RemoteHead(ctx, proj.Path, branch); err != nil {
		return "", "", err
	}
	last, err := p.Store.LatestDeploy(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", "", err
	}
	return sha, NeedsDeploy(sha, state, last), nil
}

// NeedsDeploy decides whether the poller queues a project whose remote head
// is sha. It returns the reason, or "" to leave the project alone:
//
//   - never deployed: queue it (a project newly added to the host config
//     deploys on the first pass);
//   - the head is deployed and its last deploy was good: nothing to do;
//   - the last attempt was this very sha and it failed or was rejected:
//     leave it, or a broken commit would be retried every interval. A new
//     push or a manual deploy tries again;
//   - otherwise (a new head, or the last attempt was aborted): queue it.
func NeedsDeploy(sha string, state *store.Project, last *store.Deploy) string {
	if last == nil {
		return "never deployed"
	}
	good := last.Result == store.ResultSucceeded || last.Result == store.ResultWarning
	if state != nil && state.CurrentSHA == sha && good {
		return ""
	}
	if last.SHA == sha && (last.Result == store.ResultFailed || last.Result == store.ResultRejected) {
		return ""
	}
	if last.Result == store.ResultRunning {
		return "" // another process (a CLI deploy) is on it
	}
	if last.SHA == sha && last.Result == store.ResultAborted {
		return "retry after an interrupted deploy"
	}
	return "new head"
}
