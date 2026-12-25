// Package nudge writes tagnudge's post-renderer patch onto HelmReleases.
package nudge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/policy"
)

// FieldManager is the server-side apply field manager. deploy/admission-policy.yaml
// names it too.
const FieldManager = "tagnudge"

// PodAnnotation is the pod-template annotation that carries the digests.
const PodAnnotation = "tagnudge.crackerjack.im/digests"

// ErrConflict means another field manager owns spec.postRenderers on the
// release, so tagnudge cannot nudge it this way. It is never forced.
var ErrConflict = errors.New("spec.postRenderers is owned by another field manager")

// HelmReleaseGVR is the default HelmRelease resource.
var HelmReleaseGVR = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}

// Client reads HelmReleases and applies nudges.
type Client struct {
	Dynamic dynamic.Interface
	GVR     schema.GroupVersionResource
	// DryRun sends server-side dry-run applies: validated and conflict-checked,
	// never persisted.
	DryRun bool
}

func (c *Client) gvr() schema.GroupVersionResource {
	if c.GVR.Resource == "" {
		return HelmReleaseGVR
	}
	return c.GVR
}

// Releases lists the HelmReleases in all namespaces.
func (c *Client) Releases(ctx context.Context) ([]policy.Release, error) {
	list, err := c.Dynamic.Resource(c.gvr()).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list helmreleases: %w", err)
	}
	out := make([]policy.Release, 0, len(list.Items))
	for _, it := range list.Items {
		out = append(out, policy.Release{
			Ref:         inventory.ReleaseRef{Namespace: it.GetNamespace(), Name: it.GetName()},
			Annotations: it.GetAnnotations(),
			Generation:  it.GetGeneration(),
			Digests:     digestsOf(it),
		})
	}
	return out, nil
}

// digestsOf reads the hashes in the release's post-renderer patches, by
// "Kind/name". Patches that are not tagnudge's are ignored.
func digestsOf(hr unstructured.Unstructured) map[string]string {
	out := map[string]string{}
	renderers, _, _ := unstructured.NestedSlice(hr.Object, "spec", "postRenderers")
	for _, r := range renderers {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		patches, _, _ := unstructured.NestedSlice(m, "kustomize", "patches")
		for _, p := range patches {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			text, _ := pm["patch"].(string)
			var doc struct {
				Kind     string
				Metadata struct{ Name string }
				Spec     struct {
					Template struct {
						Metadata struct{ Annotations map[string]string }
					}
				}
			}
			if json.Unmarshal([]byte(text), &doc) != nil {
				continue // not written by tagnudge, which writes JSON
			}
			if d := doc.Spec.Template.Metadata.Annotations[PodAnnotation]; d != "" {
				out[doc.Kind+"/"+doc.Metadata.Name] = d
			}
		}
	}
	return out
}

// changes lists the hashes that differ between the listed release and plan.
func changes(plan policy.Plan) []policy.Change {
	var out []policy.Change
	planned := map[string]bool{}
	for _, w := range plan.Workloads {
		key := w.Kind + "/" + w.Name
		planned[key] = true
		if from := plan.Previous[key]; from != w.Digests {
			out = append(out, policy.Change{Workload: key, From: from, To: w.Digests})
		}
	}
	for key, from := range plan.Previous {
		if !planned[key] {
			out = append(out, policy.Change{Workload: key, From: from})
		}
	}
	slices.SortFunc(out, func(a, b policy.Change) int { return strings.Compare(a.Workload, b.Workload) })
	return out
}

// Apply asserts the nudge patches for plan on its release. The whole
// spec.postRenderers list is owned by tagnudge for this field manager (the
// list is atomic), so every call carries every workload.
//
// It returns the hashes the apply changed: none when the server left the
// generation as listed. A dry run returns what would have changed.
func (c *Client) Apply(ctx context.Context, plan policy.Plan) ([]policy.Change, error) {
	body, err := ApplyBody(c.gvr(), plan)
	if err != nil {
		return nil, err
	}
	force := false
	opts := metav1.PatchOptions{FieldManager: FieldManager, Force: &force}
	if c.DryRun {
		opts.DryRun = []string{metav1.DryRunAll}
	}
	applied, err := c.Dynamic.Resource(c.gvr()).Namespace(plan.Release.Namespace).Patch(ctx, plan.Release.Name,
		types.ApplyPatchType, body, opts)
	if apierrors.IsConflict(err) {
		return nil, fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err != nil {
		return nil, fmt.Errorf("apply %s: %w", plan.Release, err)
	}
	if applied.GetGeneration() == plan.Generation {
		return nil, nil
	}
	return changes(plan), nil
}

// ApplyBody builds the server-side apply body: only the fields tagnudge owns.
func ApplyBody(gvr schema.GroupVersionResource, plan policy.Plan) ([]byte, error) {
	var patches []any
	for _, w := range plan.Workloads {
		patch, err := podTemplatePatch(w)
		if err != nil {
			return nil, err
		}
		patches = append(patches, map[string]any{
			// target.name is an anchored regular expression in kustomize.
			"target": map[string]any{"kind": w.Kind, "name": regexp.QuoteMeta(w.Name)},
			"patch":  patch,
		})
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr.Group + "/" + gvr.Version,
		"kind":       "HelmRelease",
		"metadata":   map[string]any{"name": plan.Release.Name, "namespace": plan.Release.Namespace},
		"spec": map[string]any{
			"postRenderers": []any{
				map[string]any{"kustomize": map[string]any{"patches": patches}},
			},
		},
	}}
	return json.Marshal(obj.Object)
}

// podTemplatePatch is a strategic merge patch adding the digests annotation.
// deploy/admission-policy.yaml admits exactly this string and nothing else, so
// the two must change together.
func podTemplatePatch(w policy.WorkloadNudge) (string, error) {
	if strings.ContainsAny(w.Name, "\n\"") || w.Name == "" {
		return "", fmt.Errorf("unsupported workload name %q", w.Name)
	}
	doc := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       w.Kind,
		"metadata":   map[string]any{"name": w.Name},
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{PodAnnotation: w.Digests},
		}}},
	}
	b, err := json.Marshal(doc) // JSON is valid YAML, which kustomize accepts
	return string(b), err
}
