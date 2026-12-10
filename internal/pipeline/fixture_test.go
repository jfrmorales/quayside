package pipeline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/gitops/gitopsfake"
	"github.com/jfrmorales/quayside/internal/health"
	"github.com/jfrmorales/quayside/internal/secrets"
	"github.com/jfrmorales/quayside/internal/store"
)

const (
	sha1full = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha2full = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pinned   = "postgres:16@sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

// fakeClock never sleeps: Sleep moves the clock forward.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.now = c.now.Add(d)
	return nil
}

type fixture struct {
	t        *testing.T
	stateDir string
	projPath string
	host     *config.Host
	git      *gitopsfake.Fake
	cmp      *compose.Fake
	eng      *docker.Fake
	dec      secrets.FakeDecryptor
	st       *store.Store
	clk      *fakeClock
	stdout   bytes.Buffer
	d        Deps
	// containers is what the compose fake reports.
	containers []health.Container
}

func healthy() []health.Container {
	return []health.Container{{Name: "shop-web-1", State: "running", Health: "healthy"}}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	f := &fixture{t: t, stateDir: filepath.Join(home, "state"), projPath: filepath.Join(home, "shop")}
	if err := os.MkdirAll(f.projPath, 0o755); err != nil {
		t.Fatal(err)
	}
	f.writeFile("compose.yaml", "services: {}\n")

	env := config.Env{Home: home, Username: "alice", UID: 1000}
	h := config.DefaultHost(env)
	h.StateDir = f.stateDir
	h.Projects = map[string]config.Project{"shop": {Repo: "git@forge.example:me/shop.git", Path: f.projPath}}
	f.host = &h

	f.git = gitopsfake.New()
	f.git.Repos[f.projPath] = &gitopsfake.Repo{Default: "main", Heads: map[string]string{"main": sha1full}, Current: "0000000000000000000000000000000000000000"}

	f.containers = healthy()
	f.cmp = &compose.Fake{
		Model: &compose.Model{Name: "shop", Services: []compose.Service{
			{Name: "db", Image: pinned},
			{Name: "web", HasBuild: true},
		}},
		ContainersFn: func() ([]health.Container, error) { return f.containers, nil },
	}
	f.eng = &docker.Fake{
		Images:     []docker.Image{{ID: "sha256:web1", RepoTags: []string{"shop-web:latest"}}},
		Used:       map[string]struct{}{"sha256:web1": {}},
		Containers: map[string]string{},
		BuilderSet: []string{"default"},
	}
	f.dec = secrets.FakeDecryptor{}
	st, err := store.Open(context.Background(), f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.clk = &fakeClock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	f.eng.Images[0].LastTagTime = f.clk.now

	f.d = Deps{
		Host: f.host, Git: f.git,
		Compose:   func(ComposeSpec) compose.Compose { return f.cmp },
		Engine:    f.eng,
		Decryptor: f.dec, Store: st, Clock: f.clk, Stdout: &f.stdout,
	}
	return f
}

func (f *fixture) writeFile(rel, content string) {
	f.t.Helper()
	p := filepath.Join(f.projPath, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// hook installs an executable hook script.
func (f *fixture) hook(phase, body string) {
	f.t.Helper()
	f.writeFile(".quayside/hooks/"+phase, "#!/bin/sh\n"+body+"\n")
	if err := os.Chmod(filepath.Join(f.projPath, ".quayside", "hooks", phase), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) deploy() Outcome {
	f.t.Helper()
	out, err := Deploy(context.Background(), f.d, Request{Project: "shop", Trigger: "test"})
	if err != nil {
		f.t.Fatalf("Deploy: %v", err)
	}
	return out
}

func (f *fixture) log(o Outcome) string {
	f.t.Helper()
	b, err := os.ReadFile(o.LogPath)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

// steps returns the "==> name" lines of a log, without the final result.
func steps(log string) []string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		if n, ok := strings.CutPrefix(l, "==> "); ok && !strings.HasPrefix(n, "result:") {
			out = append(out, n)
		}
	}
	return out
}

func (f *fixture) calls(prefix string) []string {
	var out []string
	for _, c := range f.eng.Calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fixture) composeCalled(prefix string) bool {
	for _, c := range f.cmp.Calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}
