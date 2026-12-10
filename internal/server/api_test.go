package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jfrmorales/quayside/internal/config"
	"github.com/jfrmorales/quayside/internal/pipeline"
	"github.com/jfrmorales/quayside/internal/store"
)

func TestClientWithoutDaemon(t *testing.T) {
	dir := t.TempDir()
	cl := Client{Path: SocketPath(dir)}
	if _, err := cl.Deploy(context.Background(), DeployRequest{Project: "shop"}, nil); !errors.Is(err, ErrNoDaemon) {
		t.Errorf("missing socket: %v", err)
	}
	// A stale socket file with nobody behind it.
	ln, err := ListenSocket(cl.Path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Stat(cl.Path); err != nil {
		t.Fatalf("stale socket not left: %v", err)
	}
	if _, err := cl.Queue(context.Background()); !errors.Is(err, ErrNoDaemon) {
		t.Errorf("stale socket: %v", err)
	}
	// A new daemon replaces the stale file.
	ln, err = ListenSocket(cl.Path)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	ln.Close()
}

func TestAPIDeployStreamsTheLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "deploy.log")
	host := &config.Host{Projects: map[string]config.Project{"shop": {}}}

	release := make(chan struct{})
	var gotTrigger string
	q := NewQueue(context.Background(), func(ctx context.Context, r Request, onStart func(int64, string)) (pipeline.Outcome, error) {
		gotTrigger = r.Trigger
		if err := os.WriteFile(logPath, []byte("==> sync\n"), 0o600); err != nil {
			return pipeline.Outcome{}, err
		}
		onStart(7, logPath)
		<-release
		f, _ := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString("==> result: warning\n")
		f.Close()
		return pipeline.Outcome{DeployID: 7, Project: r.Project, Result: store.ResultWarning, LogPath: logPath}, nil
	})
	api := &API{Host: func() *config.Host { return host }, Submit: q.Submit, Queue: q.Snapshot,
		Reload: func() error { return errors.New("bad config") }}
	ln, err := ListenSocket(SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ServeSocket(ctx, ln, api.Handler())

	fi, err := os.Stat(SocketPath(dir))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode: %v %v", fi.Mode(), err)
	}

	cl := Client{Path: SocketPath(dir), FollowEvery: 10 * time.Millisecond}
	var out bytes.Buffer
	type res struct {
		o   pipeline.Outcome
		err error
	}
	done := make(chan res, 1)
	go func() {
		o, err := cl.Deploy(context.Background(), DeployRequest{Project: "shop", Trigger: "evil"}, &out)
		done <- res{o, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(q.Snapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	es, err := cl.Queue(context.Background())
	if err != nil || len(es) != 1 || es[0].State != "running" {
		t.Errorf("queue: %+v %v", es, err)
	}
	close(release)
	r := <-done
	if r.err != nil || r.o.ExitCode() != 2 || r.o.DeployID != 7 {
		t.Errorf("outcome %+v err %v", r.o, r.err)
	}
	if got := out.String(); !strings.Contains(got, "==> sync\n") || !strings.Contains(got, "==> result: warning\n") {
		t.Errorf("followed log:\n%s", got)
	}
	if gotTrigger != "manual" {
		t.Errorf("trigger %q: a client may only record manual or ssh", gotTrigger)
	}

	if o, err := cl.Deploy(context.Background(), DeployRequest{Project: "nope"}, &out); err != nil || o.ExitCode() != 3 {
		t.Errorf("unknown project: %+v %v", o, err)
	}
	if err := cl.Reload(context.Background()); err == nil || err.Error() != "bad config" {
		t.Errorf("reload: %v", err)
	}
	if _, err := ListenSocket(SocketPath(dir)); err == nil {
		t.Error("a second daemon could listen on a live socket")
	}
}
