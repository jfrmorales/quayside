package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ProjectFileName is the name of the per-project config in the project repo.
const ProjectFileName = ".quayside.yaml"

// DefaultComposeFiles are tried, in order, when compose.files is not set.
var DefaultComposeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}

// Env is the process environment that config handling depends on. It is a
// parameter so that tests do not depend on the user running them.
type Env struct {
	Home     string
	Username string
	UID      int
}

// CurrentEnv returns the Env of the running process.
func CurrentEnv() (Env, error) {
	u, err := user.Current()
	if err != nil {
		return Env{}, fmt.Errorf("determine current user: %w", err)
	}
	uid := os.Getuid()
	home := u.HomeDir
	if h := os.Getenv("HOME"); h != "" {
		home = h
	}
	return Env{Home: home, Username: u.Username, UID: uid}, nil
}

// HostConfigPath resolves the host config location: the flag value wins, then
// the QUAYSIDE_CONFIG environment variable, then ~/.config/quayside/config.yaml.
func HostConfigPath(flag string, env Env, getenv func(string) string) string {
	if flag != "" {
		return expandHome(flag, env.Home)
	}
	if v := getenv("QUAYSIDE_CONFIG"); v != "" {
		return expandHome(v, env.Home)
	}
	return filepath.Join(env.Home, ".config", "quayside", "config.yaml")
}

// DefaultHost returns a Host with every default applied.
func DefaultHost(env Env) Host {
	return Host{
		StateDir:          filepath.Join(env.Home, ".local", "state", "quayside"),
		BuildConcurrency:  1,
		BuildxKeepStorage: DefaultBuildxKeepStorage,
		Prune:             PruneConfig{Images: true, Buildx: true},
		PollInterval:      Duration(5 * time.Minute),
		Forge:             Forge{Type: ForgeForgejo, GateWait: Duration(30 * time.Minute)},
	}
}

// DefaultProjectFile returns a ProjectFile with every default applied except
// compose.files, which depends on what exists on disk.
func DefaultProjectFile() ProjectFile {
	return ProjectFile{
		Compose:  Compose{Dir: "."},
		Health:   Health{Timeout: Duration(3 * time.Minute), StableAfter: Duration(20 * time.Second), MaxRestarts: 2},
		Rollback: Rollback{Keep: 3},
		Hooks:    Hooks{Timeout: Duration(10 * time.Minute)},
	}
}

// decodeStrict decodes data into out, rejecting unknown fields. An empty
// document is not an error. The returned problems cover everything the
// decoder could report; out is filled as far as decoding got.
func decodeStrict(data []byte, out any) Problems {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(out)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	var te *yaml.TypeError
	if errors.As(err, &te) {
		return fromYAMLErrors(te.Errors)
	}
	return Problems{{Message: strings.TrimPrefix(err.Error(), "yaml: ")}}
}

// ParseHost decodes host config data, applies defaults, expands "~" in path
// fields and validates. The returned problems include both decoding and
// validation problems. The Host is always non-nil.
func ParseHost(data []byte, env Env) (*Host, Problems) {
	h := DefaultHost(env)
	ps := decodeStrict(data, &h)
	h.expand(env)
	ps = append(ps, h.Validate(env)...)
	return &h, ps
}

// LoadHost reads and parses the host config file. The error is non-nil only
// when the file cannot be read.
func LoadHost(path string, env Env) (*Host, Problems, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	h, ps := ParseHost(data, env)
	return h, ps, nil
}

// ParseProjectFile decodes a .quayside.yaml, applies defaults and validates it
// against repoRoot. The ProjectFile is always non-nil.
func ParseProjectFile(data []byte, repoRoot string) (*ProjectFile, Problems) {
	p := DefaultProjectFile()
	ps := decodeStrict(data, &p)
	p.applyComposeFileDefault(repoRoot)
	ps = append(ps, p.Validate(repoRoot)...)
	return &p, ps
}

// LoadProjectFile reads <repoRoot>/.quayside.yaml. A missing file means
// defaults; the returned bool reports whether the file existed.
func LoadProjectFile(repoRoot string) (*ProjectFile, bool, Problems, error) {
	data, err := os.ReadFile(filepath.Join(repoRoot, ProjectFileName))
	exists := true
	if errors.Is(err, os.ErrNotExist) {
		data, exists = nil, false
	} else if err != nil {
		return nil, false, nil, err
	}
	p, ps := ParseProjectFile(data, repoRoot)
	return p, exists, ps, nil
}

// applyComposeFileDefault sets compose.files to the default compose file in
// the compose dir, when none was configured. If the dir holds more than one
// compose file (a development docker-compose.yml next to an override or a
// docker-compose.prod.yml, say), it sets nothing and records the candidates:
// the choice is the project's to make, and Validate reports it.
func (p *ProjectFile) applyComposeFileDefault(repoRoot string) {
	if len(p.Compose.Files) > 0 || !filepath.IsLocal(p.Compose.Dir) {
		return
	}
	dir := filepath.Join(repoRoot, p.Compose.Dir)
	found := composeFilesIn(dir)
	switch len(found) {
	case 0:
	case 1:
		p.Compose.Files = found
	default:
		p.composeCandidates = found
	}
}

// composeFilesIn lists the files in dir that look like compose files:
// compose.y[a]ml, docker-compose.y[a]ml and their dotted variants such as
// docker-compose.prod.yml or compose.override.yaml, sorted by name.
func composeFilesIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		ext := filepath.Ext(name)
		if ext != ".yml" && ext != ".yaml" {
			continue
		}
		stem := strings.TrimSuffix(name, ext)
		if stem == "compose" || stem == "docker-compose" ||
			strings.HasPrefix(stem, "compose.") || strings.HasPrefix(stem, "docker-compose.") {
			out = append(out, name)
		}
	}
	return out
}

// expand replaces a leading "~" in every path field and fills in the default
// secret mode.
func (h *Host) expand(env Env) {
	h.StateDir = expandHome(h.StateDir, env.Home)
	h.AgeKeyFile = expandHome(h.AgeKeyFile, env.Home)
	h.Forge.TokenFile = expandHome(h.Forge.TokenFile, env.Home)
	for k, s := range h.SecretSources {
		s.Path = expandHome(s.Path, env.Home)
		h.SecretSources[k] = s
	}
	for k, p := range h.Projects {
		p.Path = expandHome(p.Path, env.Home)
		p.WebhookSecretFile = expandHome(p.WebhookSecretFile, env.Home)
		secrets := make([]Secret, len(p.Secrets))
		copy(secrets, p.Secrets)
		for i := range secrets {
			if secrets[i].Mode == "" {
				secrets[i].Mode = DefaultSecretMode
			}
		}
		p.Secrets = secrets
		h.Projects[k] = p
	}
}

// DefaultBuildxKeepStorage is the build cache cap used when the host config
// does not set buildx_keep_storage.
const DefaultBuildxKeepStorage = "10GB"

// DefaultSecretMode is used when a secret has no mode.
const DefaultSecretMode = "0600"

// expandHome expands "~" and "~/..." (only the current user's home).
func expandHome(p, home string) string {
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:])
	}
	return p
}
