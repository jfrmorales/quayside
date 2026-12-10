package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jfrmorales/quayside/internal/config"
)

// execute runs the CLI and returns its output and exit code.
func execute(t *testing.T, env config.Env, environ map[string]string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	root := newRootCmd(env, func(k string) string { return environ[k] })
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(args)
	err := root.Execute()
	if err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			return out.String(), errb.String() + ee.Error(), ee.code
		}
		return out.String(), errb.String() + err.Error(), exitFailed
	}
	return out.String(), errb.String(), 0
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testEnv(home string) config.Env { return config.Env{Home: home, Username: "alice", UID: 1000} }

func TestVersion(t *testing.T) {
	out, _, code := execute(t, testEnv("/h"), nil, "version")
	if code != 0 || strings.TrimSpace(out) != version {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestStubsNotImplemented(t *testing.T) {
	for _, args := range [][]string{
		{"serve"}, {"deploy", "shop"}, {"deploy", "shop", "--force"}, {"rollback", "shop", "abc"},
		{"status"}, {"history", "shop"}, {"logs", "shop"}, {"secrets", "--check", "--all"},
		{"prune", "--dry-run"}, {"ssh-dispatch"}, {"release", "shop"},
	} {
		_, stderr, code := execute(t, testEnv("/h"), nil, args...)
		if code != 1 || !strings.Contains(stderr, "not implemented yet") {
			t.Errorf("%v: code=%d stderr=%q", args, code, stderr)
		}
	}
}

func TestValidateOK(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "shop")
	write(t, filepath.Join(proj, "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(proj, ".quayside.yaml"), "health: {timeout: 1m}\n")
	cfg := filepath.Join(home, "c.yaml")
	write(t, cfg, "projects:\n  shop: {repo: r, path: ~/shop}\n")

	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg)
	if code != 0 || strings.TrimSpace(out) != "ok" {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestValidateProblems(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "shop")
	write(t, filepath.Join(proj, "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(proj, ".quayside.yaml"), "rollback: {keep: 0}\nhealth: {max_restarts: 0}\n")
	cfg := filepath.Join(home, "c.yaml")
	write(t, cfg, "build_concurrency: 0\nprojects:\n  shop: {repo: r, path: ~/shop}\n  gone: {repo: r, path: ~/gone}\n")

	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg)
	if code != 3 {
		t.Fatalf("code = %d", code)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := []string{
		cfg + ": build_concurrency: must be >= 1, got 0",
		cfg + ": projects.gone.path: " + filepath.Join(home, "gone") + " does not exist or is not a directory",
		filepath.Join(proj, ".quayside.yaml") + ": health.max_restarts: must be >= 1, got 0",
		filepath.Join(proj, ".quayside.yaml") + ": rollback.keep: must be >= 1, got 0",
	}
	if len(lines) != len(want) {
		t.Fatalf("lines:\n%s", out)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestValidateMissingPathAloneIsAProblem(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, "c.yaml")
	write(t, cfg, "projects:\n  gone: {repo: r, path: ~/gone}\n")
	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg)
	if code != 3 || !strings.Contains(out, "projects.gone.path") {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestValidateLegacyBashMissing(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "shop")
	write(t, filepath.Join(proj, "compose.yaml"), "services: {}\n")
	write(t, filepath.Join(proj, ".quayside.yaml"), "hooks: {legacy_bash: scripts/hooks.sh}\n")
	cfg := filepath.Join(home, "c.yaml")
	write(t, cfg, "projects:\n  shop: {repo: r, path: ~/shop}\n")
	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg)
	if code != 3 || !strings.Contains(out, "hooks.legacy_bash: file \"scripts/hooks.sh\" not found") {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestValidateUnknownField(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, "c.yaml")
	write(t, cfg, "bogus: 1\n")
	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg)
	if code != 3 || !strings.Contains(out, `c.yaml: line 1: unknown field "bogus"`) {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestValidateMissingHostConfig(t *testing.T) {
	home := t.TempDir()
	_, errOut, code := execute(t, testEnv(home), nil, "validate")
	if code != 3 || !strings.Contains(errOut, "read host config") {
		t.Errorf("code=%d err=%q", code, errOut)
	}
}

func TestValidateConfigFromEnvAndFlagPrecedence(t *testing.T) {
	home := t.TempDir()
	good := filepath.Join(home, "good.yaml")
	bad := filepath.Join(home, "bad.yaml")
	write(t, good, "projects: {}\n")
	write(t, bad, "bogus: 1\n")

	if _, _, code := execute(t, testEnv(home), map[string]string{"QUAYSIDE_CONFIG": good}, "validate"); code != 0 {
		t.Errorf("env var good config: code %d", code)
	}
	if _, _, code := execute(t, testEnv(home), map[string]string{"QUAYSIDE_CONFIG": good}, "validate", "--config", bad); code != 3 {
		t.Errorf("flag should override env: code %d", code)
	}
}

func TestValidateProjectWithoutQuaysideFile(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "p")
	write(t, filepath.Join(proj, "docker-compose.yml"), "services: {}\n")
	cfg := filepath.Join(home, "c.yaml")
	write(t, cfg, "projects:\n  p: {repo: r, path: "+proj+"}\n")
	if _, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg); code != 0 {
		t.Errorf("missing .quayside.yaml should mean defaults, code %d", code)
	}
	// Without any compose file the defaults are not enough.
	empty := filepath.Join(home, "q")
	write(t, filepath.Join(empty, "README"), "x")
	write(t, cfg, "projects:\n  q: {repo: r, path: "+empty+"}\n")
	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", cfg)
	if code != 3 || !strings.Contains(out, "compose.files: no compose file found") {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestValidateExamples(t *testing.T) {
	// Run as a user that is not root so the check does not depend on who
	// runs the tests; the examples carry no owner field.
	// Project paths must exist, so create the example's.
	home := t.TempDir()
	write(t, filepath.Join(home, "repositories", "shop", "compose.yaml"), "services: {}\n")
	out, _, code := execute(t, testEnv(home), nil, "validate", "--config", "../../examples/config.yaml")
	if code != 0 {
		t.Errorf("code = %d, out = %q", code, out)
	}
}
