// Package registry resolves image tags to manifest digests.
package registry

import (
	"context"
	"fmt"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Resolver returns the digest a tag currently points at.
type Resolver interface {
	// Digest returns the digest of ref ("repo:tag"). It is the manifest
	// digest as served, which for a multi-arch tag is the index digest.
	Digest(ctx context.Context, ref string) (string, error)
}

// Remote resolves digests with a manifest HEAD request.
type Remote struct {
	// Insecure registry hosts are contacted over plain HTTP.
	Insecure map[string]bool
	Keychain authn.Keychain
}

// Digest implements Resolver.
func (r *Remote) Digest(ctx context.Context, ref string) (string, error) {
	tag, err := name.NewTag(ref)
	if err != nil {
		return "", fmt.Errorf("parse %q: %w", ref, err)
	}
	if r.Insecure[tag.RegistryStr()] {
		if tag, err = name.NewTag(ref, name.Insecure); err != nil {
			return "", fmt.Errorf("parse %q: %w", ref, err)
		}
	}
	kc := r.Keychain
	if kc == nil {
		kc = authn.DefaultKeychain
	}
	desc, err := remote.Head(tag, remote.WithContext(ctx), remote.WithAuthFromKeychain(kc))
	if err != nil {
		return "", fmt.Errorf("head %s: %w", ref, err)
	}
	return desc.Digest.String(), nil
}
