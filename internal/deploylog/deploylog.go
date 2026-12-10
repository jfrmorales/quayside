// Package deploylog writes the per-deploy log file and tees it to stdout.
package deploylog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// Path returns <stateDir>/logs/<project>/<id>.log.
func Path(stateDir, project string, id int64) string {
	return filepath.Join(stateDir, "logs", project, strconv.FormatInt(id, 10)+".log")
}

// Log is the log of one deploy. It implements io.WriteCloser.
type Log struct {
	path string

	mu     sync.Mutex
	file   *os.File
	stdout io.Writer // nil once dropped
}

// Create makes the log file (mode 0600, directories 0700) and returns a Log
// that tees to it and to stdout (which may be nil).
func Create(stateDir, project string, id int64, stdout io.Writer) (*Log, error) {
	p := Path(stateDir, project, id)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &Log{path: p, file: f, stdout: stdout}, nil
}

// Path returns the log file path.
func (l *Log) Path() string { return l.path }

// Write writes to the file first, then to stdout. After the first stdout
// error (typically EPIPE when the terminal or pipe is gone) stdout is dropped
// silently and the file keeps receiving everything. Only file errors are
// returned.
func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, fmt.Errorf("deploylog: write to closed log")
	}
	n, err := l.file.Write(p)
	if err != nil {
		return n, err
	}
	if l.stdout != nil {
		if _, werr := l.stdout.Write(p); werr != nil {
			l.stdout = nil
		}
	}
	return n, nil
}

// StdoutDropped reports whether stdout has been given up.
func (l *Log) StdoutDropped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stdout == nil
}

// Close closes the file.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
