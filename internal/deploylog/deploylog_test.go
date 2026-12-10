package deploylog

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateModes(t *testing.T) {
	dir := t.TempDir()
	l, err := Create(dir, "proj", 7, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if l.Path() != filepath.Join(dir, "logs", "proj", "7.log") {
		t.Error(l.Path())
	}
	fi, _ := os.Stat(l.Path())
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v", fi.Mode().Perm())
	}
	di, _ := os.Stat(filepath.Dir(l.Path()))
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", di.Mode().Perm())
	}
}

func TestTee(t *testing.T) {
	var out bytes.Buffer
	l, _ := Create(t.TempDir(), "p", 1, &out)
	l.Write([]byte("hello\n"))
	l.Close()
	b, _ := os.ReadFile(l.Path())
	if string(b) != "hello\n" || out.String() != "hello\n" {
		t.Errorf("file=%q out=%q", b, out.String())
	}
	if _, err := l.Write([]byte("x")); err == nil {
		t.Error("write after close should fail")
	}
}

func TestBrokenStdoutPipe(t *testing.T) {
	IgnoreHangup()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close() // reader gone: writes to w get EPIPE
	defer w.Close()
	l, _ := Create(t.TempDir(), "p", 1, w)
	var want strings.Builder
	for i := 0; i < 5; i++ {
		line := strings.Repeat("x", 100) + "\n"
		want.WriteString(line)
		if n, err := l.Write([]byte(line)); err != nil || n != len(line) {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	l.Close()
	if !l.StdoutDropped() {
		t.Error("stdout should be dropped")
	}
	b, _ := os.ReadFile(l.Path())
	if string(b) != want.String() {
		t.Errorf("file has %d bytes, want %d", len(b), want.Len())
	}
}
