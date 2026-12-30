// Package imageref parses container image references.
package imageref

import (
	"fmt"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

// Ref is a parsed image reference that follows a tag.
type Ref struct {
	// Full is the reference as written in the workload.
	Full string
	// Registry is the registry host, e.g. "registry.example.com".
	Registry string
	// Repository is the registry host plus path, without tag, e.g.
	// "registry.example.com/findster/api". Docker Hub short names are expanded
	// ("busybox" becomes "index.docker.io/library/busybox").
	Repository string
	Tag        string
}

// Parse parses ref. pinned is true when the image is pinned by digest, in
// which case the returned Ref is zero and the image should be skipped.
func Parse(ref string) (r Ref, pinned bool, err error) {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return Ref{}, false, fmt.Errorf("parse image %q: %w", ref, err)
	}
	if _, ok := parsed.(name.Digest); ok {
		return Ref{}, true, nil
	}
	tag, ok := parsed.(name.Tag)
	if !ok {
		return Ref{}, false, fmt.Errorf("image %q is neither a tag nor a digest", ref)
	}
	return Ref{
		Full:       ref,
		Registry:   tag.RegistryStr(),
		Repository: tag.Context().Name(),
		Tag:        tag.TagStr(),
	}, false, nil
}

// Key identifies the thing whose digest is polled: repository plus tag.
func (r Ref) Key() string { return r.Repository + ":" + r.Tag }

// Matches reports whether the image falls under prefix, which is either a
// registry host ("registry.example.com") or a repository path prefix
// ("registry.example.com/findster"). Matching is on whole path segments.
func (r Ref) Matches(prefix string) bool {
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return false
	}
	return r.Repository == prefix || strings.HasPrefix(r.Repository, prefix+"/")
}
