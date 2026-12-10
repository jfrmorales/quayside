// Package lock provides advisory file locks (flock) that serialize deploys
// per project, builds globally, and access to a shared secrets source. They
// work across processes, so concurrent CLI runs and a future daemon exclude
// each other, and the kernel drops them if the holder dies.
package lock

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// ErrLocked is returned by TryAcquire when another holder has the lock.
var ErrLocked = errors.New("lock is held by another process")

// Lock is a held lock. Release it exactly once; extra calls are no-ops.
type Lock struct {
	path string
	mu   sync.Mutex
	f    *os.File
}

// Path returns the lock file path.
func (l *Lock) Path() string { return l.path }

const (
	dirName    = "locks"
	minBackoff = 5 * time.Millisecond
	maxBackoff = 100 * time.Millisecond
)

func name(stateDir, kind, id string) string {
	return filepath.Join(stateDir, dirName, kind+"."+url.PathEscape(id))
}

// Project is the lock file of one project's deploy.
func Project(stateDir, project string) string { return name(stateDir, "project", project) }

// SecretsSource is the lock file of a shared secrets source.
func SecretsSource(stateDir, source string) string { return name(stateDir, "secrets", source) }

// Build is the lock file of the first build slot, i.e. the global build lock
// when build_concurrency is 1.
func Build(stateDir string) string { return BuildSlot(stateDir, 0) }

// BuildSlot is the lock file of build slot i.
func BuildSlot(stateDir string, i int) string { return name(stateDir, "build", strconv.Itoa(i)) }

func open(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	return f, nil
}

// TryAcquire takes the lock without waiting. It returns ErrLocked when it is
// held elsewhere.
func TryAcquire(path string) (*Lock, error) {
	f, err := open(path)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	return &Lock{path: path, f: f}, nil
}

// Acquire waits for the lock until ctx is done, polling with backoff.
func Acquire(ctx context.Context, path string) (*Lock, error) {
	return acquireAny(ctx, []string{path})
}

// AcquireBuild waits for any free build slot out of concurrency slots.
func AcquireBuild(ctx context.Context, stateDir string, concurrency int) (*Lock, error) {
	if concurrency < 1 {
		return nil, fmt.Errorf("build concurrency must be >= 1, got %d", concurrency)
	}
	paths := make([]string, concurrency)
	for i := range paths {
		paths[i] = BuildSlot(stateDir, i)
	}
	return acquireAny(ctx, paths)
}

func acquireAny(ctx context.Context, paths []string) (*Lock, error) {
	delay := minBackoff
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, p := range paths {
			l, err := TryAcquire(p)
			if err == nil {
				return l, nil
			}
			if !errors.Is(err, ErrLocked) {
				return nil, err
			}
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		if delay *= 2; delay > maxBackoff {
			delay = maxBackoff
		}
	}
}

// Release drops the lock. The file stays on disk, which is what makes flock
// safe to reuse.
func (l *Lock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	// Closing releases the flock; the explicit unlock is for dup'd fds.
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return f.Close()
}
