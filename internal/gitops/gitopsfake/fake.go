// Package gitopsfake is an in-memory gitops.Git for pipeline tests.
package gitopsfake

import (
	"context"
	"fmt"
	"sync"

	"github.com/jfrmorales/quayside/internal/gitops"
)

// Repo is the fake state of one working directory.
type Repo struct {
	Default string            // remote HEAD branch
	Heads   map[string]string // branch -> remote sha
	Current string            // sha checked out locally
	// Older lists shas that are on a branch besides its head (for pins).
	Older map[string][]string
}

// Fake implements gitops.Git. Repos are keyed by dir. Errors, when set, are
// returned by the named method ("DefaultBranch", "Sync", "PullFFOnly",
// "RemoteHead") for every dir. Calls records "<method> <dir>".
type Fake struct {
	mu     sync.Mutex
	Repos  map[string]*Repo
	Errors map[string]error
	Calls  []string
}

var _ gitops.Git = (*Fake)(nil)

// New returns an empty Fake.
func New() *Fake {
	return &Fake{Repos: map[string]*Repo{}, Errors: map[string]error{}}
}

func (f *Fake) enter(method, dir string) (*Repo, error) {
	f.Calls = append(f.Calls, method+" "+dir)
	if err := f.Errors[method]; err != nil {
		return nil, err
	}
	r, ok := f.Repos[dir]
	if !ok {
		return nil, fmt.Errorf("gitopsfake: no repo at %s", dir)
	}
	return r, nil
}

func (f *Fake) DefaultBranch(_ context.Context, dir string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.enter("DefaultBranch", dir)
	if err != nil {
		return "", err
	}
	if r.Default == "" {
		return "", fmt.Errorf("gitopsfake: no default branch for %s", dir)
	}
	return r.Default, nil
}

func (f *Fake) Sync(_ context.Context, dir, branch, pin string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := gitops.ValidateBranch(branch); err != nil {
		return "", "", err
	}
	r, err := f.enter("Sync", dir)
	if err != nil {
		return "", "", err
	}
	sha, ok := r.Heads[branch]
	if !ok {
		return "", r.Current, fmt.Errorf("gitopsfake: branch %q not found", branch)
	}
	if pin != "" && pin != sha {
		found := false
		for _, o := range r.Older[branch] {
			found = found || o == pin
		}
		if !found {
			return "", r.Current, fmt.Errorf("gitopsfake: commit %s is not on %s", pin, branch)
		}
		sha = pin
	}
	if pin != "" {
		f.Calls[len(f.Calls)-1] += "@" + pin
	}
	prev := r.Current
	r.Current = sha
	return sha, prev, nil
}

func (f *Fake) PullFFOnly(_ context.Context, dir string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.enter("PullFFOnly", dir)
	if err != nil {
		return false, err
	}
	sha := r.Heads[r.Default]
	changed := sha != "" && sha != r.Current
	if sha != "" {
		r.Current = sha
	}
	return changed, nil
}

func (f *Fake) RemoteHead(_ context.Context, dir, branch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.enter("RemoteHead", dir)
	if err != nil {
		return "", err
	}
	sha, ok := r.Heads[branch]
	if !ok {
		return "", fmt.Errorf("gitopsfake: branch %q not found", branch)
	}
	return sha, nil
}
