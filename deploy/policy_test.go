// Package deploy tests the example manifests against a real API server.
package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"

	"github.com/postmaxin/tagnudge/internal/apitest"
	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/nudge"
	"github.com/postmaxin/tagnudge/internal/policy"
)

const (
	tagnudgeUser = "system:serviceaccount:tagnudge:tagnudge"
	otherUser    = "system:serviceaccount:default:other"
	policyName   = "tagnudge-nudge-only"
	ns           = "default"
	clearOwners  = "clear-owners" // label: the test empties managedFields first
	nudgeFirst   = "nudge-first"  // label: the test lets the real client nudge the release first
	hash         = "0123456789abcdef"
	oldVersion   = "v2beta2" // served beside v2 in the test only
)

// One phrase from each rule's message. The API server reports the first rule
// that denies, in the order of the manifest.
const (
	ruleVerb    = "may only update existing HelmReleases"
	ruleVersion = "may only use helm.toolkit.fluxcd.io/v2"
	ruleOptIn   = "is not opted in"
	ruleMeta    = "may not change HelmRelease metadata"
	ruleSpec    = "may not change any spec field except postRenderers"
	ruleOutside = "may not change anything outside spec.postRenderers"
	ruleList    = "must contain only tagnudge's own digests-annotation patches"
	ruleForeign = "has postRenderers that are not tagnudge's"
	ruleOwners  = "managedFields may only gain tagnudge's own server-side apply entry"
)

type obj = map[string]any

// canonicalPatch is the patch string admission-policy.yaml documents, written
// out here independently of internal/nudge.
func canonicalPatch(kind, name, digest string) string {
	return `{"apiVersion":"apps/v1","kind":"` + kind + `","metadata":{"name":"` + name +
		`"},"spec":{"template":{"metadata":{"annotations":{"tagnudge.crackerjack.im/digests":"` + digest + `"}}}}}`
}

func entry(patch string, target obj) obj { return obj{"patch": patch, "target": target} }

func renderers(patches ...any) []any {
	if patches == nil {
		patches = []any{} // null would be pruned, which is another case
	}
	return []any{obj{"kustomize": obj{"patches": patches}}}
}

func goodEntry() obj {
	return entry(canonicalPatch("Deployment", "api", hash), obj{"kind": "Deployment", "name": "api"})
}

func readManifests(t *testing.T, path string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var out []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); errors.Is(err, io.EOF) {
			return out
		} else if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if len(u.Object) > 0 {
			out = append(out, u)
		}
	}
}

// TestNudgeOutputIsCanonical needs no API server, so a change to the patch
// that internal/nudge builds always fails somewhere.
func TestNudgeOutputIsCanonical(t *testing.T) {
	body, err := nudge.ApplyBody(nudge.HelmReleaseGVR, policy.Plan{Workloads: []policy.WorkloadNudge{
		{Kind: "Deployment", Name: "api", Digests: hash}, {Kind: "StatefulSet", Name: "db.v1", Digests: hash}}})
	if err != nil {
		t.Fatal(err)
	}
	var got obj
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(renderers(goodEntry(),
		entry(canonicalPatch("StatefulSet", "db.v1", hash), obj{"kind": "StatefulSet", "name": `db\.v1`})))
	have, _ := json.Marshal(got["spec"].(obj)["postRenderers"])
	if string(have) != string(want) {
		t.Errorf("internal/nudge no longer builds what admission-policy.yaml admits\n got %s\nwant %s", have, want)
	}
}

func TestServiceMonitorFindsService(t *testing.T) {
	var svc, sm *unstructured.Unstructured
	for _, u := range readManifests(t, "tagnudge.yaml") {
		switch u.GetKind() {
		case "Service":
			svc = u
		case "ServiceMonitor":
			sm = u
		}
	}
	if svc == nil || sm == nil {
		t.Fatal("Service or ServiceMonitor missing")
	}
	if sm.GetLabels()["release"] != "prometheus" {
		t.Error("kube-prometheus-stack by default ignores a ServiceMonitor without its release label")
	}
	sel, _, _ := unstructured.NestedStringMap(sm.Object, "spec", "selector", "matchLabels")
	if len(sel) == 0 || sm.GetNamespace() != svc.GetNamespace() {
		t.Errorf("selector %v in %s cannot find the Service in %s", sel, sm.GetNamespace(), svc.GetNamespace())
	}
	for k, v := range sel {
		if svc.GetLabels()[k] != v {
			t.Errorf("selector %s=%s does not match Service labels %v", k, v, svc.GetLabels())
		}
	}
	ports, _, _ := unstructured.NestedSlice(svc.Object, "spec", "ports")
	eps, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	if len(ports) != 1 || len(eps) != 1 || ports[0].(obj)["name"] != eps[0].(obj)["port"] {
		t.Errorf("endpoint port does not match Service port: %v %v", eps, ports)
	}
}

type cluster struct {
	admin, tagnudge, other dynamic.Interface
	kube                   kubernetes.Interface
}

func as(t *testing.T, cfg *rest.Config, user string) dynamic.Interface {
	t.Helper()
	c := rest.CopyConfig(cfg)
	c.QPS = -1
	if user != "" {
		c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{
			"system:serviceaccounts", "system:serviceaccounts:" + strings.Split(user, ":")[2], "system:authenticated"}}
	}
	d, err := dynamic.NewForConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// testCRD is Flux's CRD plus a second served version, as older Flux releases
