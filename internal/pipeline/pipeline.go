// Package pipeline runs the deploy pipeline of docs/design.md: lock, sync,
// secrets, hooks, build, up, health gate, tagging, prune and recording. Every
// external effect is injected through Deps, so the whole run is tested with
// fakes and no Docker.
package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/deploylog"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/gitops"
	"github.com/jfrmorales/quayside/internal/hooks"
	"github.com/jfrmorales/quayside/internal/lock"
	"github.com/jfrmorales/quayside/internal/redact"
	"github.com/jfrmorales/quayside/internal/secrets"
	"github.com/jfrmorales/quayside/internal/store"
)

// DefaultPollInterval is how often the health gate looks at the containers.
const DefaultPollInterval = 2 * time.Second

// Clock abstracts time so the health gate does not sleep for real in tests.
type Clock interface {
	Now() time.Time
	// Sleep waits for d or until ctx is done, in which case it returns the
	// context error.
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock is the wall clock.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep implements Clock.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ComposeSpec describes the compose project a deploy works on.
type ComposeSpec struct {
	Dir   string   // absolute compose directory
	Files []string // -f files relative to Dir
	// Stdout and Stderr receive the output of build and up. They are the
	// redacting deploy log writer (nil when the output is not wanted).
	Stdout, Stderr io.Writer
}

// ComposeFactory builds the Compose of one project.
type ComposeFactory func(ComposeSpec) compose.Compose

// HookRunner runs one hook phase. *hooks.Runner implements it.
type HookRunner interface {
	Run(ctx context.Context, phase hooks.Phase, env hooks.Env, out io.Writer) (ran bool, err error)
}

// HookFactory builds the HookRunner for one run.
type HookFactory func(hooks.Runner) HookRunner

// Store is the part of store.Store the pipeline uses.
type Store interface {
	StartDeploy(ctx context.Context, project, sha, prevSHA, trigger, logPath string) (int64, error)
	SetLogPath(ctx context.Context, id int64, logPath string) error
	SetDeploySHA(ctx context.Context, id int64, sha, prevSHA string) error
	FinishDeploy(ctx context.Context, id int64, result, failedStep, msg string) error
	LatestDeploy(ctx context.Context, project string) (*store.Deploy, error)
	ListDeploys(ctx context.Context, project string, limit int) ([]store.Deploy, error)
	SetCurrent(ctx context.Context, project, sha string, good bool) error
	SetHold(ctx context.Context, project, sha string) error
	ReleaseHold(ctx context.Context, project string) error
	GetProject(ctx context.Context, project string) (*store.Project, error)
}

var _ Store = (*store.Store)(nil)

// Deps are the injected effects. The lock directory and the log directory
// are both Host.StateDir.
type Deps struct {
	Host      *config.Host
	Git       gitops.Git
	Compose   ComposeFactory
	Engine    docker.Engine
	Decryptor secrets.Decryptor
	// Hooks builds the hook runner; nil runs the real hooks.Runner.
	Hooks HookFactory
	Store Store
	// Clock defaults to RealClock.
	Clock Clock
	// Stdout also receives the deploy log (nil: file only).
	Stdout io.Writer
	// PollInterval is the health gate period; DefaultPollInterval when 0.
	PollInterval time.Duration
	// OnStart, when set, is called once a run has its store row and its log
	// file, before any step. The daemon uses it to tell a waiting client
	// which deploy to follow.
	OnStart func(deployID int64, logPath string)
}

func (d Deps) withDefaults() Deps {
	if d.Clock == nil {
		d.Clock = RealClock{}
	}
	if d.PollInterval <= 0 {
		d.PollInterval = DefaultPollInterval
	}
	if d.Hooks == nil {
		d.Hooks = func(r hooks.Runner) HookRunner { return &r }
	}
	return d
}

// Request asks for a deploy of one project. Nothing else is trusted from the
// trigger: the branch comes from the host config and the sha from the sync.
type Request struct {
	Project string
	Trigger string // "manual", "ssh", "release", ...; recorded as is
	// Pin, when set, deploys this commit instead of the branch head. Only
	// quayside sets it (the CI gate, after checking the commit's statuses);
	// it must be a full sha on the deployed branch.
	Pin string
}

// Outcome is the result of a deploy, rollback or release.
type Outcome struct {
	DeployID   int64
	Project    string
	SHA        string
	PrevSHA    string
	Result     string // store.Result*
	FailedStep string
	Message    string
	LogPath    string
	Warnings   []string
}

// ResultSkipped is the Result of a run that the CI gate stopped before it
// started. It has no store row.
const ResultSkipped = "skipped"

// ExitCode maps the result to the exit codes of docs/design.md: 0 good,
// 1 failed (or aborted), 2 good with warnings, 3 rejected before any change.
func (o Outcome) ExitCode() int {
	switch o.Result {
	case store.ResultSucceeded, ResultSkipped:
		return 0
	case store.ResultWarning:
		return 2
	case store.ResultRejected:
		return 3
	}
	return 1
}

// Step names, as logged and as recorded in failed_step.
const (
	StepValidate  = "validate"
	StepLock      = "lock"
	StepHold      = "hold"
	StepBranch    = "branch"
	StepSync      = "sync"
	StepConfig    = "load-config"
	StepSecrets   = "secrets"
	StepCompose   = "compose-config"
	StepBuild     = "build"
	StepUp        = "up"
	StepHealth    = "health"
	StepTag       = "tag"
	StepPrune     = "prune"
	StepRecord    = "record"
	StepCheck     = "check-images"
	StepRetag     = "retag"
	StepSetupHold = "set-hold"
)

// session is the shared frame of a deploy or a rollback: the project lock,
// the store row and the redacted deploy log.
type session struct {
	d       Deps
	ctx     context.Context
	project string
	proj    config.Project
	id      int64
	log     *deploylog.Log
	out     *redact.Writer
	lk      *lock.Lock

	values   []string
	warnings []string
	sha      string
	prev     string
	upDone   bool // the running containers may differ from before
	pin      string
}

// begin takes the project lock, creates the store row and opens the log. When
// it returns a nil session the Outcome says why (and nothing was recorded).
func (d Deps) begin(ctx context.Context, project, trigger string) (*session, *Outcome, error) {
	proj, ok := d.Host.Projects[project]
	if !ok {
		return nil, &Outcome{
			Project: project, Result: store.ResultRejected, FailedStep: StepValidate,
			Message: fmt.Sprintf("unknown project %q", project),
		}, nil
	}
	if trigger == "" {
		trigger = "manual"
	}
	path := lock.Project(d.Host.StateDir, project)
	lk, err := lock.TryAcquire(path)
	if errors.Is(err, lock.ErrLocked) {
		if d.Stdout != nil {
			fmt.Fprintf(d.Stdout, "project %s is busy, waiting for its lock\n", project)
		}
		lk, err = lock.Acquire(ctx, path)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, &Outcome{Project: project, Result: store.ResultAborted, FailedStep: StepLock,
				Message: "cancelled while waiting for the project lock"}, nil
		}
		return nil, nil, fmt.Errorf("project lock: %w", err)
	}
	id, err := d.Store.StartDeploy(ctx, project, "", "", trigger, "")
	if err != nil {
		lk.Release()
		return nil, nil, fmt.Errorf("record deploy: %w", err)
	}
	lg, err := deploylog.Create(d.Host.StateDir, project, id, d.Stdout)
	if err != nil {
		_ = d.Store.FinishDeploy(context.WithoutCancel(ctx), id, store.ResultFailed, StepLock, "cannot create the log: "+err.Error())
		lk.Release()
		return nil, nil, fmt.Errorf("create log: %w", err)
	}
	_ = d.Store.SetLogPath(ctx, id, lg.Path())
	s := &session{d: d, ctx: ctx, project: project, proj: proj, id: id, log: lg, lk: lk}
	s.out = redact.NewWriter(lg)
	s.logf("quayside deploy #%d of %s (%s)", id, project, trigger)
	if d.OnStart != nil {
		d.OnStart(id, lg.Path())
	}
	return s, nil, nil
}

