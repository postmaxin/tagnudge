// Package apitest starts a real API server for tests.
package apitest

import (
	_ "embed"
	"os"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// From helm-controller v1.6.4 (Apache-2.0), config/crd/bases. That is the CRD
// meky has: its flux2 chart 2.19.1 installs it, though the controller image is
// pinned to a newer version.
//
//go:embed testdata/helmreleases-crd.yaml
var helmReleaseCRD []byte

// HelmReleaseCRD returns a fresh copy of Flux's HelmRelease CRD.
func HelmReleaseCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.UnmarshalStrict(helmReleaseCRD, crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

// Start runs an API server with crd until the test ends. Without
// KUBEBUILDER_ASSETS it skips the test, except in CI, where it fails it.
func Start(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) (*envtest.Environment, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("KUBEBUILDER_ASSETS is not set, and CI must not skip the API server tests")
		}
		t.Skip("KUBEBUILDER_ASSETS is not set; see README, Testing")
	}
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Logf("stop envtest: %v", err)
		}
	})
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	return env, cfg
}
