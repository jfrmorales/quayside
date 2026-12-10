package pipeline

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/compose"
	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/docker"
	"github.com/jfrmorales/quayside/internal/execx"
	"github.com/jfrmorales/quayside/internal/health"
	"github.com/jfrmorales/quayside/internal/store"
)

func TestHappyPath(t *testing.T) {
	f := newFixture(t)
	// Four old rollback tags on four images; keep defaults to 3, so after
	// the new tag the two oldest must go.
	f.eng.Images = append(f.eng.Images,
		docker.Image{ID: "sha256:o1", RepoTags: []string{"shop-web:qs-111111111111"}, LastTagTime: f.clk.now.Add(-4 * time.Hour)},
		docker.Image{ID: "sha256:o2", RepoTags: []string{"shop-web:qs-222222222222"}, LastTagTime: f.clk.now.Add(-3 * time.Hour)},
		docker.Image{ID: "sha256:o3", RepoTags: []string{"shop-web:qs-333333333333"}, LastTagTime: f.clk.now.Add(-2 * time.Hour)},
		docker.Image{ID: "sha256:o4", RepoTags: []string{"shop-web:qs-444444444444"}, LastTagTime: f.clk.now.Add(-1 * time.Hour)},
		docker.Image{ID: "sha256:junk", LastTagTime: f.clk.now.Add(-48 * time.Hour)},
	)
	out := f.deploy()
	if out.Result != store.ResultSucceeded || out.ExitCode() != 0 {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{"hold", "branch", "sync", "load-config", "secrets", "pre-deploy", "compose-config",
		"build", "up", "health", "post-deploy", "smoke-test", "tag", "prune", "record"}
	if got := steps(f.log(out)); !reflect.DeepEqual(got, want) {
		t.Errorf("steps = %v\nwant    %v", got, want)
	}
	wantCmp := []string{"config", "build --pull", "up {NoBuild:true PullNever:false RemoveOrphans:false}", "containers"}
	if !reflect.DeepEqual(f.cmp.Calls[:4], wantCmp) {
		t.Errorf("compose calls = %v", f.cmp.Calls)
	}
	if !contains(f.eng.Images[0].RepoTags, "shop-web:qs-aaaaaaaaaaaa") {
		t.Errorf("built image not tagged: %v", f.eng.Images[0].RepoTags)
	}
	for _, c := range []string{"untag shop-web:qs-111111111111", "untag shop-web:qs-222222222222"} {
		if len(f.calls(c)) != 1 {
			t.Errorf("missing %q in %v", c, f.eng.Calls)
		}
	}
	if n := len(f.calls("untag")); n != 2 {
		t.Errorf("untag calls = %d: %v", n, f.eng.Calls)
	}
	if len(f.calls("rmi sha256:junk")) != 1 {
		t.Errorf("unused old image not pruned: %v", f.eng.Calls)
	}
	if len(f.calls("prune default")) != 1 || !strings.HasSuffix(f.calls("prune default")[0], "10GB") {
		t.Errorf("buildx prune: %v", f.calls("prune"))
	}
	p, err := f.st.GetProject(context.Background(), "shop")
	if err != nil || p.CurrentSHA != sha1full || p.LastGoodSHA != sha1full || p.Hold {
		t.Errorf("project state = %+v, %v", p, err)
	}
	d, _ := f.st.GetDeploy(context.Background(), out.DeployID)
	if d.Result != store.ResultSucceeded || d.SHA != sha1full || d.PrevSHA == "" || d.LogPath != out.LogPath || d.FinishedAt == nil {
		t.Errorf("deploy row = %+v", d)
	}
}

func TestUnknownProjectIsRejected(t *testing.T) {
	f := newFixture(t)
	out, err := Deploy(context.Background(), f.d, Request{Project: "nope"})
	if err != nil || out.ExitCode() != 3 || len(f.git.Calls) != 0 {
		t.Errorf("out=%+v err=%v calls=%v", out, err, f.git.Calls)
	}
}

func TestPreDeployFailure(t *testing.T) {
	f := newFixture(t)
	f.hook("pre-deploy", "echo preparing; exit 1")
	out := f.deploy()
	if out.Result != store.ResultFailed || out.FailedStep != "pre-deploy" || out.ExitCode() != 1 {
		t.Fatalf("outcome = %+v", out)
	}
	if len(f.cmp.Calls) != 0 {
		t.Errorf("compose was called: %v", f.cmp.Calls)
	}
	if len(f.calls("tag")) != 0 {
		t.Errorf("tagged: %v", f.eng.Calls)
	}
	if !strings.Contains(f.log(out), "preparing") {
		t.Error("hook output missing from the log")
	}
	if _, err := f.st.GetProject(context.Background(), "shop"); err == nil {
		t.Error("current sha recorded although nothing changed")
	}
}

func TestBuildFailure(t *testing.T) {
	f := newFixture(t)
	f.cmp.BuildErr = os.ErrInvalid
	out := f.deploy()
	if out.Result != store.ResultFailed || out.FailedStep != "build" {
		t.Fatalf("outcome = %+v", out)
	}
	if f.composeCalled("up") || len(f.calls("tag")) != 0 {
		t.Errorf("went on after the build failed: %v %v", f.cmp.Calls, f.eng.Calls)
	}
}

func TestUpNameClashRecovered(t *testing.T) {
	f := newFixture(t)
	f.cmp.UpErrs = []error{&execx.ExitError{Cmd: "docker compose up", Code: 1,
		Stderr: `Error response from daemon: Conflict. The container name "/web" is already in use by container "3f1d00aa". You have to remove (or rename) that container to be able to reuse that name.`}}
	f.eng.Containers["web"] = "exited"
	out := f.deploy()
	if out.Result != store.ResultSucceeded {
		t.Fatalf("outcome = %+v", out)
	}
	if len(f.calls("rm web")) != 1 || len(f.cmp.Ups) != 2 {
		t.Errorf("rm=%v ups=%d", f.calls("rm"), len(f.cmp.Ups))
	}
	if !strings.Contains(f.log(out), "removed stale containers") {
		t.Error("recovery not logged")
	}
}

func TestHealthFailure(t *testing.T) {
	f := newFixture(t)
	f.containers = []health.Container{{Name: "shop-web-1", State: "running", Health: "unhealthy"}}
	out := f.deploy()
	if out.Result != store.ResultFailed || out.FailedStep != "health" {
		t.Fatalf("outcome = %+v", out)
	}
	if len(f.calls("tag")) != 0 {
		t.Errorf("tagged after a failed gate: %v", f.eng.Calls)
	}
	p, _ := f.st.GetProject(context.Background(), "shop")
	if p == nil || p.CurrentSHA != sha1full || p.LastGoodSHA != "" {
		t.Errorf("project = %+v (current must be the failed sha, never last good)", p)
	}
	if f.clk.now.Sub(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)) < 3*time.Minute {
		t.Error("gave up before the timeout")
	}
}

