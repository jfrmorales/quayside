package execx

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestExecCapturesAndTees(t *testing.T) {
	var tee bytes.Buffer
	res, err := Exec{}.Run(context.Background(), Cmd{
		Name: "sh", Args: []string{"-c", `echo out; echo err >&2; echo "$FOO"`},
		Env: []string{"FOO=bar"}, Stdout: &tee,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "out\nbar\n" || string(res.Stderr) != "err\n" || tee.String() != "out\nbar\n" {
		t.Fatalf("got %q %q tee %q", res.Stdout, res.Stderr, tee.String())
	}
}

func TestExecNoShellInterpretation(t *testing.T) {
	res, err := Exec{}.Run(context.Background(), Cmd{Name: "echo", Args: []string{"$HOME;", "`id`"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "$HOME; `id`\n" {
		t.Fatalf("got %q", res.Stdout)
	}
}

func TestExecDir(t *testing.T) {
	dir := t.TempDir()
	res, err := Exec{}.Run(context.Background(), Cmd{Name: "pwd", Dir: dir})
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(res.Stdout)), dir) {
		t.Fatalf("got %q err %v", res.Stdout, err)
	}
}

func TestExecExitError(t *testing.T) {
	res, err := Exec{}.Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "echo boom >&2; exit 3"}})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 3 || res.ExitCode != 3 {
		t.Fatalf("err %v res %+v", err, res)
	}
	if StderrOf(err) != "boom\n" || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("stderr %q msg %q", StderrOf(err), err)
	}
}

func TestExecStartFailure(t *testing.T) {
	res, err := Exec{}.Run(context.Background(), Cmd{Name: "definitely-not-a-binary-xyz"})
	if err == nil || res.ExitCode != -1 {
		t.Fatalf("err %v res %+v", err, res)
	}
}

func TestExecContextCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Exec{}.Run(ctx, Cmd{Name: "sleep", Args: []string{"30"}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %s", err, time.Since(start))
	}
}

type recT struct{ errs []string }

func (r *recT) Helper()                   {}
func (r *recT) Errorf(f string, a ...any) { r.errs = append(r.errs, f) }

func TestFake(t *testing.T) {
	rt := &recT{}
	f := NewFake(rt, Step{Argv: []string{"a", "b"}, Stdout: "x"}, Step{Argv: []string{"c"}, ExitCode: 2, Stderr: "bad"})
	if res, err := f.Run(context.Background(), Cmd{Name: "a", Args: []string{"b"}}); err != nil || string(res.Stdout) != "x" {
		t.Fatal(err)
	}
	if _, err := f.Run(context.Background(), Cmd{Name: "c"}); StderrOf(err) != "bad" {
		t.Fatal(err)
	}
	f.AssertDone()
	if len(rt.errs) != 0 {
		t.Fatal(rt.errs)
	}
	// mismatch and unexpected
	f = NewFake(rt, Step{Argv: []string{"a"}})
	if _, err := f.Run(context.Background(), Cmd{Name: "z"}); err == nil {
		t.Fatal("want error")
	}
	if _, err := f.Run(context.Background(), Cmd{Name: "z"}); err == nil {
		t.Fatal("want error")
	}
	if len(rt.errs) != 2 {
		t.Fatalf("errs %v", rt.errs)
	}
}
