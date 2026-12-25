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
	ref := host + "/test/app:meky"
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
	if _, err := r.Digest(ctx, host+"/test/app:meky"); err == nil {
		t.Fatal("want error")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("hung registry held the call for %v", time.Since(start))
	}
}

func TestMirroredRegistriesAreLookedUpOnTheMirror(t *testing.T) {
	r := &Remote{Mirror: "oci.example.com", Mirrored: map[string]bool{"docker.io": true, "ghcr.io": true}}
	for in, want := range map[string]string{
		"redis:7":                               "oci.example.com/docker.io/library/redis:7",
		"docker.io/redis:7":                     "oci.example.com/docker.io/library/redis:7",
		"index.docker.io/library/redis:7":       "oci.example.com/docker.io/library/redis:7",
		"registry-1.docker.io/grafana/loki:3":   "oci.example.com/docker.io/grafana/loki:3",
		"ghcr.io/team/api:meky":                 "oci.example.com/ghcr.io/team/api:meky",
		"oci.example.com/findster/api:meky":     "oci.example.com/findster/api:meky",
		"oci.example.com/ghcr.io/team/api:meky": "oci.example.com/ghcr.io/team/api:meky",
		"public.ecr.aws/x/y:1":                  "public.ecr.aws/x/y:1",
	} {
		got, err := r.target(in)
		if err != nil || got.Name() != want {
			t.Errorf("target(%q) = %q, %v; want %q", in, got.Name(), err, want)
		}
	}
	got, err := (&Remote{Mirrored: map[string]bool{"ghcr.io": true}}).target("ghcr.io/team/api:meky")
	if err != nil || got.Name() != "ghcr.io/team/api:meky" {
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
	tag, err := name.NewTag(host+"/ghcr.io/team/api:meky", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	want, _ := img.Digest()

	r := &Remote{Insecure: map[string]bool{host: true}, Mirror: host, Mirrored: map[string]bool{"ghcr.io": true}}
	got, err := r.Digest(context.Background(), "ghcr.io/team/api:meky")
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
	ref := host + "/test/multi:meky"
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
