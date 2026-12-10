package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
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

func setupEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.invalid")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
}

// remote creates a bare repo whose HEAD is branch, seeded with one commit
// holding a.txt, and returns its path and a pusher working clone.
func remote(t *testing.T, branch string) (bare, pusher string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "remote.git")
	git(t, root, "init", "--bare", "--initial-branch="+branch, bare)
	pusher = filepath.Join(root, "pusher")
	git(t, root, "clone", bare, pusher)
	git(t, pusher, "checkout", "-B", branch)
	write(t, filepath.Join(pusher, "a.txt"), "one\n")
	git(t, pusher, "add", ".")
	git(t, pusher, "commit", "-m", "one")
	git(t, pusher, "push", "origin", branch)
	return bare, pusher
}

func clone(t *testing.T, bare string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "work")
	git(t, filepath.Dir(dir), "clone", bare, dir)
	return dir
}

func commit(t *testing.T, repo, file, content string) string {
	t.Helper()
	write(t, filepath.Join(repo, file), content)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "c "+content)
	return git(t, repo, "rev-parse", "HEAD")
}

func TestDefaultBranch(t *testing.T) {
	setupEnv(t)
	for _, b := range []string{"main", "master", "release/x"} {
		bare, _ := remote(t, b)
		got, err := New().DefaultBranch(context.Background(), clone(t, bare))
		if err != nil || got != b {
			t.Errorf("remote HEAD %q: got %q, %v", b, got, err)
		}
	}
}

func TestDefaultBranchUndeterminable(t *testing.T) {
	setupEnv(t)
	root := t.TempDir()
	bare := filepath.Join(root, "empty.git")
	git(t, root, "init", "--bare", bare)
	dir := filepath.Join(root, "w")
	git(t, root, "init", dir)
	git(t, dir, "remote", "add", "origin", bare)
	got, err := New().DefaultBranch(context.Background(), dir)
	if err == nil {
		t.Fatalf("expected error, got %q", got)
	}
	if got != "" {
		t.Errorf("must not guess, got %q", got)
	}
}

func TestSyncResetsTrackedKeepsIgnored(t *testing.T) {
	setupEnv(t)
	bare, pusher := remote(t, "main")
	write(t, filepath.Join(pusher, ".gitignore"), ".env\n")
	first := commit(t, pusher, "b.txt", "b\n")
	git(t, pusher, "push", "origin", "main")

	dir := clone(t, bare)
	write(t, filepath.Join(dir, ".env"), "SECRET=1\n")
	write(t, filepath.Join(dir, "a.txt"), "local edit\n")
	write(t, filepath.Join(dir, "untracked.txt"), "keep\n")

	second := commit(t, pusher, "a.txt", "two\n")
	git(t, pusher, "push", "origin", "main")

	newSHA, prev, err := New().Sync(context.Background(), dir, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if newSHA != second || prev != first {
		t.Errorf("new=%s prev=%s, want %s / %s", newSHA, prev, second, first)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "two\n" {
		t.Errorf("a.txt = %q", b)
	}
	for _, f := range []string{".env", "untracked.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s did not survive: %v", f, err)
		}
	}
}

func TestSyncPinned(t *testing.T) {
	setupEnv(t)
	bare, pusher := remote(t, "main")
	first := commit(t, pusher, "p.txt", "p1\n")
	second := commit(t, pusher, "p.txt", "p2\n")
	git(t, pusher, "push", "origin", "main")
	dir := clone(t, bare)

	sha, _, err := New().Sync(context.Background(), dir, "main", first)
	if err != nil || sha != first {
		t.Fatalf("pinned to the older commit: sha=%s err=%v", sha, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "p.txt")); string(b) != "p1\n" {
		t.Errorf("a.txt = %q", b)
	}
	// A commit that is not on the branch is refused.
	git(t, pusher, "checkout", "-b", "side")
	side := commit(t, pusher, "s.txt", "s\n")
	git(t, pusher, "push", "origin", "side")
	if _, _, err := New().Sync(context.Background(), dir, "main", side); err == nil {
		t.Error("a commit of another branch was accepted")
	}
	for _, bad := range []string{"HEAD", "--upload-pack=x", second[:12]} {
		if _, _, err := New().Sync(context.Background(), dir, "main", bad); err == nil {
			t.Errorf("pin %q accepted", bad)
		}
	}
}