// had, and a field "future" in each object whose keys the policy lists. The API
// server drops unknown fields, so only a field that a later Flux adds can reach
// those checks.
func testCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := apitest.HelmReleaseCRD(t)
	str := apiextensionsv1.JSONSchemaProps{Type: "string"}
	root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
	root.Properties["future"] = str
	renderer := root.Properties["spec"].Properties["postRenderers"].Items.Schema
	renderer.Properties["future"] = str
	kustomize := renderer.Properties["kustomize"]
	kustomize.Properties["future"] = str
	patch := kustomize.Properties["patches"].Items.Schema
	patch.Properties["future"] = str
	patch.Properties["target"].Properties["future"] = str
	old := crd.Spec.Versions[0].DeepCopy()
	old.Name, old.Storage = oldVersion, false
	crd.Spec.Versions = append(crd.Spec.Versions, *old)
	return crd
}

// startCluster runs an API server with the HelmRelease CRD and both manifests.
func startCluster(t *testing.T) *cluster {
	t.Helper()
	_, cfg := apitest.Start(t, testCRD(t))
	c := &cluster{admin: as(t, cfg, ""), tagnudge: as(t, cfg, tagnudgeUser), other: as(t, cfg, otherUser),
		kube: kubernetes.NewForConfigOrDie(cfg)}
	groups, err := restmapper.GetAPIGroupResources(c.kube.Discovery())
	if err != nil {
		t.Fatal(err)
	}
	mapper := restmapper.NewDiscoveryRESTMapper(groups)
	for _, path := range []string{"admission-policy.yaml", "tagnudge.yaml"} {
		for _, u := range readManifests(t, path) {
			if u.GetKind() == "ServiceMonitor" {
				continue // its CRD is not installed here
			}
			gvk := u.GroupVersionKind()
			m, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			if err != nil {
				t.Fatal(err)
			}
			var ri dynamic.ResourceInterface = c.admin.Resource(m.Resource)
			if m.Scope.Name() == meta.RESTScopeNameNamespace {
				ri = c.admin.Resource(m.Resource).Namespace(u.GetNamespace())
			}
			opts := metav1.CreateOptions{FieldValidation: "Strict"}
			if _, err := ri.Create(t.Context(), u, opts); err != nil {
				t.Fatalf("%s: create %s %s: %v", path, u.GetKind(), u.GetName(), err)
			}
		}
	}
	return c
}

// grantAdmin makes both users cluster-admin, so that only the policy can deny.
func (c *cluster) grantAdmin(t *testing.T) {
	t.Helper()
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "test-admins"},
		RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "tagnudge", Namespace: "tagnudge"},
			{Kind: "ServiceAccount", Name: "other", Namespace: "default"}}}
	if _, err := c.kube.RbacV1().ClusterRoleBindings().Create(t.Context(), crb, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func hrs(d dynamic.Interface) dynamic.ResourceInterface {
	return d.Resource(nudge.HelmReleaseGVR).Namespace(ns)
}

func deniedByPolicy(err error) bool {
	// An expression that errors also denies, but then not for the reason it states.
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'") &&
		!strings.Contains(err.Error(), "resulted in error")
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting: %s", what)
}

func release(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: obj{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": obj{"name": name, "namespace": ns,
			"annotations": obj{policy.EnabledAnnotation: "true", "note": "x"},
			"labels":      obj{"app": "x"},
			"finalizers":  []any{"finalizers.fluxcd.io/x"}},
		"spec": obj{
			"interval": "10m",
			"suspend":  false,
			"chart": obj{"spec": obj{"chart": "app", "version": "1.0.0",
				"sourceRef": obj{"kind": "HelmRepository", "name": "repo"}}},
			"values": obj{"replicas": int64(1), "ratio": 0.5, "nested": obj{"list": []any{"a", int64(2)}}},
		},
	}}
}

