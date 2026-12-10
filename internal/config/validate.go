package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	projectNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	modeRe        = regexp.MustCompile(`^[0-7]{3,4}$`)
	keepStorageRe = regexp.MustCompile(`(?i)^[0-9]+(\.[0-9]+)?([kmgt]i?b?|b)?$`)
)

// Validate checks the host config and returns every problem found. It expects
// "~" to be expanded already, as ParseHost does.
func (h *Host) Validate(env Env) Problems {
	var ps Problems

	pathField(&ps, "state_dir", h.StateDir, true)
	pathField(&ps, "age_key_file", h.AgeKeyFile, false)
	if h.BuildConcurrency < 1 {
		ps.add("build_concurrency", "must be >= 1, got %d", h.BuildConcurrency)
	}
	if !keepStorageRe.MatchString(h.BuildxKeepStorage) {
		ps.add("buildx_keep_storage", "must be a size such as \"10GB\" or \"500mb\", got %q", h.BuildxKeepStorage)
	}
	if h.PollInterval.D() <= 0 {
		ps.add("poll_interval", "must be a positive duration, got %s", h.PollInterval)
	}
	if h.Listen.Addr != "" {
		if _, _, err := net.SplitHostPort(h.Listen.Addr); err != nil {
			ps.add("listen.addr", "must be host:port, got %q", h.Listen.Addr)
		}
	}

	for _, name := range sortedKeys(h.SecretSources) {
		s := h.SecretSources[name]
		loc := "secret_sources." + name
		if name == SecretSourceRepo {
			ps.add(loc, "%q is reserved for the project's own repository", SecretSourceRepo)
		}
		if s.Repo == "" {
			ps.add(loc+".repo", "is required")
		}
		pathField(&ps, loc+".path", s.Path, true)
	}

	for _, name := range sortedKeys(h.Projects) {
		h.validateProject(&ps, name, h.Projects[name], env)
	}
	return ps
}

func (h *Host) validateProject(ps *Problems, name string, p Project, env Env) {
	loc := "projects." + name
	if !projectNameRe.MatchString(name) {
		ps.add(loc, "invalid project name %q (must match %s)", name, projectNameRe)
	}
	if p.Repo == "" {
		ps.add(loc+".repo", "is required")
	}
	pathField(ps, loc+".path", p.Path, true)
	pathField(ps, loc+".webhook_secret_file", p.WebhookSecretFile, false)
	if p.Branch != "" && (strings.HasPrefix(p.Branch, "-") || strings.ContainsAny(p.Branch, " \t\r\n")) {
		ps.add(loc+".branch", "invalid branch name %q", p.Branch)
	}

	for i, s := range p.Secrets {
		sl := fmt.Sprintf("%s.secrets[%d]", loc, i)
		switch {
		case s.Source == "":
			ps.add(sl+".source", "is required (%q or a key of secret_sources)", SecretSourceRepo)
		case s.Source != SecretSourceRepo:
			if _, ok := h.SecretSources[s.Source]; !ok {
				ps.add(sl+".source", "unknown secret source %q (use %q or define it under secret_sources)", s.Source, SecretSourceRepo)
			}
		}
		if s.File == "" {
			ps.add(sl+".file", "is required")
		} else if !filepath.IsLocal(s.File) {
			ps.add(sl+".file", "must be a relative path inside the source, got %q", s.File)
		}
		switch {
		case s.Dest == "":
			ps.add(sl+".dest", "is required")
		case filepath.IsAbs(s.Dest):
			ps.add(sl+".dest", "must be relative to the compose dir, got absolute path %q", s.Dest)
		case !filepath.IsLocal(s.Dest):
			ps.add(sl+".dest", "must not escape the compose dir, got %q", s.Dest)
		case filepath.Clean(s.Dest) == ".":
			ps.add(sl+".dest", "must name a file, got %q", s.Dest)
		}
		if !modeRe.MatchString(s.Mode) {
			ps.add(sl+".mode", "must be an octal string such as \"0600\", got %q", s.Mode)
		}
		if s.Owner != "" {
			validateOwner(ps, sl+".owner", s.Owner, env)
		}
	}
}

