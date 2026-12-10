package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestWebRejectsInvalidConfig(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, "cfg.yaml"), "bogus: 1\n")
	_, _, code := execute(t, testEnv(home), nil, "web", "--config", filepath.Join(home, "cfg.yaml"))
	if code != exitRejected {
		t.Errorf("code=%d, want %d", code, exitRejected)
	}
}

func TestWebStartsAndStopsOnCancel(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, "cfg.yaml"), "state_dir: "+filepath.Join(home, "state")+"\n")
	root := newRootCmd(testEnv(home), func(string) string { return "" })
	var errb bytes.Buffer
	root.SetErr(&errb)
	root.SetArgs([]string{"web", "--config", filepath.Join(home, "cfg.yaml"), "--listen", "127.0.0.1:0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("web: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("web did not stop after cancel")
	}
}
