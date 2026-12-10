package lock

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const helperEnv = "QUAYSIDE_LOCK_HELPER"

// TestMain doubles as the helper process: it takes the lock named by the
// environment, prints "locked", and holds it until stdin is closed.
func TestMain(m *testing.M) {
	if path := os.Getenv(helperEnv); path != "" {
		l, err := TryAcquire(path)
		if err != nil {
			os.Stdout.WriteString("error: " + err.Error() + "\n")
			os.Exit(1)
		}
		os.Stdout.WriteString("locked\n")
		buf := make([]byte, 1)
		os.Stdin.Read(buf)
		l.Release()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// holdInProcess starts a helper process holding path and returns a stop func.
func holdInProcess(t *testing.T, path string) (stop func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), helperEnv+"="+path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if strings.TrimSpace(line) != "locked" {
		cmd.Process.Kill()
		t.Fatalf("helper said %q", line)
	}
	var stopped bool
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		stdin.Close()
		cmd.Wait()
	}
	t.Cleanup(stop)
	return stop
}

func TestPaths(t *testing.T) {
	s := "/state"
	if got := Project(s, "shop"); got != "/state/locks/project.shop" {
		t.Error(got)
	}
	if got := SecretsSource(s, "central"); got != "/state/locks/secrets.central" {
		t.Error(got)
	}
	if got := Build(s); got != "/state/locks/build.0" {
		t.Error(got)
	}
	if got := BuildSlot(s, 2); got != "/state/locks/build.2" {
		t.Error(got)
	}
	if got := Project(s, "../x/y"); filepath.Dir(got) != "/state/locks" {
		t.Errorf("name escaped the lock dir: %s", got)
	}
}

func TestPermissions(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	l, err := TryAcquire(Project(state, "p"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if st, _ := os.Stat(filepath.Join(state, "locks")); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(l.Path()); st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v", st.Mode().Perm())
	}
}

func TestExclusionInProcess(t *testing.T) {
	path := Project(t.TempDir(), "p")
	l, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryAcquire(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked", err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Errorf("second Release: %v", err)
	}
	l2, err := TryAcquire(path)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	l2.Release()
}

func TestCrossProcessExclusion(t *testing.T) {
	path := Project(t.TempDir(), "p")
	stop := holdInProcess(t, path)

	if _, err := TryAcquire(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked while another process holds it", err)
	}

	got := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		l, err := Acquire(ctx, path)
		if err == nil {
			l.Release()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("Acquire returned early: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	stop()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("Acquire after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Acquire did not wake up after the holder exited")
	}
}

func TestAcquireHonoursContext(t *testing.T) {
	path := Project(t.TempDir(), "p")
	l, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Acquire(ctx, path)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}

	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := Acquire(cctx, filepath.Join(t.TempDir(), "free")); !errors.Is(err, context.Canceled) {
		t.Errorf("already-cancelled ctx: err = %v", err)
	}
}

func TestBuildSlots(t *testing.T) {
	state := t.TempDir()
	ctx := context.Background()
	a, err := AcquireBuild(ctx, state, 2)
	if err != nil {
		t.Fatal(err)
	}
	b, err := AcquireBuild(ctx, state, 2)
	if err != nil {
		t.Fatal(err)
	}
	if a.Path() == b.Path() {
		t.Fatal("both holders got the same slot")
	}
	tctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := AcquireBuild(tctx, state, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third acquire: %v", err)
	}
	a.Release()
	c, err := AcquireBuild(ctx, state, 2)
	if err != nil {
		t.Fatal(err)
	}
	if c.Path() != a.Path() {
		t.Errorf("got %s, want freed slot %s", c.Path(), a.Path())
	}
	b.Release()
	c.Release()
	if _, err := AcquireBuild(ctx, state, 0); err == nil {
		t.Error("concurrency 0 accepted")
	}
}

func TestHolderDeathReleases(t *testing.T) {
	path := Project(t.TempDir(), "p")
	stop := holdInProcess(t, path)
	stop()
	l, err := TryAcquire(path)
	if err != nil {
		t.Fatalf("lock still held after the holder exited: %v", err)
	}
	l.Release()
}
