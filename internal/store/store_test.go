package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMigrationsIdempotent(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	id, err := s.StartDeploy(ctx, "p", "aaa", "", "manual", "/x.log")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2 := open(t, dir)
	var v int
	if err := s2.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != 1 {
		t.Fatalf("user_version=%d err=%v", v, err)
	}
	if _, err := s2.GetDeploy(ctx, id); err != nil {
		t.Fatal(err)
	}
	var fk, bt int
	var jm string
	s2.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk)
	s2.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&bt)
	s2.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&jm)
	if fk != 1 || bt != 5000 || jm != "wal" {
		t.Errorf("pragmas fk=%d bt=%d jm=%s", fk, bt, jm)
	}
}

func TestDeployLifecycle(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	id1, _ := s.StartDeploy(ctx, "p", "a1", "", "push", "l1")
	id2, _ := s.StartDeploy(ctx, "p", "a2", "a1", "push", "l2")
	s.StartDeploy(ctx, "q", "b1", "", "push", "l3")
	if err := s.FinishDeploy(ctx, id1, ResultFailed, "build", "boom"); err != nil {
		t.Fatal(err)
	}
	d, _ := s.GetDeploy(ctx, id1)
	if d.Result != ResultFailed || d.FailedStep != "build" || d.Message != "boom" || d.FinishedAt == nil {
		t.Errorf("%+v", d)
	}
	if d.StartedAt.Location().String() != "UTC" {
		t.Errorf("not UTC: %v", d.StartedAt.Location())
	}
	l, _ := s.ListDeploys(ctx, "p", 10)
	if len(l) != 2 || l[0].ID != id2 {
		t.Errorf("list %+v", l)
	}
	if l, _ := s.ListDeploys(ctx, "", 1); len(l) != 1 {
		t.Errorf("limit: %d", len(l))
	}
	lat, _ := s.LatestDeploy(ctx, "p")
	if lat.ID != id2 {
		t.Errorf("latest %d", lat.ID)
	}
	if _, err := s.GetDeploy(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("err %v", err)
	}
	if err := s.FinishDeploy(ctx, 999, ResultFailed, "", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("err %v", err)
	}
	if err := s.FinishDeploy(ctx, id2, "bogus", "", ""); err == nil {
		t.Error("expected check constraint error")
	}
}

func TestAbortStale(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	free, _ := s.StartDeploy(ctx, "free", "a", "", "push", "")
	locked, _ := s.StartDeploy(ctx, "locked", "a", "", "push", "")
	done, _ := s.StartDeploy(ctx, "free", "b", "", "push", "")
	s.FinishDeploy(ctx, done, ResultSucceeded, "", "")
	n, err := s.AbortStale(ctx, func(p string) bool { return p == "locked" })
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if d, _ := s.GetDeploy(ctx, free); d.Result != ResultAborted || d.FinishedAt == nil {
		t.Errorf("%+v", d)
	}
	if d, _ := s.GetDeploy(ctx, locked); d.Result != ResultRunning {
		t.Errorf("%+v", d)
	}
	if d, _ := s.GetDeploy(ctx, done); d.Result != ResultSucceeded {
		t.Errorf("%+v", d)
	}
}

func TestProjectAndHold(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	if _, err := s.GetProject(ctx, "p"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	s.SetCurrent(ctx, "p", "s1", true)
	s.SetCurrent(ctx, "p", "s2", false)
	p, _ := s.GetProject(ctx, "p")
	if p.CurrentSHA != "s2" || p.LastGoodSHA != "s1" || p.Hold {
		t.Errorf("%+v", p)
	}
	s.SetHold(ctx, "p", "s1")
	p, _ = s.GetProject(ctx, "p")
	if !p.Hold || p.HoldSHA != "s1" || p.HoldSince == nil || p.CurrentSHA != "s2" {
		t.Errorf("%+v", p)
	}
	s.ReleaseHold(ctx, "p")
	p, _ = s.GetProject(ctx, "p")
	if p.Hold || p.HoldSHA != "" || p.HoldSince != nil {
		t.Errorf("%+v", p)
	}
	// hold on a project with no row yet
	s.SetHold(ctx, "fresh", "x")
	if p, err := s.GetProject(ctx, "fresh"); err != nil || !p.Hold {
		t.Errorf("%+v %v", p, err)
	}
}

func TestConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// two separate handles simulate two CLI processes
	stores := []*Store{open(t, dir), open(t, dir)}
	const goroutines, per = 8, 40
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*per*3)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			s := stores[g%2]
			proj := fmt.Sprintf("p%d", g%3)
			for i := 0; i < per; i++ {
				id, err := s.StartDeploy(ctx, proj, "sha", "", "push", "")
				if err != nil {
					errs <- err
					continue
				}
				if err := s.SetCurrent(ctx, proj, "sha", i%2 == 0); err != nil {
					errs <- err
				}
				if err := s.FinishDeploy(ctx, id, ResultSucceeded, "", ""); err != nil {
					errs <- err
				}
				if _, err := s.ListDeploys(ctx, proj, 5); err != nil {
					errs <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if strings.Contains(err.Error(), "locked") || strings.Contains(err.Error(), "BUSY") {
			t.Errorf("lock error: %v", err)
		} else {
			t.Errorf("error: %v", err)
		}
	}
	l, _ := stores[0].ListDeploys(ctx, "", 0)
	if len(l) != goroutines*per {
		t.Errorf("rows=%d", len(l))
	}
}

func TestConcurrentOpen(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(context.Background(), dir)
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		}()
	}
	wg.Wait()
}