func TestHealthStartingAtTimeoutIsWarning(t *testing.T) {
	f := newFixture(t)
	f.containers = []health.Container{{Name: "shop-web-1", State: "running", Health: "starting"}}
	out := f.deploy()
	if out.Result != store.ResultWarning || out.ExitCode() != 2 {
		t.Fatalf("outcome = %+v", out)
	}
	if !contains(f.eng.Images[0].RepoTags, "shop-web:qs-aaaaaaaaaaaa") {
		t.Error("a warning deploy must still be tagged")
	}
	p, _ := f.st.GetProject(context.Background(), "shop")
	if p.LastGoodSHA != sha1full {
		t.Errorf("project = %+v", p)
	}
}

func TestPostDeployFailureIsNotTagged(t *testing.T) {
	for _, phase := range []string{"post-deploy", "smoke-test"} {
		t.Run(phase, func(t *testing.T) {
			f := newFixture(t)
			f.hook(phase, "exit 4")
			out := f.deploy()
			if out.Result != store.ResultFailed || out.FailedStep != phase {
				t.Fatalf("outcome = %+v", out)
			}
			if len(f.calls("tag")) != 0 {
				t.Errorf("tagged: %v", f.eng.Calls)
			}
		})
	}
}

func TestTagFailureIsRed(t *testing.T) {
	f := newFixture(t)
	f.eng.Errs = map[string]error{"tag": os.ErrPermission}
	out := f.deploy()
	if out.Result != store.ResultFailed || out.FailedStep != "tag" {
		t.Errorf("outcome = %+v", out)
	}
}