func (s *session) close() {
	_ = s.out.Flush()
	_ = s.log.Close()
	_ = s.lk.Release()
}

func (s *session) logf(format string, args ...any) {
	fmt.Fprintf(s.out, format+"\n", args...)
}

func (s *session) step(name string) { s.logf("==> %s", name) }

func (s *session) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.warnings = append(s.warnings, msg)
	s.logf("WARNING: %s", msg)
}

// addValues registers decrypted secret values with the redactor. A value equal
// to the project name is left out: it is usually a database name or user, it is
// not secret, and masking it would blank out every container name.
func (s *session) addValues(v ...string) {
	for _, x := range v {
		if strings.EqualFold(x, s.project) {
			continue
		}
		s.values = append(s.values, x)
		s.out.Add(x)
	}
}

// mask redacts registered secrets in a string that is stored outside the log.
func (s *session) mask(msg string) string {
	var b bytes.Buffer
	w := redact.NewWriter(&b, s.values...)
	_, _ = w.Write([]byte(msg))
	_ = w.Flush()
	return b.String()
}

// finish records the final result, logs it and returns the Outcome.
func (s *session) finish(result, step, msg string) Outcome {
	msg = s.mask(msg)
	bg := context.WithoutCancel(s.ctx)
	if result != store.ResultSucceeded && result != store.ResultWarning && s.upDone && s.sha != "" {
		_ = s.d.Store.SetCurrent(bg, s.project, s.sha, false)
	}
	if err := s.d.Store.FinishDeploy(bg, s.id, result, step, msg); err != nil {
		s.logf("WARNING: cannot record the result: %v", err)
	}
	line := "==> result: " + result
	if step != "" {
		line += " at step " + step
	}
	if msg != "" {
		line += ": " + msg
	}
	s.logf("%s", line)
	return Outcome{
		DeployID: s.id, Project: s.project, SHA: s.sha, PrevSHA: s.prev, Result: result,
		FailedStep: step, Message: msg, LogPath: s.log.Path(), Warnings: s.warnings,
	}
}

// fail finishes the run as failed, or as aborted when the context is done.
func (s *session) fail(step string, err error) Outcome {
	if s.ctx.Err() != nil {
		return s.finish(store.ResultAborted, step, fmt.Sprintf("cancelled: %v", err))
	}
	return s.finish(store.ResultFailed, step, err.Error())
}

func (s *session) reject(step, msg string) Outcome {
	return s.finish(store.ResultRejected, step, msg)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
