package docker

import (
	"context"
	"fmt"
	"sort"
)

// Fake is an in-memory Engine for tests of code built on the interface.
// Populate Images, Containers (name -> state) and Used (image IDs used by
// containers); every mutation is recorded in Calls.
type Fake struct {
	Images     []Image
	Used       map[string]struct{}
	Containers map[string]string // name or ID -> docker state
	BuilderSet []string

	// Errors injected per operation name: "tag", "rmi", "prune", "rm", ...
	Errs map[string]error

	Calls []string
}

var _ Engine = (*Fake)(nil)

func (f *Fake) rec(op string, args ...any) error {
	f.Calls = append(f.Calls, op+" "+fmt.Sprint(args...))
	return f.Errs[op]
}

// Tag implements Engine. It adds dst to the RepoTags of the image that has
// src as a tag or ID.
func (f *Fake) Tag(_ context.Context, src, dst string) error {
	if err := f.rec("tag", src, " ", dst); err != nil {
		return err
	}
	for i := range f.Images {
		if f.Images[i].ID == src || contains(f.Images[i].RepoTags, src) {
			if !contains(f.Images[i].RepoTags, dst) {
				f.Images[i].RepoTags = append(f.Images[i].RepoTags, dst)
			}
			return nil
		}
	}
	return fmt.Errorf("No such image: %s", src)
}

// ImageExists implements Engine.
func (f *Fake) ImageExists(_ context.Context, ref string) (bool, error) {
	for _, img := range f.Images {
		if img.ID == ref || contains(img.RepoTags, ref) {
			return true, nil
		}
	}
	return false, nil
}

// ListImages implements Engine.
func (f *Fake) ListImages(context.Context) ([]Image, error) {
	out := append([]Image(nil), f.Images...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, f.Errs["list"]
}

// ContainersUsingImages implements Engine.
func (f *Fake) ContainersUsingImages(context.Context) (map[string]struct{}, error) {
	return f.Used, f.Errs["used"]
}

// RemoveImage implements Engine.
func (f *Fake) RemoveImage(_ context.Context, id string) error {
	if err := f.rec("rmi", id); err != nil {
		return err
	}
	for i := range f.Images {
		if f.Images[i].ID == id {
			f.Images = append(f.Images[:i], f.Images[i+1:]...)
			break
		}
	}
	return nil
}

// RemoveTag implements Engine. It drops ref from the RepoTags of its image;
// the image itself stays.
func (f *Fake) RemoveTag(_ context.Context, ref string) error {
	if err := f.rec("untag", ref); err != nil {
		return err
	}
	for i := range f.Images {
		for j, t := range f.Images[i].RepoTags {
			if t == ref {
				f.Images[i].RepoTags = append(f.Images[i].RepoTags[:j:j], f.Images[i].RepoTags[j+1:]...)
				return nil
			}
		}
	}
	return fmt.Errorf("No such image: %s", ref)
}

// Builders implements Engine.
func (f *Fake) Builders(context.Context) ([]string, error) { return f.BuilderSet, f.Errs["builders"] }

// BuildxPrune implements Engine.
func (f *Fake) BuildxPrune(_ context.Context, builder, keep string) error {
	return f.rec("prune", builder, " ", keep)
}

// ContainerState implements Engine.
func (f *Fake) ContainerState(_ context.Context, ref string) (string, bool, error) {
	s, ok := f.Containers[ref]
	return s, ok, f.Errs["state"]
}

// RemoveContainer implements Engine. Like docker, it refuses to remove a
// running container.
func (f *Fake) RemoveContainer(_ context.Context, ref string) error {
	if err := f.rec("rm", ref); err != nil {
		return err
	}
	if s, ok := f.Containers[ref]; ok && s == "running" {
		return fmt.Errorf("cannot remove container %q: container is running", ref)
	}
	delete(f.Containers, ref)
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