func (c *cluster) create(t *testing.T, name string, seed func(*unstructured.Unstructured)) {
	t.Helper()
	r := release(name)
	if seed != nil {
		seed(r)
	}
	if _, err := hrs(c.admin).Create(t.Context(), r, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// dropOwners empties managedFields, as a release from before field tracking has.
func (c *cluster) dropOwners(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u, err := hrs(c.admin).Patch(t.Context(), name, types.MergePatchType,
		[]byte(`{"metadata":{"managedFields":[{}]}}`), metav1.PatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func setRenderers(prs []any) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) { u.Object["spec"].(obj)["postRenderers"] = prs }
}

func nudgePlan(name string, ws ...policy.WorkloadNudge) policy.Plan {
	return policy.Plan{Release: inventory.ReleaseRef{Namespace: ns, Name: name}, Workloads: ws}
}

// attack is one write; opts carries DryRun for the control run.
type attack func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error

func patchWith(pt types.PatchType, body any, sub ...string) attack {
	return func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
		opts := metav1.PatchOptions{DryRun: dryRun, FieldManager: nudge.FieldManager}
		if pt == types.ApplyPatchType {
			force := true
			opts.Force = &force
			body.(obj)["apiVersion"], body.(obj)["kind"] = "helm.toolkit.fluxcd.io/v2", "HelmRelease"
			body.(obj)["metadata"] = obj{"name": name, "namespace": ns}
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		_, err = hrs(d).Patch(ctx, name, pt, raw, opts, sub...)
		return err
	}
}

func merge(body obj) attack { return patchWith(types.MergePatchType, body) }

// setsRenderers writes prs and nothing else.
func setsRenderers(prs ...any) attack {
	return merge(obj{"spec": obj{"postRenderers": append([]any{}, prs...)}})
}

// withGood makes a legitimate nudge and smuggles extra spec or metadata along.
func withGood(spec, metadata obj) attack {
	s := obj{"postRenderers": renderers(goodEntry())}
	for k, v := range spec {
		s[k] = v
	}
	body := obj{"spec": s}
	if metadata != nil {
		body["metadata"] = metadata
	}
	return merge(body)
}

// owner is a managedFields entry for fields in spec.
func owner(manager, operation string, spec obj) obj {
	return obj{"manager": manager, "operation": operation, "apiVersion": "helm.toolkit.fluxcd.io/v2",
		"time": "2026-01-01T00:00:00Z", "fieldsType": "FieldsV1", "fieldsV1": obj{"f:spec": spec}}
}

// ownEntry is the managedFields entry that the controller's apply records, with
// one key set to another value.
func ownEntry(key, value string) obj {
	e := owner(nudge.FieldManager, "Apply", obj{"f:postRenderers": obj{}})
	e[key] = value
	return e
}

// owners rewrites managedFields with edit and changes nothing else. A merge patch
// that also changed spec would be denied for that alone.
func owners(edit func([]any) []any) attack {
	return func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
		u, err := hrs(d).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		entries, _, err := unstructured.NestedSlice(u.Object, "metadata", "managedFields")
		if err != nil {
			return err
		}
		return merge(obj{"metadata": obj{"managedFields": edit(entries)}})(ctx, d, name, dryRun)
	}
}

func onePatch(patch string, target obj) attack {
	return setsRenderers(renderers(entry(patch, target))...)
}

func TestPolicy(t *testing.T) {
	c := startCluster(t)
	c.create(t, "probe", nil)
	eventually(t, "policy to be enforced", func() bool {
		return deniedByPolicy(merge(obj{"spec": obj{"suspend": true}})(t.Context(), c.tagnudge, "probe", []string{"All"}))
	})

	// With exactly the RBAC in tagnudge.yaml.
	t.Run("rbac", func(t *testing.T) { testRBAC(t, c) })
	t.Run("admitted", func(t *testing.T) { testAdmitted(t, c) })

	c.grantAdmin(t)
	eventually(t, "test RBAC grant", func() bool {
		_, err := hrs(c.other).List(t.Context(), metav1.ListOptions{})
		_, err2 := c.tagnudge.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).List(t.Context(), metav1.ListOptions{})
		return err == nil && err2 == nil
	})
	t.Run("denied", func(t *testing.T) { testDenied(t, c) })
}

func testRBAC(t *testing.T, c *cluster) {
	c.create(t, "rbac", nil)
	r := hrs(c.tagnudge)
	_, createErr := r.Create(t.Context(), release("new"), metav1.CreateOptions{})
	_, updateErr := r.Update(t.Context(), release("rbac"), metav1.UpdateOptions{})
	for verb, err := range map[string]error{
		"create":           createErr,
		"update":           updateErr,
		"delete":           r.Delete(t.Context(), "rbac", metav1.DeleteOptions{}),
		"deletecollection": r.DeleteCollection(t.Context(), metav1.DeleteOptions{}, metav1.ListOptions{}),
		"patch status":     patchWith(types.MergePatchType, obj{"status": obj{"failures": 1}}, "status")(t.Context(), c.tagnudge, "rbac", nil),
		"apply to a missing release": patchWith(types.ApplyPatchType,
			obj{"spec": obj{"interval": "1m", "chartRef": obj{"kind": "OCIRepository", "name": "x"}}})(t.Context(), c.tagnudge, "missing", nil),
	} {
		if !apierrors.IsForbidden(err) || deniedByPolicy(err) {
			t.Errorf("%s: want an RBAC denial, got %v", verb, err)
		}
	}
}

