package secrets

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/jfrmorales/quayside/internal/config"
)

// ResolveOptions describes where things live on this host.
type ResolveOptions struct {
	// ComposeDir is the absolute compose directory of the project; Dest is
	// resolved against it.
	ComposeDir string
	// Sources is Host.SecretSources. Each Path is the local checkout.
	Sources map[string]config.SecretSource
}

// Resolve turns a project's secrets into Items with absolute paths. "repo"
// secrets are read from project.Path, named ones from the source's Path.
// Anything that would escape its base directory (File out of the source
// checkout, Dest out of the compose dir) is refused, as defense in depth on
// top of config validation. Symlinks are not resolved.
func Resolve(project config.Project, opts ResolveOptions) ([]Item, error) {
	if !filepath.IsAbs(opts.ComposeDir) {
		return nil, fmt.Errorf("compose dir %q is not absolute", opts.ComposeDir)
	}
	items := make([]Item, 0, len(project.Secrets))
	for i, s := range project.Secrets {
		var base string
		if s.Source == config.SecretSourceRepo {
			base = project.Path
		} else {
			src, ok := opts.Sources[s.Source]
			if !ok {
				return nil, fmt.Errorf("secrets[%d]: unknown secret source %q", i, s.Source)
			}
			base = src.Path
		}
		if !filepath.IsAbs(base) {
			return nil, fmt.Errorf("secrets[%d]: source base %q is not absolute", i, base)
		}
		srcPath, err := within(base, s.File)
		if err != nil {
			return nil, fmt.Errorf("secrets[%d].file: %w", i, err)
		}
		dest, err := within(opts.ComposeDir, s.Dest)
		if err != nil {
			return nil, fmt.Errorf("secrets[%d].dest: %w", i, err)
		}
		if dest == filepath.Clean(opts.ComposeDir) {
			return nil, fmt.Errorf("secrets[%d].dest: must name a file, got %q", i, s.Dest)
		}
		modeStr := s.Mode
		if modeStr == "" {
			modeStr = config.DefaultSecretMode
		}
		m, err := strconv.ParseUint(modeStr, 8, 32)
		if err != nil || m > 0o777 {
			return nil, fmt.Errorf("secrets[%d].mode: invalid octal mode %q", i, s.Mode)
		}
		items = append(items, Item{Source: srcPath, Dest: dest, Mode: os.FileMode(m), Owner: s.Owner})
	}
	return items, nil
}

// within joins rel under base and refuses absolute or escaping paths.
func within(base, rel string) (string, error) {
	if rel == "" || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%q must be a relative path inside %s", rel, base)
	}
	return filepath.Join(base, rel), nil
}
