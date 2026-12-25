//go:build envtest

// Tests against a real API server with the HelmRelease CRD (helm-controller
// v1.6.4, testdata/). Run with:
//
//	KUBEBUILDER_ASSETS=$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use 1.37.x -p path) \
//	  go test -tags envtest ./...
package nudge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/policy"
)

type cluster struct {
	t       *testing.T
	client  *Client
	kubectl func(args ...string)
}

func startCluster(t *testing.T) *cluster {
	t.Helper()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"testdata"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest (is KUBEBUILDER_ASSETS set?): %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Logf("stop envtest: %v", err)
		}
	})
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	user, err := env.AddUser(envtest.User{Name: "init-script", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kc, err := user.Kubectl()
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, client: &Client{Dynamic: dyn}}
	// c.t is the running subtest's: FailNow on the parent from a subtest would
	// stop the remaining scenarios.
	c.kubectl = func(args ...string) {
		c.t.Helper()
		if _, stderr, err := kc.Run(args...); err != nil {
			msg := ""
			if stderr != nil {
				b := new(strings.Builder)
				_, _ = fmt.Fprint(b, stderr)
				msg = b.String()
			}
			c.t.Fatalf("kubectl %v: %v: %s", args, err, msg)
		}
	}
	return c
}

// apply is a client-side kubectl apply, as kubesubst apply does it.
func (c *cluster) apply(name, interval, extraSpec string) {
	c.t.Helper()
	manifest := fmt.Sprintf(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: %s
  namespace: default
spec:
  interval: %s
  chartRef: {kind: OCIRepository, name: chart}
%s`, name, interval, extraSpec)
	path := filepath.Join(c.t.TempDir(), "hr.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		c.t.Fatal(err)
	}
	c.kubectl("apply", "-f", path)
}

func (c *cluster) get(name string) *unstructured.Unstructured {
	c.t.Helper()
	u, err := c.client.Dynamic.Resource(HelmReleaseGVR).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	return u
}

func (c *cluster) postRenderers(name string) []any {
	c.t.Helper()
	l, _, err := unstructured.NestedSlice(c.get(name).Object, "spec", "postRenderers")
	if err != nil {
		c.t.Fatal(err)
	}
	return l
}

func nudgePlan(name, digests string) policy.Plan {
	return policy.Plan{
		Release:   inventory.ReleaseRef{Namespace: "default", Name: name},
		Workloads: []policy.WorkloadNudge{{Kind: "Deployment", Name: "api", Digests: digests}},
	}
}

// listed fills in the plan what a pass reads from the release list.
func (c *cluster) listed(plan policy.Plan) policy.Plan {
	c.t.Helper()
	releases, err := c.client.Releases(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	for _, r := range releases {
		if r.Ref == plan.Release {
			plan.Generation, plan.Previous = r.Generation, r.Digests
		}
	}
	return plan
}

const ownPostRenderers = `  postRenderers:
    - kustomize:
        patches:
          - target: {kind: Deployment}
            patch: '[{"op": "add", "path": "/metadata/labels/own", "value": "x"}]'
`

func TestAgainstAPIServer(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	// apply lists the release first, as a pass does, then applies.
	apply := func(plan policy.Plan) []policy.Change {
		c.t.Helper()
		changed, err := c.client.Apply(ctx, c.listed(plan))
		if err != nil {
			c.t.Fatal(err)
		}
		return changed
	}

	t.Run("applying twice leaves the generation unchanged", func(t *testing.T) {
		c.t = t
		c.apply("twice", "5m", "")
		want := []policy.Change{{Workload: "Deployment/api", To: "aaa"}}
		if got := apply(nudgePlan("twice", "aaa")); !slices.Equal(got, want) {
			t.Errorf("first apply changed %v", got)
		}
		first := c.get("twice").GetGeneration()
		if got := apply(nudgePlan("twice", "aaa")); len(got) != 0 {
			t.Errorf("identical apply reports %v", got)
		}
		if got := c.get("twice").GetGeneration(); got != first {
			t.Errorf("generation %d -> %d on an identical apply", first, got)
		}
		want = []policy.Change{{Workload: "Deployment/api", From: "aaa", To: "bbb"}}
		if got := apply(nudgePlan("twice", "bbb")); !slices.Equal(got, want) {
			t.Errorf("new hash reports %v", got)
		}
	})

	t.Run("a dry run reports what would change and persists nothing", func(t *testing.T) {
		c.t = t
		c.apply("dry", "5m", "")
		c.client.DryRun = true
		defer func() { c.client.DryRun = false }()
		for range 2 {
			if got := apply(nudgePlan("dry", "aaa")); len(got) != 1 {
				t.Errorf("dry run reports %v", got)
			}
		}
		if got := c.postRenderers("dry"); len(got) != 0 {
			t.Errorf("persisted %v", got)
		}
	})

	t.Run("a client-side apply without postRenderers keeps the list", func(t *testing.T) {
		c.t = t
		c.apply("kept", "5m", "")
		apply(nudgePlan("kept", "aaa"))
		before := c.postRenderers("kept")
		c.apply("kept", "10m", "") // a real change, so kubectl patches
		if got, _, _ := unstructured.NestedString(c.get("kept").Object, "spec", "interval"); got != "10m" {
			t.Fatalf("interval = %q: the re-apply did not happen", got)
		}
		after := c.postRenderers("kept")
		if len(before) != 1 || fmt.Sprint(before) != fmt.Sprint(after) {
			t.Errorf("postRenderers %v -> %v", before, after)
		}
	})

	t.Run("a manifest with its own postRenderers conflicts", func(t *testing.T) {
		c.t = t
		c.apply("own", "5m", ownPostRenderers)
		before := c.postRenderers("own")
		if _, err := c.client.Apply(ctx, nudgePlan("own", "aaa")); !errors.Is(err, ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
		if after := c.postRenderers("own"); fmt.Sprint(before) != fmt.Sprint(after) {
			t.Errorf("a conflicting apply changed the list: %v -> %v", before, after)
		}
	})

	t.Run("a manifest that gains postRenderers takes the list over", func(t *testing.T) {
		c.t = t
		c.apply("gains", "5m", "")
		apply(nudgePlan("gains", "aaa"))
		c.apply("gains", "5m", ownPostRenderers)
		if _, err := c.client.Apply(ctx, nudgePlan("gains", "aaa")); !errors.Is(err, ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("opting out: a JSON patch removes the list", func(t *testing.T) {
		c.t = t
		c.apply("optout", "5m", "")
		apply(nudgePlan("optout", "aaa"))
		c.kubectl("-n", "default", "patch", "helmrelease", "optout", "--type=json",
			`-p=[{"op":"remove","path":"/spec/postRenderers"}]`)
		if got := c.postRenderers("optout"); len(got) != 0 {
			t.Errorf("postRenderers = %v", got)
		}
	})
}
