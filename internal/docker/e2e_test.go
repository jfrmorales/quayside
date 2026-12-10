//go:build e2e

package docker

import (
	"testing"

	"github.com/jfrmorales/quayside/internal/execx"
)

// Read-only checks against the real docker daemon.
func TestE2EInventory(t *testing.T) {
	e := NewCLI(execx.Exec{})
	imgs, err := e.ListImages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	used, err := e.ContainersUsingImages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.Builders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d images, %d used, builders %v", len(imgs), len(used), b)
	for _, img := range imgs {
		if img.ID == "" {
			t.Fatalf("image without ID: %+v", img)
		}
	}
}
