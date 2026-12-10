package compose

import (
	"context"
	"fmt"

	"github.com/jfrmorales/quayside/internal/health"
)

// Fake is an in-memory Compose for tests of code built on the interface. Set
// the fields before use. UpErrs are returned by successive Up calls (nil entry
// or exhausted = success).
type Fake struct {
	Model        *Model
	ConfigErr    error
	BuildErr     error
	UpErrs       []error
	ContainersFn func() ([]health.Container, error)

	Calls []string // "config", "build", "build --pull", "up ...", "containers"
	Ups   []UpOpts
}

var _ Compose = (*Fake)(nil)

// Config implements Compose.
func (f *Fake) Config(context.Context) (*Model, error) {
	f.Calls = append(f.Calls, "config")
	return f.Model, f.ConfigErr
}

// Build implements Compose.
func (f *Fake) Build(_ context.Context, pull bool) error {
	if pull {
		f.Calls = append(f.Calls, "build --pull")
	} else {
		f.Calls = append(f.Calls, "build")
	}
	return f.BuildErr
}

// Up implements Compose.
func (f *Fake) Up(_ context.Context, o UpOpts) error {
	f.Calls = append(f.Calls, fmt.Sprintf("up %+v", o))
	f.Ups = append(f.Ups, o)
	if len(f.UpErrs) == 0 {
		return nil
	}
	err := f.UpErrs[0]
	f.UpErrs = f.UpErrs[1:]
	return err
}

// Containers implements Compose.
func (f *Fake) Containers(context.Context) ([]health.Container, error) {
	f.Calls = append(f.Calls, "containers")
	if f.ContainersFn == nil {
		return nil, nil
	}
	return f.ContainersFn()
}
