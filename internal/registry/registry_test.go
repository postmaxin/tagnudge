package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrreg "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestRemoteDigest(t *testing.T) {
	srv := httptest.NewServer(ggcrreg.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref := host + "/test/app:main"
	tag, err := name.NewTag(ref, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	want, _ := img.Digest()

	r := &Remote{Insecure: map[string]bool{host: true}}
	got, err := r.Digest(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if got != want.String() {
		t.Errorf("digest = %s, want %s", got, want)
	}

	if _, err := r.Digest(context.Background(), host+"/test/app:missing"); err == nil {
		t.Error("missing tag must error")
	}
	if _, err := r.Digest(context.Background(), "::bad"); err == nil {
		t.Error("bad ref must error")
	}
}

func TestRemoteDigestHonorsContextOnHungRegistry(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	host := strings.TrimPrefix(srv.URL, "http://")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	r := &Remote{Insecure: map[string]bool{host: true}}
	if _, err := r.Digest(ctx, host+"/test/app:main"); err == nil {
		t.Fatal("want error")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("hung registry held the call for %v", time.Since(start))
	}
}

func TestMirroredRegistriesAreLookedUpOnTheMirror(t *testing.T) {
	r := &Remote{Mirror: "mirror.example.com", Mirrored: map[string]bool{"docker.io": true, "ghcr.io": true}}
	for in, want := range map[string]string{
		"redis:7":                                  "mirror.example.com/docker.io/library/redis:7",
		"docker.io/redis:7":                        "mirror.example.com/docker.io/library/redis:7",
		"index.docker.io/library/redis:7":          "mirror.example.com/docker.io/library/redis:7",
		"registry-1.docker.io/grafana/loki:3":      "mirror.example.com/docker.io/grafana/loki:3",
		"ghcr.io/team/api:main":                    "mirror.example.com/ghcr.io/team/api:main",
		"mirror.example.com/shop/api:main":         "mirror.example.com/shop/api:main",
		"mirror.example.com/ghcr.io/team/api:main": "mirror.example.com/ghcr.io/team/api:main",
		"public.ecr.aws/x/y:1":                     "public.ecr.aws/x/y:1",
	} {
		got, err := r.target(in)
		if err != nil || got.Name() != want {
			t.Errorf("target(%q) = %q, %v; want %q", in, got.Name(), err, want)
		}
	}
	got, err := (&Remote{Mirrored: map[string]bool{"ghcr.io": true}}).target("ghcr.io/team/api:main")
	if err != nil || got.Name() != "ghcr.io/team/api:main" {
		t.Errorf("no mirror: %q, %v", got.Name(), err)
	}
}

func TestDigestThroughMirror(t *testing.T) {
	srv := httptest.NewServer(ggcrreg.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(host+"/ghcr.io/team/api:main", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	want, _ := img.Digest()

	r := &Remote{Insecure: map[string]bool{host: true}, Mirror: host, Mirrored: map[string]bool{"ghcr.io": true}}
	got, err := r.Digest(context.Background(), "ghcr.io/team/api:main")
	if err != nil || got != want.String() {
		t.Errorf("digest = %q, %v; want %s", got, err, want)
	}
}

// A multi-arch tag resolves to the index digest, not to a platform manifest's.
func TestRemoteDigestOfIndexIsTheIndexDigest(t *testing.T) {
	srv := httptest.NewServer(ggcrreg.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	idx, err := random.Index(256, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	ref := host + "/test/multi:main"
	tag, err := name.NewTag(ref, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}
	want, _ := idx.Digest()

	got, err := (&Remote{Insecure: map[string]bool{host: true}}).Digest(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if got != want.String() {
		t.Errorf("digest = %s, want the index digest %s", got, want)
	}
	m, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	for _, child := range m.Manifests {
		if got == child.Digest.String() {
			t.Errorf("got a platform manifest digest %s", got)
		}
	}
}

// pushIndex tags an index of the given images, plus a BuildKit-style
// attestation manifest that is new every time.
func pushIndex(t *testing.T, ref string, images ...v1.Image) string {
	t.Helper()
	att, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	adds := []mutate.IndexAddendum{{Add: att, Descriptor: v1.Descriptor{
		Platform:    &v1.Platform{OS: "unknown", Architecture: "unknown"},
		Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
	}}}
	for _, img := range images {
		adds = append(adds, mutate.IndexAddendum{Add: img})
	}
	idx := mutate.AppendManifests(empty.Index, adds...)
	tag, err := name.NewTag(ref, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}
	h, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func TestSameContent(t *testing.T) {
	srv := httptest.NewServer(ggcrreg.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	one, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	two, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref := host + "/test/app:main"
	old := pushIndex(t, ref, one)
	attestationsOnly := pushIndex(t, ref, one)
	moved := pushIndex(t, ref, two)
	wider := pushIndex(t, ref, one, two)
	if old == attestationsOnly {
		t.Fatal("test is wrong: the two indexes must have different digests")
	}
	plain, err := one.Digest()
	if err != nil {
		t.Fatal(err)
	}

	r := &Remote{Insecure: map[string]bool{host: true}}
	for _, c := range []struct {
		name, a, b string
		want       bool
	}{
		{"only attestations differ", old, attestationsOnly, true},
		{"platform manifest and its index", plain.String(), old, true},
		{"different image", old, moved, false},
		{"extra platform", old, wider, false},
	} {
		got, err := r.SameContent(context.Background(), ref, c.a, c.b)
		if err != nil || got != c.want {
			t.Errorf("%s: %v, %v; want %v", c.name, got, err, c.want)
		}
	}
	missing := "sha256:" + strings.Repeat("0", 64)
	if _, err := r.SameContent(context.Background(), ref, missing, moved); err == nil {
		t.Error("a manifest that is gone must be an error, not an answer")
	}
}
