package hooks

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setup(t *testing.T, phase string, script string, mode os.FileMode) (*Runner, Env) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".quayside", "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if script != "" {
		if err := os.WriteFile(filepath.Join(dir, phase), []byte(script), mode); err != nil {
			t.Fatal(err)
		}
	}
	compose := filepath.Join(root, "compose")
	if err := os.MkdirAll(compose, 0o755); err != nil {
		t.Fatal(err)
	}
	return &Runner{RepoRoot: root, Timeout: 30 * time.Second}, Env{
		Project: "demo", SHA: "abc", PrevSHA: "def", Branch: "main",
		ComposeDir: compose, ComposeFile: []string{"a.yml", "b.yml"},
		ProjectName: "demo-proj", DeployID: "42",
	}
}

func TestMissingHook(t *testing.T) {
	r, env := setup(t, "", "", 0)
	ran, err := r.Run(context.Background(), PreDeploy, env, nil)
	if ran || err != nil {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
}

func TestNotExecutable(t *testing.T) {
	r, env := setup(t, "pre-deploy", "#!/bin/sh\n", 0o644)
	ran, err := r.Run(context.Background(), PreDeploy, env, nil)
	if ran || err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
}

func TestEnvAndCwd(t *testing.T) {
	t.Setenv("SECRET_LEAK", "x")
	r, env := setup(t, "post-deploy", "#!/bin/sh\npwd\nenv\n", 0o755)
	var buf bytes.Buffer
	ran, err := r.Run(context.Background(), PostDeploy, env, &buf)
	if !ran || err != nil {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	got := buf.String()
	real, _ := filepath.EvalSymlinks(env.ComposeDir)
	if !strings.HasPrefix(got, real+"\n") {
		t.Errorf("cwd: %q want %q", strings.SplitN(got, "\n", 2)[0], real)
	}
	for _, w := range []string{
		"QUAYSIDE_PROJECT=demo", "QUAYSIDE_SHA=abc", "QUAYSIDE_PREV_SHA=def",
		"QUAYSIDE_BRANCH=main", "QUAYSIDE_COMPOSE_DIR=" + env.ComposeDir,
		"COMPOSE_FILE=a.yml:b.yml", "QUAYSIDE_PHASE=post-deploy",
		"QUAYSIDE_DEPLOY_ID=42", "COMPOSE_PROJECT_NAME=demo-proj",
	} {
		if !strings.Contains(got, w+"\n") {
			t.Errorf("missing %s in:\n%s", w, got)
		}
	}
	if strings.Contains(got, "SECRET_LEAK") {
		t.Error("environment leaked")
	}
}

func TestNonZeroExit(t *testing.T) {
	r, env := setup(t, "smoke-test", "#!/bin/sh\necho boom >&2\nexit 3\n", 0o755)
	var buf bytes.Buffer
	ran, err := r.Run(context.Background(), SmokeTest, env, &buf)
	if !ran || err == nil || !strings.Contains(err.Error(), "status 3") {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if !strings.Contains(buf.String(), "boom") {
		t.Error("stderr not captured")
	}
}

// alive reports whether pid is a live process. A zombie counts as dead: it
// has already exited, and in a CI job container whose PID 1 does not reap
// orphans (such as `tail -f /dev/null`) it stays in the process table.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state is the first field after the parenthesised command name.
	s := string(b)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] != 'Z'
	}
	return true
}

func TestTimeoutKillsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := "#!/bin/sh\nsleep 100 &\necho $! > " + pidFile + "\nwait\n"
	r, env := setup(t, "pre-deploy", script, 0o755)
	r.Timeout = 500 * time.Millisecond
	r.KillGrace = 2 * time.Second
	start := time.Now()
	ran, err := r.Run(context.Background(), PreDeploy, env, nil)
	if !ran || err == nil || !strings.Contains(err.Error(), "timed out after 500ms") {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if time.Since(start) > 8*time.Second {
		t.Errorf("took too long: %v", time.Since(start))
	}
	b, e := os.ReadFile(pidFile)
	if e != nil {
		t.Fatal(e)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(3 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("grandchild survived")
	}
}

func TestSigkillAfterGrace(t *testing.T) {
	script := "#!/bin/sh\ntrap '' TERM\nwhile :; do sleep 1; done\n"
	r, env := setup(t, "pre-deploy", script, 0o755)
	r.Timeout = 300 * time.Millisecond
	r.KillGrace = 500 * time.Millisecond
	_, err := r.Run(context.Background(), PreDeploy, env, nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err=%v", err)
	}
}

func TestCtxCancel(t *testing.T) {
	r, env := setup(t, "pre-deploy", "#!/bin/sh\nsleep 100\n", 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := r.Run(ctx, PreDeploy, env, nil)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err=%v", err)
	}
}

func legacy(t *testing.T, body string) (*Runner, Env) {
	r, env := setup(t, "", "", 0)
	if err := os.WriteFile(filepath.Join(r.RepoRoot, "ci-hooks.sh"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r.LegacyBash = "ci-hooks.sh"
	return r, env
}

func TestLegacyShim(t *testing.T) {
	r, env := legacy(t, `pre_deploy() {
  echo "PROY=$PROY SHA=$SHA"
  printf 'C=%s\n' "${C[*]}"
  printf 'n=%s\n' "${#C[@]}"
}
`)
	var buf bytes.Buffer
	ran, err := r.Run(context.Background(), PreDeploy, env, &buf)
	if !ran || err != nil {
		t.Fatalf("ran=%v err=%v out=%s", ran, err, buf.String())
	}
	for _, w := range []string{"PROY=demo SHA=abc", "C=-f a.yml -f b.yml", "n=4"} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("missing %q in %q", w, buf.String())
		}
	}
	// undefined function: not run
	ran, err = r.Run(context.Background(), PostDeploy, env, &buf)
	if ran || err != nil {
		t.Fatalf("undefined: ran=%v err=%v", ran, err)
	}
}

func TestLegacyFailure(t *testing.T) {
	r, env := legacy(t, "pre_deploy() { false; }\n")
	ran, err := r.Run(context.Background(), PreDeploy, env, nil)
	if !ran || err == nil {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
}

func TestNewStyleWinsOverLegacy(t *testing.T) {
	r, env := legacy(t, "pre_deploy() { echo legacy; }\n")
	hd := filepath.Join(r.RepoRoot, ".quayside", "hooks")
	os.MkdirAll(hd, 0o755)
	os.WriteFile(filepath.Join(hd, "pre-deploy"), []byte("#!/bin/sh\necho new\n"), 0o755)
	var note string
	r.Logf = func(f string, a ...any) { note = f }
	var buf bytes.Buffer
	ran, err := r.Run(context.Background(), PreDeploy, env, &buf)
	if !ran || err != nil || strings.TrimSpace(buf.String()) != "new" || note == "" {
		t.Fatalf("ran=%v err=%v out=%q note=%q", ran, err, buf.String(), note)
	}
}

// A command that fails under `set -e` must not end the hook silently.
func TestLegacyFailureNamesTheCommand(t *testing.T) {
	r, env := legacy(t, "smoke_test() {\n  x=$(false)\n  echo unreachable\n}\n")
	var buf bytes.Buffer
	_, err := r.Run(context.Background(), SmokeTest, env, &buf)
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(buf.String(), "command failed with status 1") || !strings.Contains(buf.String(), "false") {
		t.Errorf("output does not name the failed command: %q", buf.String())
	}
}
