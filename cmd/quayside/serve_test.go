package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/server"
)

// syncBuffer is a bytes.Buffer safe for the daemon's log goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// startDaemon runs `serve --no-poll` on a free port and waits for its socket.
func startDaemon(t *testing.T, home, cfg string) (stop func() error, logs *syncBuffer) {
	t.Helper()
	root := newRootCmd(testEnv(home), func(string) string { return "" })
	logs = &syncBuffer{}
	root.SetErr(logs)
	root.SetOut(logs)
	root.SetArgs([]string{"serve", "--config", cfg, "--listen", "127.0.0.1:0", "--no-poll", "--grace", "5s"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	sock := server.SocketPath(filepath.Join(home, "state"))
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		select {
		case err := <-done:
			cancel()
			t.Fatalf("serve exited early: %v\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("no socket after 10s\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			t.Fatal("serve did not stop")
			return nil
		}
	}, logs
}

func TestServeSocketReloadAndStop(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, "c.yaml")
	state := filepath.Join(home, "state")
	write(t, cfg, "state_dir: "+state+"\nprojects:\n  shop: {repo: r, path: "+filepath.Join(home, "shop")+"}\n")
	stop, logs := startDaemon(t, home, cfg)

	// A second daemon on the same state dir is refused.
	_, stderr, code := execute(t, testEnv(home), nil, "serve", "--config", cfg, "--listen", "127.0.0.1:0", "--no-poll")
	if code != exitFailed || !strings.Contains(stderr, "another quayside daemon") {
		t.Errorf("second daemon: code=%d stderr=%q", code, stderr)
	}

	// An unknown project goes through the daemon and is rejected.
	_, stderr, code = execute(t, testEnv(home), nil, "deploy", "nope", "--config", cfg)
	if code != exitRejected {
		t.Errorf("deploy nope: code=%d stderr=%q", code, stderr)
	}

	// Reload picks up a new project; an invalid config is refused.
	write(t, cfg, "state_dir: "+state+"\nprojects:\n  shop: {repo: r, path: "+filepath.Join(home, "shop")+"}\n  blog: {repo: r, path: "+filepath.Join(home, "blog")+"}\n")
	if out, stderr, code := execute(t, testEnv(home), nil, "reload", "--config", cfg); code != 0 || !strings.Contains(out, "reloaded") {
		t.Errorf("reload: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if !strings.Contains(logs.String(), "2 project(s)") {
		t.Errorf("reload not logged:\n%s", logs.String())
	}
	// The CLI finds the daemon through state_dir: a moved one has no daemon.
	write(t, cfg, "state_dir: "+filepath.Join(home, "other")+"\n")
	if _, stderr, code := execute(t, testEnv(home), nil, "reload", "--config", cfg); code != exitFailed || !strings.Contains(stderr, "no quayside daemon") {
		t.Errorf("reload without a daemon: code=%d stderr=%q", code, stderr)
	}

	if err := stop(); err != nil {
		t.Errorf("serve: %v\n%s", err, logs.String())
	}
	if _, err := os.Stat(server.SocketPath(state)); !os.IsNotExist(err) {
		t.Errorf("socket left behind: %v", err)
	}
}
