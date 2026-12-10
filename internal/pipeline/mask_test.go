package pipeline

import (
	"bytes"
	"testing"

	"github.com/jfrmorales/quayside/internal/redact"
)

// A database name or user is often the project name. Masking it would blank
// out every container name in the log.
func TestProjectNameIsNotMasked(t *testing.T) {
	var b bytes.Buffer
	s := &session{project: "shop", out: redact.NewWriter(&b)}
	s.addValues("shop", "Shop", "hunter2-pass")
	s.logf("shop-db Shop hunter2-pass")
	if err := s.out.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, want := b.String(), "shop-db Shop ***\n"; got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if got, want := s.mask("shop hunter2-pass"), "shop ***"; got != want {
		t.Errorf("mask = %q, want %q", got, want)
	}
}
