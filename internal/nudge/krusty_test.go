package nudge

import (
	"encoding/json"
	"testing"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	"github.com/postmaxin/tagnudge/internal/policy"
)

// The patches are run through kustomize, which is what helm-controller's
// post-renderer does with them.
func TestPatchesThroughKustomize(t *testing.T) {
	body, err := ApplyBody(HelmReleaseGVR, policy.Plan{Workloads: []policy.WorkloadNudge{
		{Kind: "Deployment", Name: "api.v1", Digests: "aaa"},
		{Kind: "StatefulSet", Name: "db", Digests: "bbb"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var hr struct {
		Spec struct {
			PostRenderers []struct {
				Kustomize struct {
					Patches []any `json:"patches"`
				} `json:"kustomize"`
			} `json:"postRenderers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &hr); err != nil {
		t.Fatal(err)
	}
	workload := func(kind, name, ns string) string {
		return "---\napiVersion: apps/v1\nkind: " + kind + "\nmetadata: {name: " + name + ", namespace: " + ns + "}\n" +
			"spec:\n  template:\n    metadata:\n      annotations: {keep: me}\n    spec:\n      containers: [{name: c, image: i}]\n"
	}
	rendered := workload("Deployment", "api.v1", "a") +
		workload("Deployment", "apixv1", "a") + // "." must not match any character
		workload("Deployment", "api.v1-worker", "a") + // nor a prefix
		workload("StatefulSet", "db", "a") +
		workload("Deployment", "db", "a") // same name, other kind
	kustomization, err := json.Marshal(map[string]any{
		"resources": []string{"all.yaml"},
		"patches":   hr.Spec.PostRenderers[0].Kustomize.Patches,
	})
	if err != nil {
		t.Fatal(err)
	}
	fs := filesys.MakeFsInMemory()
	if err := fs.WriteFile("all.yaml", []byte(rendered)); err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFile("kustomization.yaml", kustomization); err != nil {
		t.Fatal(err)
	}
	out, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fs, ".")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range out.Resources() {
		m, err := r.Map()
		if err != nil {
			t.Fatal(err)
		}
		ann := m["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
		if ann["keep"] != "me" {
			t.Errorf("%s/%s lost its own annotation: %v", r.GetKind(), r.GetName(), ann)
		}
		digests, _ := ann[PodAnnotation].(string)
		got[r.GetKind()+"/"+r.GetName()] = digests
	}
	want := map[string]string{
		"Deployment/api.v1": "aaa", "Deployment/apixv1": "", "Deployment/api.v1-worker": "",
		"StatefulSet/db": "bbb", "Deployment/db": "",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s digests = %q, want %q", k, got[k], v)
		}
	}
}
