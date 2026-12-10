package server

import (
	"context"
	"testing"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/gitops/gitopsfake"
	"github.com/jfrmorales/quayside/internal/store"
)

func TestNeedsDeploy(t *testing.T) {
	cur := func(sha string) *store.Project { return &store.Project{CurrentSHA: sha} }
	last := func(sha, result string) *store.Deploy { return &store.Deploy{SHA: sha, Result: result} }
	for _, tc := range []struct {
		name  string
		state *store.Project
		last  *store.Deploy
		queue bool
	}{
		{"never deployed", nil, nil, true},
		{"deployed and good", cur("a"), last("a", store.ResultSucceeded), false},
		{"deployed with a warning", cur("a"), last("a", store.ResultWarning), false},
		{"new head", cur("old"), last("old", store.ResultSucceeded), true},
		{"this sha failed", cur("old"), last("a", store.ResultFailed), false},
		{"this sha failed after up", cur("a"), last("a", store.ResultFailed), false},
		{"this sha rejected", cur("old"), last("a", store.ResultRejected), false},
		{"an older sha failed", cur("old"), last("older", store.ResultFailed), true},
		{"this sha aborted", cur("old"), last("a", store.ResultAborted), true},
		{"a CLI deploy is running", cur("old"), last("", store.ResultRunning), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsDeploy("a", tc.state, tc.last) != ""; got != tc.queue {
				t.Errorf("queue=%v, want %v", got, tc.queue)
			}
		})
	}
}

type pollStore struct {
	projects map[string]*store.Project
	last     map[string]*store.Deploy
}

func (s pollStore) GetProject(_ context.Context, p string) (*store.Project, error) {
	if v, ok := s.projects[p]; ok {
		return v, nil
	}
	return nil, store.ErrNotFound
}

func (s pollStore) LatestDeploy(_ context.Context, p string) (*store.Deploy, error) {
	if v, ok := s.last[p]; ok {
		return v, nil
	}
	return nil, store.ErrNotFound
}

func TestPollerOnce(t *testing.T) {
	git := gitopsfake.New()
	git.Repos["/r/new"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "n1"}}
	git.Repos["/r/same"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "s1"}}
	git.Repos["/r/moved"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "m2", "release": "r9"}}
	git.Repos["/r/held"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "h2"}}
	git.Repos["/r/busy"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "b2"}}
	host := &config.Host{Projects: map[string]config.Project{
		"new": {Path: "/r/new"}, "same": {Path: "/r/same"}, "moved": {Path: "/r/moved", Branch: "release"},
		"held": {Path: "/r/held"}, "busy": {Path: "/r/busy"}, "broken": {Path: "/r/missing"},
	}}
	st := pollStore{
		projects: map[string]*store.Project{
			"same": {CurrentSHA: "s1"}, "moved": {CurrentSHA: "r1"}, "held": {CurrentSHA: "h1", Hold: true},
		},
		last: map[string]*store.Deploy{
			"same": {SHA: "s1", Result: store.ResultSucceeded}, "moved": {SHA: "r1", Result: store.ResultSucceeded},
			"held": {SHA: "h1", Result: store.ResultSucceeded},
		},
	}
	var got []Request
	p := &Poller{
		Host: func() *config.Host { return host }, Git: git, Store: st,
		Submit: func(r Request) (*Job, Disposition) { got = append(got, r); return &Job{}, Started },
		Busy:   func(n string) bool { return n == "busy" },
	}
	p.Once(context.Background())
	want := []Request{{Project: "moved", Trigger: "poll", SHA: "r9"}, {Project: "new", Trigger: "poll", SHA: "n1"}}
	if len(got) != len(want) {
		t.Fatalf("submitted %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("submitted[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	for _, c := range git.Calls {
		if c == "DefaultBranch /r/held" || c == "RemoteHead /r/held" || c == "RemoteHead /r/busy" {
			t.Errorf("unexpected git call %q", c)
		}
	}
}

func TestPollerStopsWhenDraining(t *testing.T) {
	git := gitopsfake.New()
	git.Repos["/r/a"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "1"}}
	git.Repos["/r/b"] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": "1"}}
	host := &config.Host{Projects: map[string]config.Project{"a": {Path: "/r/a"}, "b": {Path: "/r/b"}}}
	n := 0
	p := &Poller{
		Host: func() *config.Host { return host }, Git: git, Store: pollStore{},
		Submit: func(Request) (*Job, Disposition) { n++; return nil, Draining },
	}
	p.Once(context.Background())
	if n != 1 {
		t.Errorf("%d submits after draining, want 1", n)
	}
}
