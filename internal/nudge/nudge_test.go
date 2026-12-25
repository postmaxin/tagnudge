package nudge

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/policy"
)

func hr(ns, name string, ann map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": name, "namespace": ns},
	}}
	u.SetAnnotations(ann)
	return u
}

func newClient(objs ...runtime.Object) (*Client, *dynfake.FakeDynamicClient) {
	scheme := runtime.NewScheme()
	fc := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{HelmReleaseGVR: "HelmReleaseList"}, objs...)
	return &Client{Dynamic: fc}, fc
}

func TestReleases(t *testing.T) {
	c, _ := newClient(hr("flux-system", "a", map[string]string{policy.EnabledAnnotation: "true"}), hr("x", "b", nil))
	got, err := c.Releases(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("err=%v got=%v", err, got)
	}
	n := 0
	for _, r := range got {
		if r.Enabled() {
			n++
		}
	}
	if n != 1 {
		t.Errorf("enabled = %d", n)
	}
}

var plan = policy.Plan{
	Release: inventory.ReleaseRef{Namespace: "flux-system", Name: "findster"},
	Workloads: []policy.WorkloadNudge{
		{Kind: "Deployment", Name: "api", Digests: "abc123"},
		{Kind: "StatefulSet", Name: "db", Digests: "def456"},
	},
}

func TestApplySendsServerSideApplyWithoutForce(t *testing.T) {
	c, fc := newClient(hr("flux-system", "findster", nil))
	var got k8stesting.PatchAction
	fc.PrependReactor("patch", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		got = a.(k8stesting.PatchAction)
		return true, hr("flux-system", "findster", nil), nil
	})
	if _, err := c.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if got.GetPatchType() != types.ApplyPatchType || got.GetNamespace() != "flux-system" || got.GetName() != "findster" {
		t.Fatalf("action = %v %v/%v", got.GetPatchType(), got.GetNamespace(), got.GetName())
	}
	po := got.(k8stesting.PatchActionImpl).PatchOptions
	if po.FieldManager != "tagnudge" || po.Force == nil || *po.Force {
		t.Errorf("patch options = %+v, want field manager tagnudge and force=false", po)
	}
	var body struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct{ Name, Namespace string }
		Spec       struct {
			PostRenderers []struct {
				Kustomize struct {
					Patches []struct {
						Target map[string]string `json:"target"`
						Patch  string            `json:"patch"`
					} `json:"patches"`
				} `json:"kustomize"`
			} `json:"postRenderers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(got.GetPatch(), &body); err != nil {
		t.Fatal(err)
	}
	if body.APIVersion != "helm.toolkit.fluxcd.io/v2" || body.Kind != "HelmRelease" || len(body.Spec.PostRenderers) != 1 {
		t.Fatalf("body = %s", got.GetPatch())
	}
	patches := body.Spec.PostRenderers[0].Kustomize.Patches
	if len(patches) != 2 || patches[0].Target["kind"] != "Deployment" || patches[0].Target["name"] != "api" {
		t.Fatalf("patches = %+v", patches)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(patches[0].Patch), &doc); err != nil {
		t.Fatalf("patch is not valid JSON/YAML: %v", err)
	}
	ann := doc["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann[PodAnnotation] != "abc123" || doc["kind"] != "Deployment" {
		t.Errorf("patch doc = %v", doc)
	}
	// The body must own nothing but spec.postRenderers.
	var top map[string]map[string]any
	_ = json.Unmarshal(got.GetPatch(), &top)
	if len(top["spec"]) != 1 {
		t.Errorf("spec fields = %v", top["spec"])
	}
}

func TestApplyConflictIsReportedNotForced(t *testing.T) {
	c, fc := newClient()
	fc.PrependReactor("patch", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewApplyConflict(nil, "conflict")
	})
	_, err := c.Apply(context.Background(), plan)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyOtherErrorIsNotConflict(t *testing.T) {
	c, fc := newClient()
	fc.PrependReactor("patch", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "helmreleases"}, "findster")
	})
	_, err := c.Apply(context.Background(), plan)
	if err == nil || errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v", err)
	}
}

func TestPatchRejectsOddWorkloadNames(t *testing.T) {
	for _, n := range []string{"", "a\"b", "a\nb"} {
		_, err := ApplyBody(HelmReleaseGVR, policy.Plan{Workloads: []policy.WorkloadNudge{{Kind: "Deployment", Name: n, Digests: "x"}}})
		if err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Errorf("name %q: err = %v", n, err)
		}
	}
}

func TestTargetNameIsRegexEscaped(t *testing.T) {
	body, err := ApplyBody(HelmReleaseGVR, policy.Plan{Workloads: []policy.WorkloadNudge{{Kind: "Deployment", Name: "api.v1", Digests: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	var obj struct {
		Spec struct {
			PostRenderers []struct {
				Kustomize struct {
					Patches []struct {
						Target map[string]string `json:"target"`
						Patch  string            `json:"patch"`
					} `json:"patches"`
				} `json:"kustomize"`
			} `json:"postRenderers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	p := obj.Spec.PostRenderers[0].Kustomize.Patches[0]
	if p.Target["name"] != regexp.QuoteMeta("api.v1") || p.Target["name"] == "api.v1" {
		t.Errorf("target name not escaped: %q", p.Target["name"])
	}
	if !strings.Contains(p.Patch, `"name":"api.v1"`) {
		t.Errorf("patch document must keep the literal name: %s", p.Patch)
	}
}

func TestApplyDryRun(t *testing.T) {
	c, fc := newClient()
	c.DryRun = true
	var got k8stesting.PatchActionImpl
	fc.PrependReactor("patch", "helmreleases", func(a k8stesting.Action) (bool, runtime.Object, error) {
		got = a.(k8stesting.PatchActionImpl)
		return true, hr("flux-system", "findster", nil), nil
	})
	if _, err := c.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if len(got.PatchOptions.DryRun) != 1 || got.PatchOptions.DryRun[0] != "All" {
		t.Errorf("dry run = %v", got.PatchOptions.DryRun)
	}
}