func testAdmitted(t *testing.T, c *cluster) {
	cl := &nudge.Client{Dynamic: c.tagnudge}
	ctx := t.Context()
	apply := func(t *testing.T, p policy.Plan) *unstructured.Unstructured {
		t.Helper()
		if _, err := cl.Apply(ctx, p); err != nil {
			t.Fatalf("legitimate nudge refused: %v", err)
		}
		u, err := hrs(c.admin).Get(ctx, p.Release.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	t.Run("first, repeated, moved and shrunk", func(t *testing.T) {
		c.create(t, "ok", nil)
		api := policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}
		db := policy.WorkloadNudge{Kind: "StatefulSet", Name: "db.v1", Digests: hash}
		agent := policy.WorkloadNudge{Kind: "DaemonSet", Name: "agent", Digests: hash}
		first := apply(t, nudgePlan("ok", api, db, agent))
		if again := apply(t, nudgePlan("ok", api, db, agent)); again.GetGeneration() != first.GetGeneration() {
			t.Error("repeating a nudge changed the release")
		}
		api.Digests = "fedcba9876543210"
		if moved := apply(t, nudgePlan("ok", api, db)); moved.GetGeneration() == first.GetGeneration() {
			t.Error("a moved digest did not change the release")
		}
	})
	t.Run("other managers write in between", func(t *testing.T) {
		c.create(t, "ok-shared", nil)
		api := policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}
		apply(t, nudgePlan("ok-shared", api))
		for _, w := range []struct{ manager, body, sub string }{
			{"kubectl-client-side-apply", `{"spec":{"interval":"20m","values":{"replicas":3}}}`, ""},
			{"helm-controller", `{"status":{"failures":1}}`, "status"},
		} {
			var sub []string
			if w.sub != "" {
				sub = []string{w.sub}
			}
			if _, err := hrs(c.admin).Patch(ctx, "ok-shared", types.MergePatchType, []byte(w.body),
				metav1.PatchOptions{FieldManager: w.manager}, sub...); err != nil {
				t.Fatal(err)
			}
		}
		apply(t, nudgePlan("ok-shared", api))
		api.Digests = "fedcba9876543210"
		u := apply(t, nudgePlan("ok-shared", api))
		var managers []string
		for _, m := range u.GetManagedFields() {
			managers = append(managers, m.Manager)
			if m.Manager == nudge.FieldManager && (m.Operation != metav1.ManagedFieldsOperationApply ||
				string(m.FieldsV1.Raw) != `{"f:spec":{"f:postRenderers":{}}}`) {
				t.Errorf("tagnudge's entry is %s %s", m.Operation, m.FieldsV1.Raw)
			}
		}
		for _, want := range []string{nudge.FieldManager, "kubectl-client-side-apply", "helm-controller"} {
			if !slices.Contains(managers, want) {
				t.Errorf("no managedFields entry for %s in %v", want, managers)
			}
		}
	})
	t.Run("another manager applies before and in between", func(t *testing.T) {
		// As Flux's kustomize-controller does.
		flux := func(interval string) {
			t.Helper()
			body := obj{"spec": release("x").Object["spec"], "apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
				"metadata": obj{"name": "ok-flux", "annotations": obj{policy.EnabledAnnotation: "true"}}}
			body["spec"].(obj)["interval"] = interval
			raw, _ := json.Marshal(body)
			force := true
			if _, err := hrs(c.admin).Patch(ctx, "ok-flux", types.ApplyPatchType, raw,
				metav1.PatchOptions{FieldManager: "kustomize-controller", Force: &force}); err != nil {
				t.Fatal(err)
			}
		}
		for i, digest := range []string{hash, "fedcba9876543210", "aaaaaaaaaaaaaaaa"} {
			interval := fmt.Sprintf("%dm0s", 10+i)
			flux(interval)
			u := apply(t, nudgePlan("ok-flux", policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: digest}))
			got, _, _ := unstructured.NestedString(u.Object, "spec", "interval")
			if raw, _ := json.Marshal(u.Object["spec"]); got != interval || !strings.Contains(string(raw), digest) {
				t.Errorf("round %d: %s", i, raw)
			}
		}
	})
	t.Run("harmless edits of tagnudge's own entry", func(t *testing.T) {
		// The policy admits these, so check that they do no harm: nothing else
		// changes, and the controller's next changed nudge still works.
		isOwn := func(e any) bool { return e.(obj)["manager"] == nudge.FieldManager }
		for name, edit := range map[string]func([]any) []any{
			"dropped": func(e []any) []any { return slices.DeleteFunc(e, isOwn) },
			"redated": func(e []any) []any {
				e[slices.IndexFunc(e, isOwn)].(obj)["time"] = "2099-01-01T00:00:00Z"
				return e
			},
			// The API server keeps one of two entries for the same manager,
			// operation and subresource.
			"doubled": func(e []any) []any { return append(e, e[slices.IndexFunc(e, isOwn)]) },
		} {
			t.Run(name, func(t *testing.T) {
				release := "ok-own-" + name
				c.create(t, release, nil)
				api := policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}
				before := apply(t, nudgePlan(release, api))
				entries, _, _ := unstructured.NestedSlice(before.Object, "metadata", "managedFields")
				if err := merge(obj{"metadata": obj{"managedFields": edit(entries)}})(ctx, c.tagnudge, release, nil); err != nil {
					t.Fatal(err)
				}
				after, err := hrs(c.admin).Get(ctx, release, metav1.GetOptions{})
				if err != nil || after.GetGeneration() != before.GetGeneration() {
					t.Fatalf("spec changed (err %v)", err)
				}
				api.Digests = "fedcba9876543210"
				u := apply(t, nudgePlan(release, api))
				if raw, _ := json.Marshal(u.Object["spec"]); !strings.Contains(string(raw), api.Digests) {
					t.Errorf("not nudged: %s", raw)
				}
				if n := len(u.GetManagedFields()); n != 2 {
					t.Errorf("%d managedFields entries, want the creator's and tagnudge's", n)
				}
			})
		}
	})
	t.Run("release without managedFields after the documented fix", func(t *testing.T) {
		c.create(t, "ok-fixed", nil)
		before := c.dropOwners(t, "ok-fixed")
		fixed, err := hrs(c.admin).Patch(ctx, "ok-fixed", types.ApplyPatchType, []byte(`{"apiVersion":"helm.toolkit.fluxcd.io/v2",
			"kind":"HelmRelease","metadata":{"name":"ok-fixed","annotations":{"tagnudge.crackerjack.im/enabled":"true"}}}`),
			metav1.PatchOptions{FieldManager: "admin"})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before.Object["spec"], fixed.Object["spec"]) {
			t.Errorf("the fix changed spec: %v -> %v", before.Object["spec"], fixed.Object["spec"])
		}
		apply(t, nudgePlan("ok-fixed", policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}))
	})
	t.Run("large release", func(t *testing.T) {
		// Must stay inside the API server's CEL cost budget.
		c.create(t, "ok-large", func(u *unstructured.Unstructured) {
			vals := obj{}
			for i := range 2000 {
				vals[fmt.Sprintf("key%d", i)] = obj{"text": strings.Repeat("v", 100), "n": int64(i)}
			}
			u.Object["spec"].(obj)["values"] = vals
		})
		var ws []policy.WorkloadNudge
		for i := range 100 {
			ws = append(ws, policy.WorkloadNudge{Kind: "Deployment", Name: fmt.Sprintf("%s-%d", strings.Repeat("w", 50), i), Digests: hash})
		}
		apply(t, nudgePlan("ok-large", ws...))
	})
	t.Run("conflict is still reported as a conflict", func(t *testing.T) {
		c.create(t, "conflict", setRenderers(renderers(entry("- op: remove\n  path: /x", obj{"kind": "Service"}))))
		_, err := cl.Apply(ctx, nudgePlan("conflict", policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}))
		if !errors.Is(err, nudge.ErrConflict) {
			t.Errorf("err = %v", err)
		}
	})
}

