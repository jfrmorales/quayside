// Package compose wraps the `docker compose` CLI for one project: parsing its
// resolved configuration, building, starting, and listing the project's
// containers as health snapshots. Compose itself stays the authority on
// semantics, so the host's compose version is what applies.
package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/distribution/reference"

	"github.com/jfrmorales/quayside/internal/execx"
	"github.com/jfrmorales/quayside/internal/health"
	"github.com/jfrmorales/quayside/internal/imageref"
)

// Service is the part of a compose service that quayside looks at.
type Service struct {
	Name          string
	Image         string // the image field; empty when the service only builds
	HasBuild      bool
	PullPolicy    string
	ContainerName string
}

// Model is the resolved compose configuration.
type Model struct {
	Name     string
	Services []Service // sorted by name
}

// BuiltImage is an image that compose builds from a service with `build:`.
type BuiltImage struct {
	Service    string
	Repository string // bare repository, no tag: where ":qs-<sha>" is appended
	Tag        string // the tag compose uses; "latest" when the image has none
}

// Ref returns "repository:tag".
func (b BuiltImage) Ref() string { return b.Repository + ":" + b.Tag }

// BuiltImages returns the images produced by the services that have a build
// section, never those that are only pulled.
func (m *Model) BuiltImages() ([]BuiltImage, error) {
	var out []BuiltImage
	for _, s := range m.Services {
		if !s.HasBuild {
			continue
		}
		ref := imageref.ComposeImage(m.Name, s.Name, s.Image)
		repo, err := imageref.Repository(ref)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", s.Name, err)
		}
		out = append(out, BuiltImage{Service: s.Name, Repository: repo, Tag: tagOf(ref)})
	}
	return out, nil
}

func tagOf(ref string) string {
	if r, err := reference.Parse(ref); err == nil {
		if t, ok := r.(reference.Tagged); ok {
			return t.Tag()
		}
	}
	return "latest"
}

// UpOpts are the options of `compose up -d`.
type UpOpts struct {
	NoBuild       bool // --no-build
	PullNever     bool // --pull never
	RemoveOrphans bool // --remove-orphans
}

// Compose is one compose project.
type Compose interface {
	// Config returns the resolved configuration (`config --format json`).
	Config(ctx context.Context) (*Model, error)
	// Build runs `build`, with `--pull` when pull is set.
	Build(ctx context.Context, pull bool) error
	// Up runs `up -d`. When it fails, the returned error carries the stderr
	// (see execx.StderrOf), which UpWithRecovery reads.
	Up(ctx context.Context, opts UpOpts) error
	// Containers snapshots every container labelled with the project,
	// stopped ones and orphans included.
	Containers(ctx context.Context) ([]health.Container, error)
}

// Project identifies a compose project on disk.
type Project struct {
	Dir   string   // working directory of every command
	Files []string // -f files, relative to Dir or absolute
	Name  string   // -p; empty lets compose derive it
	// Env holds extra KEY=VALUE entries for the compose process.
	Env []string
	// Stdout and Stderr, when set, receive the output of build and up (the
	// deploy log). Config output is never forwarded: it holds resolved
	// values.
	Stdout, Stderr io.Writer
}

// CLI implements Compose with `docker compose`.
type CLI struct {
	Runner execx.Runner
	P      Project

	name string // resolved project name, cached
}

// NewCLI returns a Compose for p that runs docker through r.
func NewCLI(r execx.Runner, p Project) *CLI { return &CLI{Runner: r, P: p, name: p.Name} }

var _ Compose = (*CLI)(nil)

func (c *CLI) args(sub ...string) []string {
	a := []string{"compose"}
	for _, f := range c.P.Files {
		a = append(a, "-f", f)
	}
	if c.P.Name != "" {
		a = append(a, "-p", c.P.Name)
	}
	return append(a, sub...)
}

func (c *CLI) cmd(forward bool, sub ...string) execx.Cmd {
	cmd := execx.Cmd{Name: "docker", Args: c.args(sub...), Dir: c.P.Dir, Env: c.P.Env}
	if forward {
		cmd.Stdout, cmd.Stderr = c.P.Stdout, c.P.Stderr
	} else {
		cmd.Stderr = c.P.Stderr
	}
	return cmd
}

type configJSON struct {
	Name     string                 `json:"name"`
	Services map[string]serviceJSON `json:"services"`
}

type serviceJSON struct {
	Image         string          `json:"image"`
	Build         json.RawMessage `json:"build"`
	PullPolicy    string          `json:"pull_policy"`
	ContainerName string          `json:"container_name"`
}

