// Package docker wraps the parts of the docker CLI that quayside uses
// outside of compose: tagging, image inventory, and removal. It shells out
// through execx and never goes through a shell.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jfrmorales/quayside/internal/execx"
)

// Image is one local image.
type Image struct {
	ID          string // full image ID, "sha256:..."
	RepoTags    []string
	RepoDigests []string
	Size        int64
	// LastTagTime is when the image was last tagged on this host. The zero
	// value means it was never tagged (docker reports an empty or "0001-..."
	// time).
	LastTagTime time.Time
}

// Engine is the docker daemon as quayside needs it.
type Engine interface {
	// Tag points dst at src (`docker tag`).
	Tag(ctx context.Context, src, dst string) error
	// ImageExists reports whether the image reference or ID exists locally.
	ImageExists(ctx context.Context, ref string) (bool, error)
	// ListImages returns every local image, one entry per image ID.
	ListImages(ctx context.Context) ([]Image, error)
	// ContainersUsingImages returns the IDs of the images used by any
	// container, stopped ones included.
	ContainersUsingImages(ctx context.Context) (map[string]struct{}, error)
	// RemoveImage removes an image by ID, forcing past extra tags. The caller
	// is responsible for checking that no container uses it.
	RemoveImage(ctx context.Context, id string) error
	// RemoveTag removes one tag (`docker image rm <repo:tag>`, never forced).
	// When other tags point at the image it only untags; when it was the last
	// tag and the image is in use, docker refuses and an error is returned.
	RemoveTag(ctx context.Context, ref string) error
	// Builders returns the names of every buildx builder.
	Builders(ctx context.Context) ([]string, error)
	// BuildxPrune prunes the build cache of one builder down to keepStorage
	// (for example "10GB").
	BuildxPrune(ctx context.Context, builder, keepStorage string) error
	// ContainerState returns the docker state ("running", "exited", ...) of a
	// container given by name or ID; found is false when it does not exist.
	ContainerState(ctx context.Context, ref string) (state string, found bool, err error)
	// RemoveContainer removes a container (never forced: a running container
	// is not removed).
	RemoveContainer(ctx context.Context, ref string) error
}

// CLI implements Engine with the docker command line.
type CLI struct {
	Runner execx.Runner
	// Log, when set, receives the output of the commands that change state
	// (tag, rmi, prune, rm).
	Log io.Writer
}

// NewCLI returns an Engine that runs docker through r.
func NewCLI(r execx.Runner) *CLI { return &CLI{Runner: r} }

var _ Engine = (*CLI)(nil)

const inspectChunk = 100

func (c *CLI) run(ctx context.Context, quiet bool, args ...string) (execx.Result, error) {
	cmd := execx.Cmd{Name: "docker", Args: args}
	if !quiet && c.Log != nil {
		cmd.Stdout, cmd.Stderr = c.Log, c.Log
	}
	return c.Runner.Run(ctx, cmd)
}

// Tag implements Engine.
func (c *CLI) Tag(ctx context.Context, src, dst string) error {
	_, err := c.run(ctx, false, "tag", src, dst)
	return err
}

// ImageExists implements Engine.
func (c *CLI) ImageExists(ctx context.Context, ref string) (bool, error) {
	_, err := c.run(ctx, true, "image", "inspect", "--format", "{{.Id}}", ref)
	if err == nil {
		return true, nil
	}
	if isNotFound(err) {
		return false, nil
	}
	return false, err
}

func isNotFound(err error) bool {
	var ee *execx.ExitError
	return errors.As(err, &ee) && strings.Contains(strings.ToLower(ee.Stderr), "no such")
}

type imageInspect struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
	Size        int64    `json:"Size"`
	Metadata    struct {
		LastTagTime string `json:"LastTagTime"`
	} `json:"Metadata"`
}

