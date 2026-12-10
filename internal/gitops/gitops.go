// Package gitops wraps the git CLI for the operations a deploy needs: branch
// resolution, fetch + hard reset, fast-forward pulls and remote head lookup.
package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Git is the set of git effects the pipeline uses. Exec is the real
// implementation; gitopsfake provides an in-memory one.
type Git interface {
	// DefaultBranch returns the branch the remote's HEAD points at. It never
	// guesses: when the remote does not say, it is an error.
	DefaultBranch(ctx context.Context, dir string) (string, error)
	// Sync fetches origin/<branch> and hard-resets the working tree to it,
	// then updates submodules when .gitmodules exists. Untracked and ignored
	// files are left alone. prevSHA is empty when the repo had no commit yet.
	// A non-empty pin resets to that commit instead of the branch head; it
	// must be a full sha that the fetched branch contains.
	Sync(ctx context.Context, dir, branch, pin string) (newSHA, prevSHA string, err error)
	// PullFFOnly fast-forwards the current branch. It fails, changing
	// nothing, on local changes to tracked files or when history diverged.
	PullFFOnly(ctx context.Context, dir string) (changed bool, err error)
	// RemoteHead returns the sha of <branch> on origin without fetching.
	RemoteHead(ctx context.Context, dir, branch string) (string, error)
}

// Exec runs the git CLI.
type Exec struct {
	// Bin is the git executable; "git" when empty.
	Bin string
}

// New returns an Exec using "git" from PATH.
func New() *Exec { return &Exec{} }

var _ Git = (*Exec)(nil)

// FullSHA reports whether s is a full hex commit id (SHA-1 or SHA-256).
func FullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidateBranch rejects names that could be read as an option or that git
// would not accept as a branch.
func ValidateBranch(b string) error {
	switch {
	case b == "":
		return errors.New("empty branch name")
	case strings.HasPrefix(b, "-"):
		return fmt.Errorf("invalid branch name %q: starts with '-'", b)
	case strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") ||
		strings.Contains(b, "..") || strings.Contains(b, "//") || strings.Contains(b, "@{") || b == "@":
		return fmt.Errorf("invalid branch name %q", b)
	}
	for _, r := range b {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return fmt.Errorf("invalid branch name %q: forbidden character %q", b, r)
		}
	}
	for _, part := range strings.Split(b, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return fmt.Errorf("invalid branch name %q", b)
		}
	}
	return nil
}

func (g *Exec) run(ctx context.Context, dir string, args ...string) (string, error) {
	bin := g.Bin
	if bin == "" {
		bin = "git"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", fmt.Errorf("git %s: %w", args[0], cerr)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// DefaultBranch implements Git.
func (g *Exec) DefaultBranch(ctx context.Context, dir string) (string, error) {
	out, err := g.run(ctx, dir, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "ref: refs/heads/")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, "\t")
		if name = strings.TrimSpace(name); name != "" {
			return name, nil
		}
	}
	return "", errors.New("cannot determine the remote default branch: origin did not report a symbolic HEAD (set branch in the host config)")
}

// Sync implements Git.
func (g *Exec) Sync(ctx context.Context, dir, branch, pin string) (string, string, error) {
	if err := ValidateBranch(branch); err != nil {
		return "", "", err
	}
	if pin != "" && !FullSHA(pin) {
		return "", "", fmt.Errorf("invalid pinned commit %q: want a full sha", pin)
	}
	prev, err := g.run(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		prev = "" // unborn branch
	}
	refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", branch, branch)
	if _, err := g.run(ctx, dir, "fetch", "--prune", "origin", refspec); err != nil {
		return "", prev, err
	}
	target := "refs/remotes/origin/" + branch
	if pin != "" {
		if _, err := g.run(ctx, dir, "merge-base", "--is-ancestor", pin, target); err != nil {
			return "", prev, fmt.Errorf("commit %s is not on origin/%s: %w", pin, branch, err)
		}
		target = pin
	}
	if _, err := g.run(ctx, dir, "checkout", "--force", "-B", branch, target); err != nil {
		return "", prev, err
	}
	if _, err := g.run(ctx, dir, "reset", "--hard", target); err != nil {
		return "", prev, err
	}
	if _, err := os.Stat(dir + "/.gitmodules"); err == nil {
		if _, err := g.run(ctx, dir, "submodule", "update", "--init", "--recursive"); err != nil {
			return "", prev, err
		}
	}
	sha, err := g.run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", prev, err
	}
	return sha, prev, nil
}

// PullFFOnly implements Git.
func (g *Exec) PullFFOnly(ctx context.Context, dir string) (bool, error) {
	status, err := g.run(ctx, dir, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return false, err
	}
	if status != "" {
		return false, fmt.Errorf("local changes in %s, refusing to pull:\n%s", dir, status)
	}
	before, err := g.run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	if _, err := g.run(ctx, dir, "pull", "--ff-only"); err != nil {
		return false, err
	}
	after, err := g.run(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	return before != after, nil
}

// RemoteHead implements Git.
func (g *Exec) RemoteHead(ctx context.Context, dir, branch string) (string, error) {
	if err := ValidateBranch(branch); err != nil {
		return "", err
	}
	out, err := g.run(ctx, dir, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(line, "\t")
		if ok && ref == "refs/heads/"+branch {
			return sha, nil
		}
	}
	return "", fmt.Errorf("branch %q not found on origin", branch)
}
