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