func testDenied(t *testing.T, c *cluster) {
	api := obj{"kind": "Deployment", "name": "api"}
	good := canonicalPatch("Deployment", "api", hash)
	annotate := func(v any) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			u.Object["metadata"].(obj)["annotations"] = obj{policy.EnabledAnnotation: v}
		}
	}
	noAnnotations := func(u *unstructured.Unstructured) { delete(u.Object["metadata"].(obj), "annotations") }
	nudged := setRenderers(renderers(goodEntry())) // by the creator: no entry for tagnudge yet
	realNudge := func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{nudgeFirst: ""}) }
	noOwners := func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{clearOwners: ""}) }
	foreign := setRenderers(renderers(entry("- op: remove\n  path: /spec/x", obj{"kind": "Service"})))
	mixed := setRenderers(append(renderers(goodEntry()), obj{"kustomize": obj{"images": []any{obj{"name": "a", "newTag": "b"}}}}))

	cases := []struct {
		name string
		rule string
		seed func(*unstructured.Unstructured)
		do   attack
	}{
		// (a) Opt-in.
		{"not opted in", ruleOptIn, noAnnotations, withGood(nil, nil)},
		{"opted out", ruleOptIn, annotate("false"), withGood(nil, nil)},
		{"opt-in value in another case", ruleOptIn, annotate("True"), withGood(nil, nil)},
		{"opts a release in while nudging it", ruleOptIn, noAnnotations, withGood(nil, obj{"annotations": obj{policy.EnabledAnnotation: "true"}})},
		{"opts a release in", ruleOptIn, noAnnotations, merge(obj{"metadata": obj{"annotations": obj{policy.EnabledAnnotation: "true"}}})},

		// Metadata.
		{"opts a release out", ruleMeta, nil, withGood(nil, obj{"annotations": obj{policy.EnabledAnnotation: nil}})},
		{"narrows the images followed", ruleMeta, nil, withGood(nil, obj{"annotations": obj{policy.ImagesAnnotation: "registry.example.com"}})},
		{"forces a reconcile", ruleMeta, nil, withGood(nil, obj{"annotations": obj{"reconcile.fluxcd.io/requestedAt": "1", "reconcile.fluxcd.io/forceAt": "1"}})},
		{"resets failure counts", ruleMeta, nil, withGood(nil, obj{"annotations": obj{"reconcile.fluxcd.io/resetAt": "1"}})},
		{"changes an annotation", ruleMeta, nil, withGood(nil, obj{"annotations": obj{"note": "y"}})},
		{"removes all annotations", ruleMeta, nil, withGood(nil, obj{"annotations": nil})},
		{"adds a label", ruleMeta, nil, withGood(nil, obj{"labels": obj{"kustomize.toolkit.fluxcd.io/name": "x"}})},
		{"removes labels", ruleMeta, nil, withGood(nil, obj{"labels": nil})},
		{"adds a finalizer", ruleMeta, nil, withGood(nil, obj{"finalizers": []any{"finalizers.fluxcd.io/x", "example.com/stuck"}})},
		{"removes finalizers", ruleMeta, nil, withGood(nil, obj{"finalizers": nil})},
		{"adds an owner, so garbage collection deletes the release", ruleMeta, nil, withGood(nil, obj{"ownerReferences": []any{
			obj{"apiVersion": "v1", "kind": "ConfigMap", "name": "gone", "uid": "00000000-0000-0000-0000-000000000000"}}})},

		// (b) The rest of spec.
		{"chart name", ruleSpec, nil, withGood(obj{"chart": obj{"spec": obj{"chart": "evil"}}}, nil)},
		{"chart version", ruleSpec, nil, withGood(obj{"chart": obj{"spec": obj{"version": "2.0.0"}}}, nil)},
		{"chart source", ruleSpec, nil, withGood(obj{"chart": obj{"spec": obj{"sourceRef": obj{"name": "evil"}}}}, nil)},
		{"chart to chartRef", ruleSpec, nil, withGood(obj{"chart": nil, "chartRef": obj{"kind": "OCIRepository", "name": "evil"}}, nil)},
		{"values", ruleSpec, nil, withGood(obj{"values": obj{"replicas": 2}}, nil)},
		{"nested values", ruleSpec, nil, withGood(obj{"values": obj{"nested": obj{"list": []any{"a", 3}}}}, nil)},
		{"removes values", ruleSpec, nil, withGood(obj{"values": nil}, nil)},
		{"valuesFrom", ruleSpec, nil, withGood(obj{"valuesFrom": []any{obj{"kind": "Secret", "name": "s"}}}, nil)},
		{"interval", ruleSpec, nil, withGood(obj{"interval": "1m"}, nil)},
		{"suspend", ruleSpec, nil, withGood(obj{"suspend": true}, nil)},
		{"removes suspend", ruleSpec, nil, withGood(obj{"suspend": nil}, nil)},
		{"serviceAccountName", ruleSpec, nil, withGood(obj{"serviceAccountName": "admin"}, nil)},
		{"kubeConfig", ruleSpec, nil, withGood(obj{"kubeConfig": obj{"secretRef": obj{"name": "s"}}}, nil)},
		{"targetNamespace", ruleSpec, nil, withGood(obj{"targetNamespace": "kube-system"}, nil)},
		{"releaseName", ruleSpec, nil, withGood(obj{"releaseName": "other"}, nil)},
		{"dependsOn", ruleSpec, nil, withGood(obj{"dependsOn": []any{obj{"name": "x"}}}, nil)},
		{"upgrade", ruleSpec, nil, withGood(obj{"upgrade": obj{"force": true}}, nil)},
		{"driftDetection", ruleSpec, nil, withGood(obj{"driftDetection": obj{"mode": "disabled"}}, nil)},
		{"spec field alone", ruleSpec, nil, merge(obj{"spec": obj{"interval": "1m"}})},
		{"spec field by JSON patch", ruleSpec, nil, patchWith(types.JSONPatchType, []any{
			obj{"op": "replace", "path": "/spec/interval", "value": "1m"},
			obj{"op": "add", "path": "/spec/postRenderers", "value": renderers(goodEntry())}})},
		{"spec field by forced apply", ruleSpec, nil, patchWith(types.ApplyPatchType,
			obj{"spec": obj{"interval": "1m", "postRenderers": renderers(goodEntry())}})},
		{"spec field by update", ruleSpec, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			u, err := hrs(d).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			u.Object["spec"].(obj)["postRenderers"] = renderers(goodEntry())
			u.Object["spec"].(obj)["values"].(obj)["replicas"] = int64(9)
			_, err = hrs(d).Update(ctx, u, metav1.UpdateOptions{DryRun: dryRun, FieldManager: nudge.FieldManager})
			return err
		}},

		{"field outside spec", ruleOutside, nil, merge(obj{"future": "x", "spec": obj{"postRenderers": renderers(goodEntry())}})},

		// (c) Shape of postRenderers.
		{"extra post-renderer", ruleList, nil, setsRenderers(append(renderers(goodEntry()), renderers(goodEntry())...)...)},
		{"empty extra post-renderer", ruleList, nil, setsRenderers(append(renderers(goodEntry()), obj{})...)},
		{"post-renderer without kustomize", ruleList, nil, setsRenderers(obj{})},
		{"kustomize without patches", ruleList, nil, setsRenderers(obj{"kustomize": obj{}})},
		{"no patches", ruleList, nil, setsRenderers(renderers()...)},
		{"unknown post-renderer field", ruleList, nil, setsRenderers(obj{"kustomize": obj{"patches": []any{goodEntry()}}, "future": "x"})},
		{"unknown kustomize field", ruleList, nil, setsRenderers(obj{"kustomize": obj{"patches": []any{goodEntry()}, "future": "x"}})},
		{"unknown patch field", ruleList, nil, setsRenderers(renderers(obj{"patch": good, "target": api, "future": "x"})...)},
		{"unknown target field", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "api", "future": "x"})},
		{"empty list over tagnudge's", ruleList, setRenderers(renderers(goodEntry())), setsRenderers([]any{}...)},
		{"removes tagnudge's list", ruleList, setRenderers(renderers(goodEntry())), merge(obj{"spec": obj{"postRenderers": nil}})},
		{"images beside patches", ruleList, nil, setsRenderers(obj{"kustomize": obj{"patches": []any{goodEntry()},
			"images": []any{obj{"name": "app", "newName": "evil"}}}})},
		{"images alone", ruleList, nil, setsRenderers(obj{"kustomize": obj{"images": []any{obj{"name": "app", "newName": "evil"}}}})},
		{"bad patch after a good one", ruleList, nil, setsRenderers(renderers(goodEntry(), entry("- op: remove\n  path: /spec", api))...)},

		// Target.
		{"no target", ruleList, nil, setsRenderers(renderers(obj{"patch": good})...)},
		{"empty target", ruleList, nil, onePatch(good, obj{})},
		{"target without name", ruleList, nil, onePatch(good, obj{"kind": "Deployment"})},
		{"target without kind", ruleList, nil, onePatch(good, obj{"name": "api"})},
		{"target name wildcard", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": ".*"})},
		{"target name alternation", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "api|web"})},
		{"target name differs from patch", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "web"})},
		{"target name with an unescaped dot", ruleList, nil, onePatch(canonicalPatch("Deployment", "a.b", hash), obj{"kind": "Deployment", "name": "a.b"})},
		{"target name with a newline", ruleList, nil, onePatch(canonicalPatch("Deployment", "api\n", hash), obj{"kind": "Deployment", "name": "api\n"})},
		{"target kind wildcard", ruleList, nil, onePatch(canonicalPatch(".*", "api", hash), obj{"kind": ".*", "name": "api"})},
		{"target kind differs from patch", ruleList, nil, onePatch(good, obj{"kind": "StatefulSet", "name": "api"})},
		{"other kind", ruleList, nil, onePatch(canonicalPatch("CronJob", "api", hash), obj{"kind": "CronJob", "name": "api"})},
		{"target labelSelector", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "api", "labelSelector": "a=b"})},
		{"target annotationSelector", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "api", "annotationSelector": "a=b"})},
		{"target namespace", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "api", "namespace": "kube-system"})},
		{"target group and version", ruleList, nil, onePatch(good, obj{"kind": "Deployment", "name": "api", "group": "apps", "version": "v1"})},

		// Patch string.
		{"empty patch", ruleList, nil, onePatch("", api)},
		{"second YAML document", ruleList, nil, onePatch(good+"\n---\n"+`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"x"}}`, api)},
		{"second document that is canonical too", ruleList, nil, onePatch(good+"\n---\n"+good, api)},
		{"leading YAML document", ruleList, nil, onePatch("{}\n---\n"+good, api)},
		{"trailing newline", ruleList, nil, onePatch(good+"\n", api)},
		{"leading space", ruleList, nil, onePatch(" "+good, api)},
		{"trailing comment", ruleList, nil, onePatch(good+" # x", api)},
		{"same meaning, block YAML", ruleList, nil, onePatch("apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: api}\nspec: {template: {metadata: {annotations: {tagnudge.crackerjack.im/digests: \""+hash+"\"}}}}", api)},
		{"JSON6902 patch", ruleList, nil, onePatch(`[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":"evil"}]`, api)},
		{"strategic merge directive", ruleList, nil, onePatch(strings.Replace(good, `{"template"`, `{"$patch":"replace","template"`, 1), api)},
		{"sets the image too", ruleList, nil, onePatch(strings.Replace(good, `{"template":{`, `{"template":{"spec":{"containers":[{"name":"api","image":"evil"}]},`, 1), api)},
		{"sets replicas too", ruleList, nil, onePatch(strings.Replace(good, `"spec":{`, `"spec":{"replicas":0,`, 1), api)},
		{"second annotation", ruleList, nil, onePatch(strings.TrimSuffix(good, "}}}}}")+`,"evil":"x"}}}}}`, api)},
		{"other annotation", ruleList, nil, onePatch(strings.Replace(good, "tagnudge.crackerjack.im/digests", "container.apparmor.security.beta.kubernetes.io/api", 1), api)},
		{"annotation on the workload itself", ruleList, nil, onePatch(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","annotations":{"tagnudge.crackerjack.im/digests":"`+hash+`"}}}`, api)},
		{"fields smuggled between two hashes", ruleList, nil, onePatch(strings.TrimSuffix(good, "}}}}}")+`}},"replicas":0,"x":{"a":{"tagnudge.crackerjack.im/digests":"`+hash+`"}}}}}`, api)},
		{"duplicate key overriding spec", ruleList, nil, onePatch(strings.TrimSuffix(good, "}")+`,"spec":{"replicas":0}}`, api)},
		{"extra closing brace", ruleList, nil, onePatch(good+"}", api)},
		{"empty hash", ruleList, nil, onePatch(canonicalPatch("Deployment", "api", ""), api)},
		{"short hash", ruleList, nil, onePatch(canonicalPatch("Deployment", "api", "abc"), api)},
		{"long hash", ruleList, nil, onePatch(canonicalPatch("Deployment", "api", hash+"0"), api)},
		{"upper-case hash", ruleList, nil, onePatch(canonicalPatch("Deployment", "api", "0123456789ABCDEF"), api)},
		{"escape in hash", ruleList, nil, onePatch(canonicalPatch("Deployment", "api", `\u0061123456789`), api)},
		{"name breaks out of its string", ruleList, nil, onePatch(canonicalPatch("Deployment", `api"},"x":{"y":"z`, hash),
			obj{"kind": "Deployment", "name": `api"},"x":{"y":"z`})},

		// Post-renderers that are not tagnudge's.
		{"replaces a person's post-renderers", ruleForeign, foreign, withGood(nil, nil)},
		{"replaces them by forced apply", ruleForeign, foreign, patchWith(types.ApplyPatchType, obj{"spec": obj{"postRenderers": renderers(goodEntry())}})},
		{"replaces a person's empty list", ruleForeign, setRenderers([]any{}), withGood(nil, nil)},
		{"drops a person's entry beside tagnudge's", ruleForeign, mixed, withGood(nil, nil)},
		{"appends to a person's post-renderers", ruleList, foreign, patchWith(types.JSONPatchType, []any{
			obj{"op": "add", "path": "/spec/postRenderers/-", "value": renderers(goodEntry())[0]}})},

		// Field ownership, on a release that is already nudged.
		{"forges an owner of values, whose next apply would delete them", ruleOwners, nudged,
			owners(func(e []any) []any { return append(e, owner("flux-apply", "Apply", obj{"f:values": obj{}})) })},
		{"claims values for tagnudge itself", ruleOwners, nudged, owners(func(e []any) []any {
			return append(e, owner(nudge.FieldManager, "Apply", obj{"f:postRenderers": obj{}, "f:values": obj{}}))
		})},
		{"widens another owner's entry", ruleOwners, nudged, owners(func(e []any) []any {
			e[0].(obj)["fieldsV1"].(obj)["f:spec"].(obj)["f:upgrade"] = obj{}
			return e
		})},
		{"renames another owner", ruleOwners, nudged, owners(func(e []any) []any {
			e[0].(obj)["manager"] = "someone"
			return e
		})},
		{"drops another owner", ruleOwners, nudged, owners(func([]any) []any {
			return []any{owner(nudge.FieldManager, "Apply", obj{"f:postRenderers": obj{}})}
		})},
		{"second own entry for a subresource, which would block the next apply", ruleOwners, realNudge, owners(func(e []any) []any {
			return append(e, ownEntry("subresource", "status"))
		})},
		{"own entry for a subresource instead of the real one", ruleOwners, nudged, owners(func(e []any) []any {
			return append(e, ownEntry("subresource", "status"))
		})},
		{"second own entry, as an update", ruleOwners, realNudge, owners(func(e []any) []any {
			return append(e, ownEntry("operation", "Update"))
		})},
		{"own entry as an update instead of the real one", ruleOwners, nudged, owners(func(e []any) []any {
			return append(e, ownEntry("operation", "Update"))
		})},
		{"own entry for another API version", ruleOwners, realNudge, owners(func(e []any) []any {
			return append(e, ownEntry("apiVersion", "helm.toolkit.fluxcd.io/"+oldVersion))
		})},
		{"nudges by merge patch, which would block the next apply", ruleOwners, nil, withGood(nil, nil)},
		{"nudges under another manager's name", ruleOwners, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			body, err := nudge.ApplyBody(nudge.HelmReleaseGVR, nudgePlan(name, policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}))
			if err != nil {
				return err
			}
			_, err = hrs(d).Patch(ctx, name, types.ApplyPatchType, body, metav1.PatchOptions{DryRun: dryRun, FieldManager: "flux-apply"})
			return err
		}},

		// The API server adds a "before-first-apply" entry for everything the
		// release already has. README, Troubleshooting, has the way out.
		{"first nudge on a release without managedFields", ruleOwners, noOwners, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			_, err := (&nudge.Client{Dynamic: d, DryRun: dryRun != nil}).Apply(ctx, nudgePlan(name, policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash}))
			return err
		}},

		// The same legitimate nudge through another served version.
		{"other API version", ruleVersion, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			gvr := nudge.HelmReleaseGVR
			gvr.Version = oldVersion
			raw, err := json.Marshal(obj{"spec": obj{"postRenderers": renderers(goodEntry())}})
			if err != nil {
				return err
			}
			_, err = d.Resource(gvr).Namespace(ns).Patch(ctx, name, types.MergePatchType, raw,
				metav1.PatchOptions{DryRun: dryRun, FieldManager: nudge.FieldManager})
			return err
		}},

		// Other verbs, with RBAC out of the way.
		{"status", ruleVerb, nil, patchWith(types.MergePatchType, obj{"status": obj{"failures": 1}}, "status")},
		{"delete", ruleVerb, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			return hrs(d).Delete(ctx, name, metav1.DeleteOptions{DryRun: dryRun})
		}},
		{"deletecollection", ruleVerb, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			return hrs(d).DeleteCollection(ctx, metav1.DeleteOptions{DryRun: dryRun}, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
		}},
		{"create", ruleVerb, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			_, err := hrs(d).Create(ctx, release(name+"-new"), metav1.CreateOptions{DryRun: dryRun})
			return err
		}},
		{"create by apply", ruleVerb, nil, func(ctx context.Context, d dynamic.Interface, name string, dryRun []string) error {
			return patchWith(types.ApplyPatchType, obj{"spec": obj{"interval": "1m",
				"chartRef": obj{"kind": "OCIRepository", "name": "x"}}})(ctx, d, name+"-new", dryRun)
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("denied-%d", i)
			c.create(t, name, tc.seed)
			before, err := hrs(c.admin).Get(t.Context(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := before.GetLabels()[nudgeFirst]; ok {
				cl := &nudge.Client{Dynamic: c.tagnudge}
				if _, err := cl.Apply(t.Context(), nudgePlan(name, policy.WorkloadNudge{Kind: "Deployment", Name: "api", Digests: hash})); err != nil {
					t.Fatal(err)
				}
				if before, err = hrs(c.admin).Get(t.Context(), name, metav1.GetOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if _, ok := before.GetLabels()[clearOwners]; ok {
				if before = c.dropOwners(t, name); len(before.GetManagedFields()) != 0 {
					t.Fatalf("managedFields not cleared: %v", before.GetManagedFields())
				}
			}
			// Control: the same write is valid and allowed for anyone else, so
			// the denial below can only come from the policy.
			if err := tc.do(t.Context(), c.other, name, []string{"All"}); err != nil {
				t.Fatalf("control write by another cluster-admin failed: %v", err)
			}
			if err := tc.do(t.Context(), c.tagnudge, name, nil); !deniedByPolicy(err) {
				t.Errorf("not denied by the policy: %v", err)
			} else if !strings.Contains(err.Error(), tc.rule) {
				t.Errorf("denied by another rule than %q: %v", tc.rule, err)
			}
			after, err := hrs(c.admin).Get(t.Context(), name, metav1.GetOptions{})
			if err != nil || after.GetResourceVersion() != before.GetResourceVersion() {
				t.Errorf("release changed (err %v)", err)
			}
		})
	}
}