func TestSyncSwitchesBranchAndHandlesForcePush(t *testing.T) {
	setupEnv(t)
	bare, pusher := remote(t, "main")
	git(t, pusher, "checkout", "-b", "release")
	rel := commit(t, pusher, "r.txt", "r\n")
	git(t, pusher, "push", "origin", "release")
	dir := clone(t, bare)

	sha, _, err := New().Sync(context.Background(), dir, "release", "")
	if err != nil || sha != rel {
		t.Fatalf("sha=%s err=%v", sha, err)
	}
	// Force-push a rewritten history; Sync must follow it.
	git(t, pusher, "reset", "--hard", "HEAD~1")
	rew := commit(t, pusher, "r.txt", "rewritten\n")
	git(t, pusher, "push", "--force", "origin", "release")
	sha, prev, err := New().Sync(context.Background(), dir, "release", "")
	if err != nil || sha != rew || prev != rel {
		t.Fatalf("sha=%s prev=%s err=%v", sha, prev, err)
	}
}

func TestSyncSubmodules(t *testing.T) {
	setupEnv(t)
	subBare, _ := remote(t, "main")
	bare, pusher := remote(t, "main")
	git(t, pusher, "submodule", "add", subBare, "vendor/sub")
	git(t, pusher, "commit", "-m", "add submodule")
	git(t, pusher, "push", "origin", "main")
	dir := clone(t, bare)
	if _, _, err := New().Sync(context.Background(), dir, "main", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vendor", "sub", "a.txt")); err != nil {
		t.Errorf("submodule not initialised: %v", err)
	}
}

func TestSyncRejectsBadBranch(t *testing.T) {
	g := New()
	for _, b := range []string{"", "-x", "--upload-pack=evil", "a b", "a..b", "a:b", "x.lock", "/a", "a@{1}"} {
		if _, _, err := g.Sync(context.Background(), t.TempDir(), b, ""); err == nil {
			t.Errorf("branch %q accepted", b)
		}
		if _, err := g.RemoteHead(context.Background(), t.TempDir(), b); err == nil {
			t.Errorf("RemoteHead: branch %q accepted", b)
		}
	}
	for _, b := range []string{"main", "release/1.2", "feat_x-y"} {
		if err := ValidateBranch(b); err != nil {
			t.Errorf("branch %q rejected: %v", b, err)
		}
	}
}

func TestSyncMissingBranchErrorMentionsStderr(t *testing.T) {
	setupEnv(t)
	bare, _ := remote(t, "main")
	_, _, err := New().Sync(context.Background(), clone(t, bare), "nope", "")
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v", err)
	}
}

func TestPullFFOnly(t *testing.T) {
	setupEnv(t)
	bare, pusher := remote(t, "main")
	dir := clone(t, bare)
	g := New()
	ctx := context.Background()

	changed, err := g.PullFFOnly(ctx, dir)
	if err != nil || changed {
		t.Fatalf("up to date: changed=%v err=%v", changed, err)
	}

	want := commit(t, pusher, "b.txt", "b\n")
	git(t, pusher, "push", "origin", "main")
	changed, err = g.PullFFOnly(ctx, dir)
	if err != nil || !changed {
		t.Fatalf("fast-forward: changed=%v err=%v", changed, err)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("HEAD = %s, want %s", got, want)
	}

	// Local change to a tracked file: refuse, leave it untouched.
	commit(t, pusher, "c.txt", "c\n")
	git(t, pusher, "push", "origin", "main")
	write(t, filepath.Join(dir, "a.txt"), "dirty\n")
	before := git(t, dir, "rev-parse", "HEAD")
	if _, err := g.PullFFOnly(ctx, dir); err == nil {
		t.Fatal("expected failure on local changes")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "dirty\n" {
		t.Errorf("local change was overwritten: %q", b)
	}
	if git(t, dir, "rev-parse", "HEAD") != before {
		t.Error("HEAD moved")
	}
	git(t, dir, "checkout", "--", "a.txt")

	// Divergence: local commit plus a new remote commit.
	commit(t, dir, "local.txt", "l\n")
	diverged := git(t, dir, "rev-parse", "HEAD")
	if _, err := g.PullFFOnly(ctx, dir); err == nil {
		t.Fatal("expected failure on divergence")
	}
	if git(t, dir, "rev-parse", "HEAD") != diverged {
		t.Error("HEAD moved on divergence")
	}
}

func TestRemoteHead(t *testing.T) {
	setupEnv(t)
	bare, pusher := remote(t, "main")
	dir := clone(t, bare)
	g := New()
	want := git(t, pusher, "rev-parse", "HEAD")
	got, err := g.RemoteHead(context.Background(), dir, "main")
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
	if _, err := g.RemoteHead(context.Background(), dir, "nope"); err == nil {
		t.Error("expected error for a missing branch")
	}
}

func TestContextCancelled(t *testing.T) {
	setupEnv(t)
	bare, _ := remote(t, "main")
	dir := clone(t, bare)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New().RemoteHead(ctx, dir, "main"); err == nil {
		t.Error("expected error with a cancelled context")
	}
}
