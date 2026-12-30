package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// hostRecorder stands in for the network and records where requests would go.
type hostRecorder struct{ hosts []string }

func (h *hostRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	h.hosts = append(h.hosts, req.URL.Host)
	return nil, errors.New("no network in tests")
}

func TestDefaultsContactOnlyTheImagesOwnRegistry(t *testing.T) {
	// An existing config file, or the keychain goes on to look for Podman's.
	conf := t.TempDir()
	if err := os.WriteFile(filepath.Join(conf, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", conf)
	fs := flag.NewFlagSet("tagnudge", flag.ContinueOnError)
	newResolver := resolverFlags(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	r := newResolver()

	saved := remote.DefaultTransport
	t.Cleanup(func() { remote.DefaultTransport = saved })
	for image, host := range map[string]string{
		"redis:7":                       "index.docker.io",
		"ghcr.io/example/app:1":         "ghcr.io",
		"quay.io/example/app:1":         "quay.io",
		"registry.k8s.io/pause:3.10":    "registry.k8s.io",
		"nvcr.io/example/app:1":         "nvcr.io",
		"registry.example.com/app:main": "registry.example.com",
	} {
		rec := &hostRecorder{}
		remote.DefaultTransport = rec
		if _, err := r.Digest(context.Background(), image); err == nil {
			t.Errorf("%s: want the recorder's error", image)
		}
		if len(rec.hosts) == 0 || slices.ContainsFunc(rec.hosts, func(h string) bool { return h != host }) {
			t.Errorf("%s: contacted %v, want only %s", image, rec.hosts, host)
		}
	}
}
