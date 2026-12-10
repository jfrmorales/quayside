package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

// gatedRunner records runs and blocks each one until released.
type gatedRunner struct {
	mu      sync.Mutex
	runs    []Request
	release chan struct{}
	entered chan Request
}

func newGatedRunner() *gatedRunner {
	return &gatedRunner{release: make(chan struct{}, 16), entered: make(chan Request, 16)}
}

func (g *gatedRunner) run(ctx context.Context, r Request, onStart func(int64, string)) (pipeline.Outcome, error) {
	g.mu.Lock()
	g.runs = append(g.runs, r)
	n := int64(len(g.runs))
	g.mu.Unlock()
	onStart(n, "/logs/"+r.Project)
	g.entered <- r
	select {
	case <-g.release:
	case <-ctx.Done():
		return pipeline.Outcome{Project: r.Project, Result: store.ResultAborted}, nil
	}
	return pipeline.Outcome{Project: r.Project, SHA: r.SHA, Result: store.ResultSucceeded, DeployID: n}, nil
}

func (g *gatedRunner) waitEntered(t *testing.T) Request {
	t.Helper()
	select {
	case r := <-g.entered:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no run started")
		return Request{}
	}
}

func waitDone(t *testing.T, j *Job) pipeline.Outcome {
	t.Helper()
	select {
	case <-j.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("job %d did not finish", j.ID)
	}
	o, _ := j.Result()
	return o
}

func TestQueueCoalescesWhileRunning(t *testing.T) {
	g := newGatedRunner()
	q := NewQueue(context.Background(), g.run)

	j1, d := q.Submit(Request{Project: "shop", Trigger: "webhook", SHA: "a"})
	if d != Started {
		t.Fatalf("first: %s", d)
	}
	g.waitEntered(t)
	<-j1.Started()
	if id, path := j1.Deploy(); id != 1 || path != "/logs/shop" {
		t.Errorf("deploy = %d %s", id, path)
	}

	j2, d := q.Submit(Request{Project: "shop", Trigger: "webhook", SHA: "b"})
	if d != Queued {
		t.Errorf("second: %s", d)
	}
	j3, d := q.Submit(Request{Project: "shop", Trigger: "webhook", SHA: "c"})
	if d != Coalesced || j3 != j2 {
		t.Errorf("third: %s, same job %v", d, j3 == j2)
	}
	// The sha of the running deploy and of the pending one are duplicates.
	if j, d := q.Submit(Request{Project: "shop", Trigger: "poll", SHA: "a"}); d != Duplicate || j != j1 {
		t.Errorf("running sha: %s", d)
	}
	if j, d := q.Submit(Request{Project: "shop", Trigger: "poll", SHA: "c"}); d != Duplicate || j != j2 {
		t.Errorf("pending sha: %s", d)
	}
	// Other projects do not wait.
	if _, d := q.Submit(Request{Project: "blog", Trigger: "manual"}); d != Started {
		t.Errorf("other project: %s", d)
	}
	g.waitEntered(t)

	if got := len(q.Snapshot()); got != 3 {
		t.Errorf("snapshot has %d entries, want 3: %+v", got, q.Snapshot())
	}

	g.release <- struct{}{}
	g.release <- struct{}{}
	r := g.waitEntered(t)
	if r.SHA != "c" || r.Project != "shop" {
		t.Errorf("pending ran as %+v, want shop at c", r)
	}
	g.release <- struct{}{}
	waitDone(t, j1)
	if o := waitDone(t, j2); o.SHA != "c" {
		t.Errorf("pending outcome %+v", o)
	}
	if err := q.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(g.runs) != 3 {
		t.Errorf("%d runs, want 3 (three quick pushes give two deploys): %+v", len(g.runs), g.runs)
	}
	if q.Busy("shop") {
		t.Error("shop still busy")
	}
}

func TestQueueForceIsNotADuplicate(t *testing.T) {
	g := newGatedRunner()
	q := NewQueue(context.Background(), g.run)
	q.Submit(Request{Project: "shop", SHA: "a"})
	g.waitEntered(t)
	j, d := q.Submit(Request{Project: "shop", SHA: "a", Force: true})
	if d != Queued {
		t.Fatalf("forced: %s", d)
	}
	q.Submit(Request{Project: "shop", Trigger: "manual"}) // merges into it
	if r := j.request(); !r.Force || r.Trigger != "manual" {
		t.Errorf("merged request %+v: force must stick", r)
	}
	g.release <- struct{}{}
	g.waitEntered(t)
	g.release <- struct{}{}
	waitDone(t, j)
}

func TestQueueDrainDropsPendingAndRefusesWork(t *testing.T) {
	g := newGatedRunner()
	q := NewQueue(context.Background(), g.run)
	j1, _ := q.Submit(Request{Project: "shop", SHA: "a"})
	g.waitEntered(t)
	j2, _ := q.Submit(Request{Project: "shop", SHA: "b"})
	q.Drain()
	if _, d := q.Submit(Request{Project: "blog"}); d != Draining {
		t.Errorf("submit while draining: %s", d)
	}
	g.release <- struct{}{}
	if o := waitDone(t, j1); o.Result != store.ResultSucceeded {
		t.Errorf("running deploy: %+v", o)
	}
	if o := waitDone(t, j2); o.Result != store.ResultAborted {
		t.Errorf("pending deploy: %+v", o)
	}
	if len(g.runs) != 1 {
		t.Errorf("%d runs, want 1", len(g.runs))
	}
}

func TestQueueContextAbortsRunning(t *testing.T) {
	g := newGatedRunner()
	ctx, cancel := context.WithCancel(context.Background())
	q := NewQueue(ctx, g.run)
	j, _ := q.Submit(Request{Project: "shop"})
	g.waitEntered(t)
	q.Drain()
	wctx, wcancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer wcancel()
	if err := q.Wait(wctx); err == nil {
		t.Fatal("Wait returned while a deploy runs")
	}
	cancel()
	if o := waitDone(t, j); o.Result != store.ResultAborted {
		t.Errorf("outcome %+v", o)
	}
}
