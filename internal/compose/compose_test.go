package compose

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/execx"
)

var ctx = context.Background()

const configOut = `{
 "name": "shop",
 "services": {
  "web": {"build": {"context": "/srv/shop", "dockerfile": "Dockerfile"}, "image": "registry:5000/team/web:1.4", "pull_policy": "always", "container_name": "shop-web"},
  "worker": {"build": {"context": "/srv/shop"}},
  "db": {"image": "postgres:16"},
  "tool": {"build": {"context": "."}, "image": "tool"}
 }
}`

func TestParseConfigAndBuiltImages(t *testing.T) {
	m, err := ParseConfig([]byte(configOut))
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "shop" || len(m.Services) != 4 || m.Services[0].Name != "db" {
		t.Fatalf("%+v", m)
	}
	web := m.Services[2]
	if !web.HasBuild || web.PullPolicy != "always" || web.ContainerName != "shop-web" || web.Image != "registry:5000/team/web:1.4" {
		t.Fatalf("%+v", web)
	}
	if m.Services[0].HasBuild {
		t.Fatal("db must not have build")
	}
	got, err := m.BuiltImages()
	if err != nil {
		t.Fatal(err)
	}
	want := []BuiltImage{
		{"tool", "tool", "latest"},
		{"web", "registry:5000/team/web", "1.4"},
		{"worker", "shop-worker", "latest"},
	}
	// services are sorted: db, tool, web, worker
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if got[1].Ref() != "registry:5000/team/web:1.4" {
		t.Fatal(got[1].Ref())
	}
}

func TestParseConfigErrors(t *testing.T) {
	if _, err := ParseConfig([]byte("not json")); err == nil {
		t.Fatal("want error")
	}
	m := &Model{Name: "p", Services: []Service{{Name: "a", HasBuild: true, Image: "Bad Ref"}}}
	if _, err := m.BuiltImages(); err == nil {
		t.Fatal("want invalid reference error")
	}
}

func proj(out *bytes.Buffer) Project {
	p := Project{Dir: "/srv/shop", Files: []string{"compose.yaml", "compose.prod.yaml"}, Name: "shop", Env: []string{"A=b"}}
	if out != nil {
		p.Stdout, p.Stderr = out, out
	}
	return p
}

func TestConfigArgv(t *testing.T) {
	f := execx.NewFake(t, execx.Step{
		Argv: []string{"docker", "compose", "-f", "compose.yaml", "-f", "compose.prod.yaml", "-p", "shop", "config", "--format", "json"},
		Dir:  "/srv/shop", Stdout: configOut,
	})
	var log bytes.Buffer
	m, err := NewCLI(f, proj(&log)).Config(ctx)
	if err != nil || m.Name != "shop" {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "registry:5000") {
		t.Fatal("config output must not reach the deploy log")
	}
	if !reflect.DeepEqual(f.Calls[0].Env, []string{"A=b"}) {
		t.Fatal("env not passed")
	}
	f.AssertDone()
}

func TestConfigNoNameFlag(t *testing.T) {
	f := execx.NewFake(t, execx.Step{
		Argv:   []string{"docker", "compose", "-f", "c.yaml", "config", "--format", "json"},
		Stdout: `{"name":"derived","services":{}}`,
	})
	c := NewCLI(f, Project{Files: []string{"c.yaml"}})
	m, err := c.Config(ctx)
	if err != nil || m.Name != "derived" || c.name != "derived" {
		t.Fatal(err, m)
	}
}