// ListImages implements Engine.
func (c *CLI) ListImages(ctx context.Context) ([]Image, error) {
	res, err := c.run(ctx, true, "image", "ls", "--all", "--no-trunc", "--format", "{{.ID}}")
	if err != nil {
		return nil, err
	}
	ids := uniqueLines(res.Stdout)
	var out []Image
	for i := 0; i < len(ids); i += inspectChunk {
		chunk := ids[i:min(i+inspectChunk, len(ids))]
		imgs, err := c.inspectImages(ctx, chunk)
		if err != nil {
			// One unreadable image (for example a pruned platform under the
			// containerd store) must not hide all the others.
			if len(chunk) == 1 || !isNotFound(err) {
				if isNotFound(err) {
					continue
				}
				return nil, err
			}
			for _, id := range chunk {
				one, err := c.inspectImages(ctx, []string{id})
				if err != nil {
					if isNotFound(err) {
						continue
					}
					return nil, err
				}
				out = append(out, one...)
			}
			continue
		}
		out = append(out, imgs...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *CLI) inspectImages(ctx context.Context, ids []string) ([]Image, error) {
	args := append([]string{"image", "inspect"}, ids...)
	res, err := c.run(ctx, true, args...)
	if err != nil {
		return nil, err
	}
	var raw []imageInspect
	if err := json.Unmarshal(res.Stdout, &raw); err != nil {
		return nil, fmt.Errorf("parse docker image inspect: %w", err)
	}
	out := make([]Image, 0, len(raw))
	for _, r := range raw {
		t, err := parseTime(r.Metadata.LastTagTime)
		if err != nil {
			return nil, fmt.Errorf("image %s: LastTagTime: %w", r.ID, err)
		}
		out = append(out, Image{ID: r.ID, RepoTags: r.RepoTags, RepoDigests: r.RepoDigests, Size: r.Size, LastTagTime: t})
	}
	return out, nil
}

// parseTime parses docker's RFC 3339 timestamps. Empty and the Go zero date
// give the zero time.
func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	if t.Year() <= 1 {
		return time.Time{}, nil
	}
	return t, nil
}

// ContainersUsingImages implements Engine.
func (c *CLI) ContainersUsingImages(ctx context.Context) (map[string]struct{}, error) {
	res, err := c.run(ctx, true, "ps", "--all", "--no-trunc", "--format", "{{.ID}}")
	if err != nil {
		return nil, err
	}
	ids := uniqueLines(res.Stdout)
	set := map[string]struct{}{}
	for i := 0; i < len(ids); i += inspectChunk {
		args := append([]string{"container", "inspect", "--format", "{{.Image}}"}, ids[i:min(i+inspectChunk, len(ids))]...)
		r, err := c.run(ctx, true, args...)
		if err != nil {
			return nil, err
		}
		for _, l := range uniqueLines(r.Stdout) {
			set[l] = struct{}{}
		}
	}
	return set, nil
}

// RemoveImage implements Engine.
func (c *CLI) RemoveImage(ctx context.Context, id string) error {
	_, err := c.run(ctx, false, "image", "rm", "--force", id)
	return err
}

// RemoveTag implements Engine.
func (c *CLI) RemoveTag(ctx context.Context, ref string) error {
	_, err := c.run(ctx, false, "image", "rm", ref)
	return err
}

// Builders implements Engine.
func (c *CLI) Builders(ctx context.Context) ([]string, error) {
	res, err := c.run(ctx, true, "buildx", "ls", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parseBuilders(res.Stdout)
}

// parseBuilders accepts what `buildx ls --format json` has emitted over time:
// one JSON object per line, a single array, or concatenated values.
func parseBuilders(data []byte) ([]string, error) {
	type builder struct {
		Name string `json:"Name"`
	}
	var names []string
	seen := map[string]bool{}
	add := func(b builder) {
		if b.Name != "" && !seen[b.Name] {
			seen[b.Name] = true
			names = append(names, b.Name)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("parse docker buildx ls: %w", err)
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' {
			var arr []builder
			if err := json.Unmarshal(trimmed, &arr); err != nil {
				return nil, fmt.Errorf("parse docker buildx ls: %w", err)
			}
			for _, b := range arr {
				add(b)
			}
			continue
		}
		var b builder
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, fmt.Errorf("parse docker buildx ls: %w", err)
		}
		add(b)
	}
	return names, nil
}

// BuildxPrune implements Engine.
func (c *CLI) BuildxPrune(ctx context.Context, builder, keepStorage string) error {
	if builder == "" || keepStorage == "" {
		return errors.New("buildx prune needs a builder and a keep-storage cap")
	}
	_, err := c.run(ctx, false, "buildx", "prune", "--builder", builder, "--keep-storage", keepStorage, "--force")
	return err
}

// ContainerState implements Engine.
func (c *CLI) ContainerState(ctx context.Context, ref string) (string, bool, error) {
	res, err := c.run(ctx, true, "container", "inspect", "--format", "{{.State.Status}}", ref)
	if err != nil {
		if isNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSpace(string(res.Stdout)), true, nil
}

// RemoveContainer implements Engine.
func (c *CLI) RemoveContainer(ctx context.Context, ref string) error {
	_, err := c.run(ctx, false, "container", "rm", ref)
	return err
}

func uniqueLines(b []byte) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out
}
