// Package registry resolves image tags to manifest digests.
package registry

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Resolver returns the digest a tag currently points at.
type Resolver interface {
	// Digest returns the digest of ref ("repo:tag"). It is the manifest
	// digest as served, which for a multi-arch tag is the index digest.
	Digest(ctx context.Context, ref string) (string, error)
}

// Comparer tells whether two manifests of a repository hold the same images.
type Comparer interface {
	// SameContent reports whether digests a and b of ref's repository contain
	// exactly the same set of image configs. Attestation manifests are ignored,
	// so two indexes that differ only in provenance are the same.
	SameContent(ctx context.Context, ref, a, b string) (bool, error)
}

// Remote resolves digests with a manifest HEAD request.
type Remote struct {
	// Insecure registry hosts are contacted over plain HTTP.
	Insecure map[string]bool
	Keychain authn.Keychain
	// Mirror is a registry that serves other registries' repositories as
	// <Mirror>/<upstream-host>/<path> (zot's on-demand sync). Empty means no
	// mirror.
	Mirror string
	// Mirrored names the upstream hosts served by Mirror ("docker.io",
	// "ghcr.io"). Their tags are looked up on the mirror only: there is no
	// fallback to the upstream, which may hold a digest the mirror does not
	// serve yet.
	Mirrored map[string]bool
}

// dockerHub is the name the mirror uses for every alias of Docker Hub.
const dockerHub = "docker.io"

// target parses ref and returns the tag to ask for, moved to the mirror if the
// ref's registry is mirrored. Insecure applies to the host actually contacted.
func (r *Remote) target(ref string) (name.Tag, error) {
	tag, err := name.NewTag(ref)
	if err != nil {
		return name.Tag{}, fmt.Errorf("parse %q: %w", ref, err)
	}
	host, repo := tag.RegistryStr(), tag.RepositoryStr()
	if host == name.DefaultRegistry || host == "registry-1.docker.io" {
		host = dockerHub
	}
	if host == dockerHub && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	if r.Mirror != "" && r.Mirrored[host] && tag.RegistryStr() != r.Mirror {
		ref = r.Mirror + "/" + host + "/" + repo + ":" + tag.TagStr()
		if tag, err = name.NewTag(ref); err != nil {
			return name.Tag{}, fmt.Errorf("parse mirror ref %q: %w", ref, err)
		}
	}
	if r.Insecure[tag.RegistryStr()] {
		if tag, err = name.NewTag(ref, name.Insecure); err != nil {
			return name.Tag{}, fmt.Errorf("parse %q: %w", ref, err)
		}
	}
	return tag, nil
}

func (r *Remote) options(ctx context.Context) []remote.Option {
	kc := r.Keychain
	if kc == nil {
		kc = authn.DefaultKeychain
	}
	return []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(kc)}
}

// Digest implements Resolver.
func (r *Remote) Digest(ctx context.Context, ref string) (string, error) {
	tag, err := r.target(ref)
	if err != nil {
		return "", err
	}
	desc, err := remote.Head(tag, r.options(ctx)...)
	if err != nil {
		return "", fmt.Errorf("head %s: %w", tag, err)
	}
	return desc.Digest.String(), nil
}

// SameContent implements Comparer.
func (r *Remote) SameContent(ctx context.Context, ref, a, b string) (bool, error) {
	tag, err := r.target(ref)
	if err != nil {
		return false, err
	}
	ca, err := r.configs(ctx, tag.Context().Digest(a))
	if err != nil {
		return false, err
	}
	cb, err := r.configs(ctx, tag.Context().Digest(b))
	if err != nil {
		return false, err
	}
	return slices.Equal(ca, cb), nil
}

// configs returns the sorted config digests of the images at d: one for an
// image manifest, one per platform for an index.
func (r *Remote) configs(ctx context.Context, d name.Digest) ([]string, error) {
	desc, err := remote.Get(d, r.options(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", d, err)
	}
	var images []v1.Image
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return nil, fmt.Errorf("index %s: %w", d, err)
		}
		m, err := idx.IndexManifest()
		if err != nil {
			return nil, fmt.Errorf("index %s: %w", d, err)
		}
		for _, child := range m.Manifests {
			// BuildKit attestations: not runnable, and new on every push.
			if child.Annotations["vnd.docker.reference.type"] == "attestation-manifest" ||
				(child.Platform != nil && child.Platform.OS == "unknown") {
				continue
			}
			if !child.MediaType.IsImage() {
				return nil, fmt.Errorf("index %s: unsupported child %s", d, child.MediaType)
			}
			img, err := idx.Image(child.Digest)
			if err != nil {
				return nil, fmt.Errorf("image %s in %s: %w", child.Digest, d, err)
			}
			images = append(images, img)
		}
	} else {
		if !desc.MediaType.IsImage() {
			return nil, fmt.Errorf("%s: unsupported manifest %s", d, desc.MediaType)
		}
		img, err := desc.Image()
		if err != nil {
			return nil, fmt.Errorf("image %s: %w", d, err)
		}
		images = append(images, img)
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("%s: no images", d)
	}
	out := make([]string, 0, len(images))
	for _, img := range images {
		h, err := img.ConfigName()
		if err != nil {
			return nil, fmt.Errorf("config of %s: %w", d, err)
		}
		out = append(out, h.String())
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