func TestBuildAndUp(t *testing.T) {
	base := []string{"docker", "compose", "-f", "compose.yaml", "-f", "compose.prod.yaml", "-p", "shop"}
	argv := func(a ...string) []string { return append(append([]string{}, base...), a...) }
	f := execx.NewFake(t,
		execx.Step{Argv: argv("build", "--pull"), Stdout: "building\n"},
		execx.Step{Argv: argv("build")},
		execx.Step{Argv: argv("up", "-d")},
		execx.Step{Argv: argv("up", "-d", "--no-build", "--pull", "never")},
		execx.Step{Argv: argv("up", "-d", "--remove-orphans")},
		execx.Step{Argv: argv("up", "-d"), ExitCode: 1, Stderr: "boom"},
	)
	var log bytes.Buffer
	c := NewCLI(f, proj(&log))
	for _, err := range []error{
		c.Build(ctx, true), c.Build(ctx, false),
		c.Up(ctx, UpOpts{}),
		c.Up(ctx, UpOpts{NoBuild: true, PullNever: true}),
		c.Up(ctx, UpOpts{RemoveOrphans: true}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	err := c.Up(ctx, UpOpts{})
	if execx.StderrOf(err) != "boom" {
		t.Fatalf("stderr not reachable through the wrapped error: %v", err)
	}
	if !strings.Contains(log.String(), "building") || !strings.Contains(log.String(), "boom") {
		t.Fatalf("log %q", log.String())
	}
	f.AssertDone()
}

const inspectOut = `[
 {"Name":"/shop-web-1","RestartCount":2,"State":{"Status":"running","ExitCode":0,"StartedAt":"2026-12-10T10:00:00.5Z","Health":{"Status":"healthy"}}},
 {"Name":"/shop-db-1","RestartCount":0,"State":{"Status":"running","ExitCode":0,"StartedAt":"2026-12-10T09:00:00Z"}},
 {"Name":"/shop-migrate-1","RestartCount":0,"State":{"Status":"exited","ExitCode":3,"StartedAt":"2026-12-10T09:00:00Z"}},
 {"Name":"/shop-new-1","RestartCount":0,"State":{"Status":"created","ExitCode":0,"StartedAt":"0001-01-01T00:00:00Z","Health":{"Status":"none"}}}
]`

func TestContainers(t *testing.T) {
	f := execx.NewFake(t,
		execx.Step{Argv: []string{"docker", "ps", "--all", "--no-trunc", "--filter", "label=com.docker.compose.project=shop", "--format", "{{.ID}}"}, Stdout: "id1\nid2\nid3\nid4\n"},
		execx.Step{Argv: []string{"docker", "container", "inspect", "id1", "id2", "id3", "id4"}, Stdout: inspectOut},
	)
	got, err := NewCLI(f, proj(nil)).Containers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.AssertDone()
	if len(got) != 4 || got[0].Name != "shop-db-1" || got[3].Name != "shop-web-1" {
		t.Fatalf("%+v", got)
	}
	web := got[3]
	if web.State != "running" || web.Health != "healthy" || web.RestartCount != 2 ||
		!web.StartedAt.Equal(time.Date(2026, 12, 10, 10, 0, 0, 500000000, time.UTC)) {
		t.Fatalf("%+v", web)
	}
	if got[0].Health != "" || got[1].ExitCode != 3 || got[1].State != "exited" {
		t.Fatalf("%+v", got[:2])
	}
	if got[2].Health != "" || !got[2].StartedAt.IsZero() || got[2].State != "created" {
		t.Fatalf("%+v", got[2])
	}
}

func TestContainersEmptyAndResolveName(t *testing.T) {
	f := execx.NewFake(t,
		execx.Step{Argv: []string{"docker", "compose", "-f", "c.yaml", "config", "--format", "json"}, Stdout: `{"name":"auto"}`},
		execx.Step{Argv: []string{"docker", "ps", "--all", "--no-trunc", "--filter", "label=com.docker.compose.project=auto", "--format", "{{.ID}}"}},
	)
	got, err := NewCLI(f, Project{Files: []string{"c.yaml"}}).Containers(ctx)
	if err != nil || got != nil {
		t.Fatal(got, err)
	}
	f.AssertDone()
}

func TestRecoverNameClash(t *testing.T) {
	id := "3f1d2c4b5a69788796a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d0e9f8a7b6c5d4e3"
	tests := []struct {
		name   string
		stderr string
		want   []string
	}{
		{"empty", "", nil},
		{"unrelated", "Error response from daemon: pull access denied for foo", nil},
		{"engine message, compose v2 prefix",
			`Container shop-web  Error response from daemon: Conflict. The container name "/shop-web" is already in use by container "` + id + `". You have to remove (or rename) that container to be able to reuse that name.`,
			[]string{"shop-web"}},
		{"bare engine message",
			`Error response from daemon: Conflict. The container name "/web" is already in use by container "` + id + `". You have to remove (or rename) that container to be able to reuse that name.`,
			[]string{"web"}},
		{"older engine wording",
			`Error response from daemon: Conflict. The name "/web" is already in use by container "` + id + `". You have to remove (or rename) that container to be able to reuse that name.`,
			[]string{"web"}},
		{"v2 wrapped in failed to create",
			`Error response from daemon: failed to create task for container: Conflict. The container name "/web" is already in use by container "abc123". You have to remove ...`,
			[]string{"web"}},
		{"json-escaped quotes (progress output)",
			`{"error":"Error response from daemon: Conflict. The container name \"/web\" is already in use by container \"` + id + `\"."}`,
			[]string{"web"}},
		{"no leading slash",
			`Conflict. The container name "web" is already in use by container "abc123".`,
			[]string{"web"}},
		{"two services and a duplicate",
			"Container a  Error response from daemon: Conflict. The container name \"/a\" is already in use by container \"aa11\". You have to remove (or rename)\n" +
				"Container b  Error response from daemon: Conflict. The container name \"/b\" is already in use by container \"bb22\".\n" +
				"Conflict. The container name \"/a\" is already in use by container \"aa11\".",
			[]string{"a", "b"}},
		{"no such container (compose v2 recreate race)",
			`Error response from daemon: No such container: ` + id,
			[]string{id}},
		{"no such container short id",
			"Container shop-web  Recreate\nError response from daemon: No such container: 3f1d2c4b5a69",
			[]string{"3f1d2c4b5a69"}},
		{"mixed, in order of appearance",
			"Error response from daemon: No such container: deadbeef01\n" +
				`Error response from daemon: Conflict. The container name "/x_y-1.z" is already in use by container "ab12".`,
			[]string{"deadbeef01", "x_y-1.z"}},
		{"network clash is not a container clash",
			`Error response from daemon: network with name shop_default already exists`, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RecoverNameClash(tc.stderr); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

type fakeMgr struct {
	states  map[string]string // missing key = not found
	removed []string
	rmErr   error
	stErr   error
}

func (m *fakeMgr) ContainerState(_ context.Context, ref string) (string, bool, error) {
	if m.stErr != nil {
		return "", false, m.stErr
	}
	s, ok := m.states[ref]
	return s, ok, nil
}

func (m *fakeMgr) RemoveContainer(_ context.Context, ref string) error {
	if m.rmErr != nil {
		return m.rmErr
	}
	m.removed = append(m.removed, ref)
	return nil
}

func clashErr(names ...string) error {
	var sb strings.Builder
	for _, n := range names {
		sb.WriteString(`Error response from daemon: Conflict. The container name "/` + n + `" is already in use by container "ab12cd".` + "\n")
	}
	return &execx.ExitError{Cmd: "docker compose up", Code: 1, Stderr: sb.String()}
}

func TestUpWithRecovery(t *testing.T) {
	other := &execx.ExitError{Code: 1, Stderr: "pull access denied"}
	tests := []struct {
		name        string
		upErrs      []error
		states      map[string]string
		wantRemoved []string
		wantUps     int
		wantErr     string // substring; empty = success
	}{
		{"success first time", nil, nil, nil, 1, ""},
		{"unrelated failure is not retried", []error{other}, nil, nil, 1, "pull access denied"},
		{"removes exited container and retries once", []error{clashErr("web")}, map[string]string{"web": "exited"}, []string{"web"}, 2, ""},
		{"removes created and dead", []error{clashErr("a", "b")}, map[string]string{"a": "created", "b": "dead"}, []string{"a", "b"}, 2, ""},
		{"never removes a running container", []error{clashErr("web")}, map[string]string{"web": "running"}, nil, 1, "Conflict"},
		{"never removes restarting or paused", []error{clashErr("a", "b")}, map[string]string{"a": "restarting", "b": "paused"}, nil, 1, "Conflict"},
		{"removes the stopped one, keeps the running one", []error{clashErr("a", "b")}, map[string]string{"a": "running", "b": "exited"}, []string{"b"}, 2, ""},
		{"retry fails again: no third attempt", []error{clashErr("web"), clashErr("web")}, map[string]string{"web": "exited"}, []string{"web"}, 2, "failed again"},
		{"container already gone: retry without removing", []error{clashErr("web")}, map[string]string{}, nil, 2, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &Fake{UpErrs: tc.upErrs}
			m := &fakeMgr{states: tc.states}
			removed, err := UpWithRecovery(ctx, f, m, UpOpts{NoBuild: true})
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err %v want %q", err, tc.wantErr)
			}
			if !reflect.DeepEqual(m.removed, tc.wantRemoved) || !reflect.DeepEqual(removed, tc.wantRemoved) {
				t.Fatalf("removed %v / %v want %v", removed, m.removed, tc.wantRemoved)
			}
			if len(f.Ups) != tc.wantUps {
				t.Fatalf("ups %d want %d", len(f.Ups), tc.wantUps)
			}
			for _, u := range f.Ups {
				if !u.NoBuild {
					t.Fatal("opts not forwarded")
				}
			}
		})
	}
}

func TestUpWithRecoveryHelperErrors(t *testing.T) {
	f := &Fake{UpErrs: []error{clashErr("web")}}
	m := &fakeMgr{states: map[string]string{"web": "exited"}, rmErr: errors.New("in use")}
	if _, err := UpWithRecovery(ctx, f, m, UpOpts{}); err == nil || !strings.Contains(err.Error(), "in use") || len(f.Ups) != 1 {
		t.Fatal(err, len(f.Ups))
	}
	f = &Fake{UpErrs: []error{clashErr("web")}}
	m = &fakeMgr{stErr: errors.New("daemon down")}
	if _, err := UpWithRecovery(ctx, f, m, UpOpts{}); err == nil || !strings.Contains(err.Error(), "daemon down") || len(f.Ups) != 1 {
		t.Fatal(err)
	}
}