// validateOwner enforces that owner is only set when it can be applied: the
// process is root, or the owner is the current user.
func validateOwner(ps *Problems, loc, owner string, env Env) {
	user, group, hasGroup := strings.Cut(owner, ":")
	if user == "" || (hasGroup && group == "") {
		ps.add(loc, "must be \"user\" or \"user:group\", got %q", owner)
		return
	}
	if env.UID == 0 {
		return
	}
	if user != env.Username || hasGroup {
		ps.add(loc, "cannot be applied: %q is not the current user %q and quayside is not running as root", owner, env.Username)
	}
}

// Validate checks a project config. Paths are checked lexically, except
// hooks.legacy_bash, which must also exist as a regular file under repoRoot.
// compose.files must already hold the discovered default when none was
// configured.
func (p *ProjectFile) Validate(repoRoot string) Problems {
	var ps Problems

	switch {
	case filepath.IsAbs(p.Compose.Dir):
		ps.add("compose.dir", "must be relative to the repo, got absolute path %q", p.Compose.Dir)
	case !filepath.IsLocal(p.Compose.Dir):
		ps.add("compose.dir", "must be inside the repo, got %q", p.Compose.Dir)
	}
	dirOK := filepath.IsLocal(p.Compose.Dir)
	if len(p.Compose.Files) == 0 && dirOK && len(p.composeCandidates) > 0 {
		ps.add("compose.files", "not set, and %q holds several compose files (%s): list the ones to deploy", p.Compose.Dir, strings.Join(p.composeCandidates, ", "))
	} else if len(p.Compose.Files) == 0 && dirOK {
		ps.add("compose.files", "no compose file found in %q (looked for %s)", p.Compose.Dir, strings.Join(DefaultComposeFiles, ", "))
	}
	for i, f := range p.Compose.Files {
		loc := fmt.Sprintf("compose.files[%d]", i)
		switch {
		case f == "":
			ps.add(loc, "must not be empty")
		case filepath.IsAbs(f):
			ps.add(loc, "must be relative to compose.dir, got absolute path %q", f)
		case dirOK && !filepath.IsLocal(filepath.Join(p.Compose.Dir, f)):
			ps.add(loc, "must stay inside the repo, got %q", f)
		}
	}

	if p.Health.Timeout.D() <= 0 {
		ps.add("health.timeout", "must be a positive duration, got %s", p.Health.Timeout)
	}
	if p.Health.StableAfter.D() <= 0 {
		ps.add("health.stable_after", "must be a positive duration, got %s", p.Health.StableAfter)
	}
	if p.Health.MaxRestarts < 1 {
		ps.add("health.max_restarts", "must be >= 1, got %d", p.Health.MaxRestarts)
	}
	if p.Rollback.Keep < 1 {
		ps.add("rollback.keep", "must be >= 1, got %d", p.Rollback.Keep)
	}
	if p.Hooks.Timeout.D() <= 0 {
		ps.add("hooks.timeout", "must be a positive duration, got %s", p.Hooks.Timeout)
	}
	if l := p.Hooks.LegacyBash; l != "" {
		switch {
		case filepath.IsAbs(l):
			ps.add("hooks.legacy_bash", "must be relative to the repo, got absolute path %q", l)
		case !filepath.IsLocal(l):
			ps.add("hooks.legacy_bash", "must be inside the repo, got %q", l)
		default:
			if st, err := os.Stat(filepath.Join(repoRoot, l)); err != nil {
				ps.add("hooks.legacy_bash", "file %q not found in the repo", l)
			} else if !st.Mode().IsRegular() {
				ps.add("hooks.legacy_bash", "%q is not a regular file", l)
			}
		}
	}
	return ps
}

// pathField checks that a path is absolute after expansion.
func pathField(ps *Problems, loc, v string, required bool) {
	switch {
	case v == "":
		if required {
			ps.add(loc, "is required")
		}
	case !filepath.IsAbs(v):
		ps.add(loc, "must be an absolute path (or start with ~/), got %q", v)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
