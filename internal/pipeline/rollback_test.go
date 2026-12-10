package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/store"
)

func TestRollbackSetsHoldAndReleaseClearsIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first := f.deploy() // sha1 deployed and tagged
	if first.Result != store.ResultSucceeded {
		t.Fatalf("setup deploy = %+v", first)
	}
	f.git.Repos[f.projPath].Heads["main"] = sha2full
	if o := f.deploy(); o.Result != store.ResultSucceeded {
		t.Fatalf("second deploy = %+v", o)
	}
	f.eng.Calls = nil
	f.cmp.Calls, f.cmp.Ups = nil, nil

	targets, err := ListRollbackTargets(ctx, f.d, "shop")
	if err != nil || len(targets) != 2 {
		t.Fatalf("targets = %+v, %v", targets, err)
	}

	out, err := Rollback(ctx, f.d, "shop", sha1full)
	if err != nil || out.Result != store.ResultSucceeded {
		t.Fatalf("rollback = %+v, %v", out, err)
	}
	if got := f.calls("tag"); len(got) != 1 || got[0] != "tag shop-web:qs-aaaaaaaaaaaa shop-web:latest" {
		t.Errorf("tag calls = %v", got)
	}
	if n := len(f.cmp.Ups); n != 1 || !f.cmp.Ups[0].NoBuild || !f.cmp.Ups[0].PullNever {
		t.Errorf("ups = %+v", f.cmp.Ups)
	}
	if f.composeCalled("build") {
		t.Error("rollback built")
	}
	p, _ := f.st.GetProject(ctx, "shop")
	if !p.Hold || p.HoldSHA != sha1full || p.CurrentSHA != sha1full {
		t.Errorf("project = %+v", p)
	}
	log := f.log(out)
	for _, w := range RollbackWarnings {
		if !strings.Contains(log, w) {
			t.Errorf("warning %q missing from the log", w)
		}
	}

	// A deploy is now rejected...
	if o := f.deploy(); o.Result != store.ResultRejected {
		t.Fatalf("deploy during hold = %+v", o)
	}
	// ...until release, which deploys the head.
	rel, err := Release(ctx, f.d, "shop")
	if err != nil || rel.Result != store.ResultSucceeded || rel.SHA != sha2full {
		t.Fatalf("release = %+v, %v", rel, err)
	}
	p, _ = f.st.GetProject(ctx, "shop")
	if p.Hold || p.CurrentSHA != sha2full {
		t.Errorf("project after release = %+v", p)
	}
}

func TestRollbackIsAllOrNothing(t *testing.T) {
	f := newFixture(t)
	f.cmp.Model = &compose.Model{Name: "shop", Services: []compose.Service{
		{Name: "web", HasBuild: true}, {Name: "worker", HasBuild: true},
	}}
	f.eng.Images = []docker.Image{
		{ID: "sha256:w1", RepoTags: []string{"shop-web:latest", "shop-web:qs-aaaaaaaaaaaa"}},
		{ID: "sha256:k1", RepoTags: []string{"shop-worker:latest"}}, // no qs tag
	}
	out, err := Rollback(context.Background(), f.d, "shop", sha1full)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != store.ResultFailed || out.FailedStep != "check-images" || !strings.Contains(out.Message, "shop-worker:qs-aaaaaaaaaaaa") {
		t.Fatalf("outcome = %+v", out)
	}
	if len(f.calls("tag")) != 0 || f.composeCalled("up") {
		t.Errorf("changed something: %v %v", f.eng.Calls, f.cmp.Calls)
	}
	if p, err := f.st.GetProject(context.Background(), "shop"); err == nil && p.Hold {
		t.Error("hold set although nothing changed")
	}
	if ts, _ := ListRollbackTargets(context.Background(), f.d, "shop"); len(ts) != 0 {
		t.Errorf("targets = %+v, want none (worker lacks the tag)", ts)
	}
}

func TestListRollbackTargetsNewestFirst(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.eng.Images = []docker.Image{
		{ID: "a", RepoTags: []string{"shop-web:qs-111111111111"}, LastTagTime: now.Add(-3 * time.Hour)},
		{ID: "b", RepoTags: []string{"shop-web:qs-333333333333"}, LastTagTime: now.Add(-1 * time.Hour)},
		{ID: "c", RepoTags: []string{"shop-web:qs-222222222222", "shop-web:latest"}, LastTagTime: now.Add(-2 * time.Hour)},
	}
	ts, err := ListRollbackTargets(context.Background(), f.d, "shop")
	if err != nil || len(ts) != 3 || ts[0].SHA != "333333333333" || ts[2].SHA != "111111111111" {
		t.Errorf("targets = %+v, %v", ts, err)
	}
}

func TestRollbackAbbreviatedSHA(t *testing.T) {
	f := newFixture(t)
	f.eng.Images = []docker.Image{{ID: "a", RepoTags: []string{"shop-web:latest", "shop-web:qs-aaaaaaaaaaaa"}}}
	out, _ := Rollback(context.Background(), f.d, "shop", "aaaa")
	if out.Result != store.ResultSucceeded {
		t.Errorf("outcome = %+v", out)
	}
}
