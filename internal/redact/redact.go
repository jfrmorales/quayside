// Package redact masks registered secret values in streamed output.
package redact

import (
	"io"
	"sort"
	"sync"
)

// Mask replaces every secret occurrence in the output.
const Mask = "***"

// Writer wraps an io.Writer and replaces registered secret values with Mask.
//
// Output is delayed by up to (longest secret - 1) bytes so that a secret split
// across two Write calls is still masked. Call Flush or Close when the stream
// ends; both emit everything that is pending. Flushing mid-stream gives up the
// protection for a secret that straddles the flush point.
//
// A Writer is safe for concurrent use.
type Writer struct {
	mu      sync.Mutex
	w       io.Writer
	secrets [][]byte // longest first
	pending []byte
}

// NewWriter returns a Writer that masks the given secrets before writing to w.
func NewWriter(w io.Writer, secrets ...string) *Writer {
	rw := &Writer{w: w}
	rw.Add(secrets...)
	return rw
}

// Add registers more secret values. Empty values are ignored. It may be
// called at any time, including while writes are in flight.
func (r *Writer) Add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if v == "" {
			continue
		}
		dup := false
		for _, s := range r.secrets {
			if string(s) == v {
				dup = true
				break
			}
		}
		if !dup {
			r.secrets = append(r.secrets, []byte(v))
		}
	}
	sort.SliceStable(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

// Write masks p and forwards what is safe to emit. It reports len(p) on
// success even when part of the data is still held back.
func (r *Writer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = append(r.pending, p...)
	if err := r.drain(false); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush emits everything pending, masking complete secrets.
func (r *Writer) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drain(true)
}

// Close flushes. It does not close the underlying writer.
func (r *Writer) Close() error { return r.Flush() }

func (r *Writer) drain(final bool) error {
	if len(r.pending) == 0 {
		return nil
	}
	limit := len(r.pending)
	if !final && len(r.secrets) > 0 {
		limit -= len(r.secrets[0]) - 1
	}
	if len(r.secrets) == 0 {
		limit = len(r.pending)
	}
	if limit <= 0 {
		return nil
	}
	out := make([]byte, 0, limit)
	i := 0
	for i < limit {
		if n := r.matchAt(r.pending[i:]); n > 0 {
			out = append(out, Mask...)
			i += n
			continue
		}
		out = append(out, r.pending[i])
		i++
	}
	r.pending = append(r.pending[:0], r.pending[i:]...)
	_, err := r.w.Write(out)
	return err
}

// matchAt returns the length of the longest secret that prefixes b, or 0.
func (r *Writer) matchAt(b []byte) int {
	for _, s := range r.secrets {
		if len(b) >= len(s) && string(b[:len(s)]) == string(s) {
			return len(s)
		}
	}
	return 0
}
