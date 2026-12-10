// Package server is the v0.2 daemon: a deploy queue with one worker per
// project, the forge webhook, the git poller and the unix-socket API the CLI
// talks to.
package server

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

// Request asks the queue for a deploy of one project. SHA is what the trigger
// believes the head is (webhook payload, poller); it is used only to drop
// duplicates and never decides what gets deployed.
type Request struct {
	Project string
	Trigger string
	SHA     string
	Force   bool
}

// Disposition says what Submit did with a request.
type Disposition string

const (
	// Started: the project was idle and a worker started on it.
	Started Disposition = "started"
	// Queued: a deploy is running; the request is now the pending entry.
	Queued Disposition = "queued"
	// Coalesced: merged into the pending entry, which now carries this
	// request's sha.
	Coalesced Disposition = "coalesced"
	// Duplicate: the running or the pending entry already has this sha.
	Duplicate Disposition = "duplicate"
	// Draining: the daemon is stopping and takes no new work.
	Draining Disposition = "draining"
)

// Job is one queued or running deploy. Several requests may share a Job when
// they are coalesced.
type Job struct {
	ID      int64
	Project string

	mu       sync.Mutex
	trigger  string
	sha      string
	force    bool
	queuedAt time.Time

	started   chan struct{} // closed once the pipeline has a store row
	startOnce sync.Once
	deployID  int64
	logPath   string

	done    chan struct{} // closed when the run is over
	outcome pipeline.Outcome
	err     error
}

func newJob(id int64, r Request, now time.Time) *Job {
	return &Job{
		ID: id, Project: r.Project, trigger: r.Trigger, sha: r.SHA, force: r.Force, queuedAt: now,
		started: make(chan struct{}), done: make(chan struct{}),
	}
}

// merge folds a later request into a pending job: the newest sha and trigger
// win, and force is sticky.
func (j *Job) merge(r Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.sha = r.SHA
	j.trigger = r.Trigger
	j.force = j.force || r.Force
}

func (j *Job) request() Request {
	j.mu.Lock()
	defer j.mu.Unlock()
	return Request{Project: j.Project, Trigger: j.trigger, SHA: j.sha, Force: j.force}
}

func (j *Job) hasSHA(sha string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return sha != "" && j.sha == sha
}

// Started is closed once the deploy has a store row and a log. A job that
// ends before that (up to date, rejected for an unknown project) never
// closes it: wait on Done as well.
func (j *Job) Started() <-chan struct{} { return j.started }

// Deploy returns the store id and log path of the run; valid after Started.
func (j *Job) Deploy() (id int64, logPath string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.deployID, j.logPath
}

// Done is closed when the job is over.
func (j *Job) Done() <-chan struct{} { return j.done }

// Result returns the outcome; valid after Done.
func (j *Job) Result() (pipeline.Outcome, error) { return j.outcome, j.err }

func (j *Job) markStarted(id int64, logPath string) {
	j.startOnce.Do(func() {
		j.mu.Lock()
		j.deployID, j.logPath = id, logPath
		j.mu.Unlock()
		close(j.started)
	})
}

// RunFunc runs one deploy. onStart must be called once the run has a store
// row (pipeline.Deps.OnStart does that).
type RunFunc func(ctx context.Context, r Request, onStart func(deployID int64, logPath string)) (pipeline.Outcome, error)

// Queue runs at most one deploy per project at a time. While a deploy runs,
// later requests collapse into a single pending entry. A running deploy is
// never cancelled by a new request.
type Queue struct {
	run RunFunc
	ctx context.Context
	now func() time.Time

	mu       sync.Mutex
	nextID   int64
	slots    map[string]*slot
	draining bool
	wg       sync.WaitGroup
}

type slot struct {
	running, pending *Job
}

// NewQueue returns a queue whose runs use ctx: cancelling it aborts the
// running deploys, which the pipeline records as aborted.
func NewQueue(ctx context.Context, run RunFunc) *Queue {
	return &Queue{run: run, ctx: ctx, now: time.Now, slots: map[string]*slot{}}
}

// Submit queues a request and returns the job that will serve it.
func (q *Queue) Submit(r Request) (*Job, Disposition) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.draining {
		return nil, Draining
	}
	s := q.slots[r.Project]
	if s == nil {
		s = &slot{}
		q.slots[r.Project] = s
	}
	if !r.Force {
		if s.pending != nil && s.pending.hasSHA(r.SHA) {
			return s.pending, Duplicate
		}
		if s.running != nil && s.running.hasSHA(r.SHA) {
			return s.running, Duplicate
		}
	}
	if s.pending != nil {
		s.pending.merge(r)
		return s.pending, Coalesced
	}
	q.nextID++
	j := newJob(q.nextID, r, q.now())
	if s.running != nil {
		s.pending = j
		return j, Queued
	}
	s.running = j
	q.wg.Add(1)
	go q.work(s, j)
	return j, Started
}

// work runs j, then whatever became pending meanwhile, until the slot is idle.
func (q *Queue) work(s *slot, j *Job) {
	defer q.wg.Done()
	for j != nil {
		out, err := q.run(q.ctx, j.request(), j.markStarted)
		j.outcome, j.err = out, err
		close(j.done)

		q.mu.Lock()
		next := s.pending
		s.pending = nil
		if q.draining && next != nil {
			// Not started: its waiters get a "draining" result. The poller
			// picks the change up again after a restart.
			next.outcome = pipeline.Outcome{Project: next.Project, Result: store.ResultAborted, Message: "the daemon is stopping"}
			close(next.done)
			next = nil
		}
		s.running = next
		q.mu.Unlock()
		j = next
	}
}

// Drain stops the queue from taking or starting work. Pending entries are
// dropped when their running deploy ends. Wait for the running ones with Wait.
func (q *Queue) Drain() {
	q.mu.Lock()
	q.draining = true
	q.mu.Unlock()
}

// Wait blocks until no deploy runs, or until ctx is done.
func (q *Queue) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { q.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Busy reports whether project has a running or pending deploy.
func (q *Queue) Busy(project string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := q.slots[project]
	return s != nil && (s.running != nil || s.pending != nil)
}

// Entry is one job in a Snapshot.
type Entry struct {
	Job      int64     `json:"job"`
	Project  string    `json:"project"`
	State    string    `json:"state"` // "running" or "pending"
	Trigger  string    `json:"trigger"`
	SHA      string    `json:"sha,omitempty"`
	Force    bool      `json:"force,omitempty"`
	QueuedAt time.Time `json:"queued_at"`
	DeployID int64     `json:"deploy_id,omitempty"`
}

// Snapshot lists the running and pending jobs, by project.
func (q *Queue) Snapshot() []Entry {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []Entry
	add := func(j *Job, state string) {
		r := j.request()
		id, _ := j.Deploy()
		out = append(out, Entry{Job: j.ID, Project: j.Project, State: state, Trigger: r.Trigger,
			SHA: r.SHA, Force: r.Force, QueuedAt: j.queuedAt, DeployID: id})
	}
	for _, s := range q.slots {
		if s.running != nil {
			add(s.running, "running")
		}
		if s.pending != nil {
			add(s.pending, "pending")
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Project != out[b].Project {
			return out[a].Project < out[b].Project
		}
		return out[a].Job < out[b].Job
	})
	return out
}
