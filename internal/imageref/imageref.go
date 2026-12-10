// Package imageref handles image references the way the rollback logic
// needs them: the bare repository name, and the name compose gives to an
// image it builds.
package imageref

import (
	"fmt"

	"github.com/distribution/reference"
)

// Repository returns the repository part of an image reference exactly as
// written: no tag and no digest, and no normalization (so "nginx" stays
// "nginx", not "docker.io/library/nginx"). A registry port is not mistaken
// for a tag: "registry:5000/foo:1" gives "registry:5000/foo".
func Repository(ref string) (string, error) {
	named, err := reference.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("invalid image reference %q: %w", ref, err)
	}
	n, ok := named.(reference.Named)
	if !ok {
		return "", fmt.Errorf("image reference %q has no repository name", ref)
	}
	return n.Name(), nil
}

// IsDigestPinned reports whether ref carries a digest (name@sha256:...). An
// invalid reference is not pinned.
func IsDigestPinned(ref string) bool {
	r, err := reference.Parse(ref)
	if err != nil {
		return false
	}
	_, ok := r.(reference.Digested)
	return ok
}

// ComposeImage returns the image reference compose uses for a service: the
// service's image field when set, otherwise "<project>-<service>", which is
// compose's default name for an image it builds. The default is not
// normalized to docker.io: compose uses it as is.
func ComposeImage(project, service, image string) string {
	if image != "" {
		return image
	}
	return project + "-" + service
}

// ComposeImageRepository is Repository(ComposeImage(...)): the name to which
// a ":qs-<sha>" tag is appended.
func ComposeImageRepository(project, service, image string) (string, error) {
	return Repository(ComposeImage(project, service, image))
}