func TestHoldRejectsBeforeSync(t *testing.T) {
	f := newFixture(t)
	if err := f.st.SetHold(context.Background(), "shop", sha2full); err != nil {
		t.Fatal(err)
	}
	out := f.deploy()
	if out.Result != store.ResultRejected || out.ExitCode() != 3 || out.FailedStep != "hold" {
		t.Fatalf("outcome = %+v", out)
	}
	if len(f.git.Calls) != 0 || len(f.cmp.Calls) != 0 {
		t.Errorf("touched things: git=%v compose=%v", f.git.Calls, f.cmp.Calls)
	}
	d, err := f.st.LatestDeploy(context.Background(), "shop")
	if err != nil || d.Result != store.ResultRejected {
		t.Errorf("not recorded as rejected: %+v %v", d, err)
	}
}

func TestInvalidProjectConfigIsRejected(t *testing.T) {
	f := newFixture(t)
	f.writeFile(".quayside.yaml", "rollback: {keep: 0}\n")
	out := f.deploy()
	if out.Result != store.ResultRejected || out.FailedStep != "load-config" || len(f.cmp.Calls) != 0 {
		t.Errorf("outcome = %+v", out)
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	f := newFixture(t)
	const secret = "hunter2hunter2"
	p := f.host.Projects["shop"]
	p.Secrets = []config.Secret{{Source: "repo", File: "app.env.sops", Dest: ".env", Mode: "0600"}}
	f.host.Projects["shop"] = p
	f.dec[f.projPath+"/app.env.sops"] = []byte("DB_PASSWORD=" + secret + "\n")
	f.hook("pre-deploy", `echo "the password is `+secret+`"`)
	out := f.deploy()
	if out.Result != store.ResultSucceeded {
		t.Fatalf("outcome = %+v", out)
	}
	log := f.log(out)
	if strings.Contains(log, secret) || !strings.Contains(log, "the password is ***") {
		t.Errorf("log not redacted:\n%s", log)
	}
	if strings.Contains(f.stdout.String(), secret) {
		t.Error("stdout not redacted")
	}
	got, err := os.ReadFile(f.projPath + "/.env")
	if err != nil || !strings.Contains(string(got), secret) {
		t.Errorf(".env = %q, %v", got, err)
	}
}

func TestCentralSecretSourceIsPulledFirst(t *testing.T) {
	f := newFixture(t)
	srcPath := t.TempDir()
	f.host.SecretSources = map[string]config.SecretSource{"central": {Repo: "r", Path: srcPath}}
	p := f.host.Projects["shop"]
	p.Secrets = []config.Secret{{Source: "central", File: "shop/app.env.sops", Dest: ".env", Mode: "0600"}}
	f.host.Projects["shop"] = p
	f.dec[srcPath+"/shop/app.env.sops"] = []byte("K=v\n")
	f.git.Repos[srcPath] = f.git.Repos[f.projPath]
	out := f.deploy()
	if out.Result != store.ResultSucceeded {
		t.Fatalf("outcome = %+v", out)
	}
	pull, sync := -1, -1
	for i, c := range f.git.Calls {
		switch c {
		case "PullFFOnly " + srcPath:
			pull = i
		case "Sync " + f.projPath:
			sync = i
		}
	}
	if pull < 0 || sync < 0 || pull < sync {
		t.Errorf("git calls = %v", f.git.Calls)
	}
}

func TestCancelledContextIsAborted(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.cmp.ContainersFn = func() ([]health.Container, error) {
		cancel()
		return []health.Container{{Name: "shop-web-1", State: "running", Health: "starting"}}, nil
	}
	out, err := Deploy(ctx, f.d, Request{Project: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != store.ResultAborted || out.ExitCode() != 1 {
		t.Fatalf("outcome = %+v", out)
	}
	d, _ := f.st.GetDeploy(context.Background(), out.DeployID)
	if d.Result != store.ResultAborted || d.FinishedAt == nil {
		t.Errorf("row = %+v", d)
	}
	if len(f.calls("tag")) != 0 {
		t.Error("tagged an aborted deploy")
	}
}

func TestNoBuiltImages(t *testing.T) {
	t.Run("unpinned third party image warns", func(t *testing.T) {
		f := newFixture(t)
		f.cmp.Model = &compose.Model{Name: "shop", Services: []compose.Service{{Name: "cache", Image: "redis:7"}}}
		out := f.deploy()
		if out.Result != store.ResultWarning || out.ExitCode() != 2 || !strings.Contains(out.Message, "redis:7") {
			t.Errorf("outcome = %+v", out)
		}
		if len(f.calls("tag")) != 0 {
			t.Errorf("tagged: %v", f.eng.Calls)
		}
	})
	t.Run("everything pinned is fine", func(t *testing.T) {
		f := newFixture(t)
		f.cmp.Model = &compose.Model{Name: "shop", Services: []compose.Service{{Name: "db", Image: pinned}}}
		if out := f.deploy(); out.Result != store.ResultSucceeded {
			t.Errorf("outcome = %+v", out)
		}
	})
}

func TestUpToDate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, ok, err := UpToDate(ctx, f.d, "shop"); err != nil || ok {
		t.Fatalf("fresh project: ok=%v err=%v", ok, err)
	}
	f.deploy()
	if sha, ok, err := UpToDate(ctx, f.d, "shop"); err != nil || !ok || sha != sha1full {
		t.Errorf("after deploy: %s %v %v", sha, ok, err)
	}
	f.git.Repos[f.projPath].Heads["main"] = sha2full
	if _, ok, _ := UpToDate(ctx, f.d, "shop"); ok {
		t.Error("new remote sha reported as up to date")
	}
}

func TestPruneDryRun(t *testing.T) {
	f := newFixture(t)
	f.eng.Images = append(f.eng.Images, docker.Image{ID: "sha256:junk"})
	var b strings.Builder
	if err := Prune(context.Background(), f.d, true, &b); err != nil {
		t.Fatal(err)
	}
	if len(f.calls("rmi")) != 0 || len(f.calls("prune")) != 0 {
		t.Errorf("dry run changed things: %v", f.eng.Calls)
	}
	if !strings.Contains(b.String(), "would remove image sha256:junk") || !strings.Contains(b.String(), "would prune the build cache") {
		t.Errorf("output = %q", b.String())
	}
}

func TestPruneTurnedOff(t *testing.T) {
	f := newFixture(t)
	f.d.Host.Prune = config.PruneConfig{Images: false, Buildx: false}
	f.eng.Images = append(f.eng.Images, docker.Image{ID: "sha256:junk"})
	var b strings.Builder
	if err := Prune(context.Background(), f.d, false, &b); err != nil {
		t.Fatal(err)
	}
	if len(f.calls("rmi")) != 0 || len(f.calls("prune")) != 0 || len(f.calls("builders")) != 0 {
		t.Errorf("pruning ran while turned off: %v", f.eng.Calls)
	}
	if !strings.Contains(b.String(), "prune.images: false") || !strings.Contains(b.String(), "prune.buildx: false") {
		t.Errorf("output = %q", b.String())
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestSecretsCheckReportsDriftAndWritesNothing(t *testing.T) {
	f := newFixture(t)
	p := f.host.Projects["shop"]
	p.Secrets = []config.Secret{{Source: "repo", File: "app.env.sops", Dest: ".env", Mode: "0600"}}
	f.host.Projects["shop"] = p
	f.dec[f.projPath+"/app.env.sops"] = []byte("K=v\n")

	var out strings.Builder
	drift, err := Secrets(context.Background(), f.d, "shop", true, &out)
	if err != nil || !drift || !strings.Contains(out.String(), "DRIFT") {
		t.Fatalf("check: drift=%v err=%v out=%q", drift, err, out.String())
	}
	if _, err := os.Stat(f.projPath + "/.env"); err == nil {
		t.Error("--check wrote the file")
	}
	out.Reset()
	if drift, err = Secrets(context.Background(), f.d, "shop", false, &out); err != nil || drift {
		t.Fatalf("apply: drift=%v err=%v", drift, err)
	}
	out.Reset()
	if drift, err = Secrets(context.Background(), f.d, "shop", true, &out); err != nil || drift || !strings.Contains(out.String(), "ok") {
		t.Errorf("check after apply: drift=%v err=%v out=%q", drift, err, out.String())
	}
	if len(f.cmp.Calls) != 0 {
		t.Errorf("secrets touched compose: %v", f.cmp.Calls)
	}
}