// Config implements Compose.
func (c *CLI) Config(ctx context.Context) (*Model, error) {
	res, err := c.Runner.Run(ctx, c.cmd(false, "config", "--format", "json"))
	if err != nil {
		return nil, fmt.Errorf("compose config: %w", err)
	}
	m, err := ParseConfig(res.Stdout)
	if err != nil {
		return nil, err
	}
	if m.Name == "" {
		m.Name = c.P.Name
	}
	if m.Name != "" {
		c.name = m.Name
	}
	return m, nil
}

// ParseConfig parses the output of `docker compose config --format json`.
func ParseConfig(data []byte) (*Model, error) {
	var cj configJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return nil, fmt.Errorf("parse compose config: %w", err)
	}
	m := &Model{Name: cj.Name}
	for name, s := range cj.Services {
		b := bytes.TrimSpace(s.Build)
		hasBuild := len(b) > 0 && string(b) != "null" && string(b) != "false" && string(b) != "{}"
		m.Services = append(m.Services, Service{
			Name: name, Image: s.Image, HasBuild: hasBuild,
			PullPolicy: s.PullPolicy, ContainerName: s.ContainerName,
		})
	}
	sort.Slice(m.Services, func(i, j int) bool { return m.Services[i].Name < m.Services[j].Name })
	return m, nil
}

// Build implements Compose.
func (c *CLI) Build(ctx context.Context, pull bool) error {
	sub := []string{"build"}
	if pull {
		sub = append(sub, "--pull")
	}
	if _, err := c.Runner.Run(ctx, c.cmd(true, sub...)); err != nil {
		return fmt.Errorf("compose build: %w", err)
	}
	return nil
}

// Up implements Compose.
func (c *CLI) Up(ctx context.Context, o UpOpts) error {
	sub := []string{"up", "-d"}
	if o.NoBuild {
		sub = append(sub, "--no-build")
	}
	if o.PullNever {
		sub = append(sub, "--pull", "never")
	}
	if o.RemoveOrphans {
		sub = append(sub, "--remove-orphans")
	}
	if _, err := c.Runner.Run(ctx, c.cmd(true, sub...)); err != nil {
		return fmt.Errorf("compose up: %w", err)
	}
	return nil
}

type inspectJSON struct {
	Name         string `json:"Name"`
	RestartCount int    `json:"RestartCount"`
	State        struct {
		Status    string `json:"Status"`
		ExitCode  int    `json:"ExitCode"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
}

// Containers implements Compose.
func (c *CLI) Containers(ctx context.Context) ([]health.Container, error) {
	if c.name == "" {
		if _, err := c.Config(ctx); err != nil {
			return nil, err
		}
		if c.name == "" {
			return nil, fmt.Errorf("cannot determine the compose project name")
		}
	}
	res, err := c.Runner.Run(ctx, execx.Cmd{Name: "docker", Dir: c.P.Dir, Args: []string{
		"ps", "--all", "--no-trunc", "--filter", "label=com.docker.compose.project=" + c.name, "--format", "{{.ID}}",
	}})
	if err != nil {
		return nil, fmt.Errorf("list project containers: %w", err)
	}
	var ids []string
	for _, l := range strings.Split(string(res.Stdout), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			ids = append(ids, l)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	res, err = c.Runner.Run(ctx, execx.Cmd{Name: "docker", Dir: c.P.Dir, Args: append([]string{"container", "inspect"}, ids...)})
	if err != nil {
		return nil, fmt.Errorf("inspect project containers: %w", err)
	}
	return ParseInspect(res.Stdout)
}

// ParseInspect converts `docker inspect` output into health snapshots,
// sorted by name.
func ParseInspect(data []byte) ([]health.Container, error) {
	var raw []inspectJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse docker inspect: %w", err)
	}
	out := make([]health.Container, 0, len(raw))
	for _, r := range raw {
		hc := health.Container{
			Name:         strings.TrimPrefix(r.Name, "/"),
			State:        r.State.Status,
			ExitCode:     r.State.ExitCode,
			RestartCount: r.RestartCount,
		}
		if r.State.Health != nil && r.State.Health.Status != "none" {
			hc.Health = r.State.Health.Status
		}
		if r.State.StartedAt != "" {
			t, err := time.Parse(time.RFC3339Nano, r.State.StartedAt)
			if err != nil {
				return nil, fmt.Errorf("container %s: StartedAt: %w", hc.Name, err)
			}
			if t.Year() > 1 {
				hc.StartedAt = t
			}
		}
		out = append(out, hc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
