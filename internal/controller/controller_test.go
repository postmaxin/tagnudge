package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/metrics"
	"github.com/postmaxin/tagnudge/internal/nudge"
	"github.com/postmaxin/tagnudge/internal/policy"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

type lister struct {
	ws  []inventory.Workload
	err error
}

func (l *lister) List(context.Context) ([]inventory.Workload, error) { return l.ws, l.err }

type resolver map[string]string

func (r resolver) Digest(_ context.Context, ref string) (string, error) {
	if d, ok := r[ref]; ok {
		return d, nil
	}
	return "", errors.New("unknown " + ref)
}

type releases struct {
	list     []policy.Release
	listErr  error
	applied  []policy.Plan
	applyErr map[string]error
	changes  []policy.Change
}

func (r *releases) Releases(context.Context) ([]policy.Release, error) { return r.list, r.listErr }
func (r *releases) Apply(_ context.Context, p policy.Plan) ([]policy.Change, error) {
	r.applied = append(r.applied, p)
	return r.changes, r.applyErr[p.Release.Name]
}

var lastReg *prometheus.Registry

func setup(ws []inventory.Workload, res resolver, rel *releases) (*Controller, *prometheus.CounterVec) {
	reg := prometheus.NewRegistry()
	lastReg = reg
	nr := NewNudgeResult(reg)
	return &Controller{
		Sweeper:     &sweep.Sweeper{Lister: &lister{ws: ws}, Resolver: res},
		Metrics:     metrics.New(reg),
		Releases:    rel,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		NudgeResult: nr,
	}, nr
}

func wl(name, rel, image string) inventory.Workload {
	return inventory.Workload{Namespace: "ns", Kind: "Deployment", Name: name, Images: []string{image},
		Running: map[string][]string{image: {"sha256:1"}},
		Release: &inventory.ReleaseRef{Namespace: "flux-system", Name: rel}}
}

func optIn(name string) policy.Release {
	return policy.Release{Ref: inventory.ReleaseRef{Namespace: "flux-system", Name: name},
		Annotations: map[string]string{policy.EnabledAnnotation: "true"}}
}

func TestRunNudgesOnlyOptedInReleasesAndReportsAll(t *testing.T) {
	ws := []inventory.Workload{
		wl("api", "shop", "registry.example.com/shop/api:main"),
		wl("server", "blog", "ghcr.io/example/server:1.2"),
	}
	res := resolver{"registry.example.com/shop/api:main": "sha256:1", "ghcr.io/example/server:1.2": "sha256:2"}
	rel := &releases{list: []policy.Release{optIn("shop"), {Ref: inventory.ReleaseRef{Namespace: "flux-system", Name: "blog"}}}}
	c, nr := setup(ws, res, rel)
	if err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rel.applied) != 1 || rel.applied[0].Release.Name != "shop" {
		t.Fatalf("applied = %+v", rel.applied)
	}
	if got := testutil.ToFloat64(nr.WithLabelValues("flux-system", "shop", "applied")); got != 1 {
		t.Errorf("applied counter = %v", got)
	}
	// Non-opted-in release still shows up in the staleness metrics.
	if n, err := testutil.GatherAndCount(lastReg, "tagnudge_image_outdated"); err != nil || n != 2 {
		t.Errorf("outdated series = %d, want both workloads", n)
	}
}

func TestRunReassertsEverySweepWithStableValue(t *testing.T) {
	ws := []inventory.Workload{wl("api", "shop", "registry.example.com/shop/api:main")}
	rel := &releases{list: []policy.Release{optIn("shop")}}
	c, _ := setup(ws, resolver{"registry.example.com/shop/api:main": "sha256:1"}, rel)
	for i := 0; i < 3; i++ {
		if err := c.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(rel.applied) != 3 {
		t.Fatalf("applies = %d, want one per sweep", len(rel.applied))
	}
	if rel.applied[0].Workloads[0].Digests != rel.applied[2].Workloads[0].Digests {
		t.Error("value changed without the digest changing: would roll pods every sweep")
	}
}

func TestRunConflictAndErrorAreCountedNotFatal(t *testing.T) {
	ws := []inventory.Workload{
		wl("a", "one", "registry.example.com/a:main"),
		wl("b", "two", "registry.example.com/b:main"),
		wl("c", "three", "registry.example.com/c:main"),
	}
	res := resolver{"registry.example.com/a:main": "sha256:1", "registry.example.com/b:main": "sha256:2"}
	rel := &releases{
		list:     []policy.Release{optIn("one"), optIn("two"), optIn("three")},
		applyErr: map[string]error{"one": nudge.ErrConflict, "two": errors.New("boom")},
	}
	c, nr := setup(ws, res, rel)
	if err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for rname, result := range map[string]string{"one": "conflict", "two": "error", "three": "skipped"} {
		if got := testutil.ToFloat64(nr.WithLabelValues("flux-system", rname, result)); got != 1 {
			t.Errorf("%s %s = %v", rname, result, got)
		}
	}
	for _, p := range rel.applied {
		if p.Release.Name == "three" {
			t.Error("a release with an unresolvable in-scope image must not be applied")
		}
	}
}

func TestRunSweepFailureIsReturned(t *testing.T) {
	c, _ := setup(nil, resolver{}, &releases{})
	c.Sweeper.Lister = &lister{err: errors.New("api down")}
	if err := c.Run(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

func TestRunReleaseListFailureIsAFailedSweep(t *testing.T) {
	image := "registry.example.com/a:main"
	c, _ := setup([]inventory.Workload{wl("a", "one", image)}, resolver{image: "sha256:1"},
		&releases{listErr: errors.New("no such resource")})
	if err := c.Run(context.Background()); err == nil {
		t.Fatal("want error")
	}
	want := `
# HELP tagnudge_last_sweep_timestamp_seconds Unix time of the last completed sweep.
# TYPE tagnudge_last_sweep_timestamp_seconds gauge
tagnudge_last_sweep_timestamp_seconds 0
# HELP tagnudge_sweep_failures_total Sweeps that failed outright (could not list workloads or HelmReleases).
# TYPE tagnudge_sweep_failures_total counter
tagnudge_sweep_failures_total 1
`
	if err := testutil.GatherAndCompare(lastReg, strings.NewReader(want),
		"tagnudge_last_sweep_timestamp_seconds", "tagnudge_sweep_failures_total"); err != nil {
		t.Error(err)
	}
	c.Releases = &releases{}
	if err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	mfs, _ := lastReg.Gather()
	for _, mf := range mfs {
		if mf.GetName() == "tagnudge_last_sweep_timestamp_seconds" && mf.GetMetric()[0].GetGauge().GetValue() == 0 {
			t.Error("a good sweep must set the time")
		}
	}
}

func TestRunCountsOnlyRealChanges(t *testing.T) {
	ws := []inventory.Workload{wl("api", "shop", "registry.example.com/shop/api:main")}
	rel := &releases{list: []policy.Release{optIn("shop")}}
	c, nr := setup(ws, resolver{"registry.example.com/shop/api:main": "sha256:1"}, rel)
	c.Changes = NewChanges(prometheus.NewRegistry())
	var logs strings.Builder
	c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	run := func() {
		t.Helper()
		if err := c.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	changed := func() float64 { return testutil.ToFloat64(c.Changes.WithLabelValues("flux-system", "shop")) }

	rel.changes = []policy.Change{{Workload: "Deployment/api", From: "aaa", To: "bbb"}}
	run()
	rel.changes = nil
	run()
	if got := changed(); got != 1 {
		t.Errorf("changes = %v after one change and one no-op", got)
	}
	if got := testutil.ToFloat64(nr.WithLabelValues("flux-system", "shop", "applied")); got != 2 {
		t.Errorf("applied = %v", got)
	}
	want := `msg="tagnudge changed release" release=flux-system/shop workload=Deployment/api from=aaa to=bbb`
	if !strings.Contains(logs.String(), want) {
		t.Errorf("logs = %s", logs.String())
	}

	c.DryRun = true
	rel.changes = []policy.Change{{Workload: "Deployment/api", To: "bbb"}}
	logs.Reset()
	run()
	if got := changed(); got != 1 {
		t.Errorf("dry run was counted: %v", got)
	}
	if !strings.Contains(logs.String(), "would change") || !strings.Contains(logs.String(), "from=none") {
		t.Errorf("logs = %s", logs.String())
	}
}

func TestRunSkipsAReleaseThatMayNotPullTheNewImage(t *testing.T) {
	const own, hub = "registry.example.com/shop/api:main", "redis:7"
	w := wl("api", "shop", own)
	w.Images = append(w.Images, hub)
	res := resolver{own: "sha256:1", "index.docker.io/library/redis:7": "sha256:2"}

	narrowed := optIn("shop")
	narrowed.Annotations[policy.ImagesAnnotation] = "registry.example.com"

	// An out-of-scope image may be cached; it never triggers a nudge.
	w.NotAlwaysPulled = map[string]bool{hub: true}
	rel := &releases{list: []policy.Release{narrowed}}
	c, _ := setup([]inventory.Workload{w}, res, rel)
	if err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rel.applied) != 1 {
		t.Fatalf("applied = %+v", rel.applied)
	}

	w.NotAlwaysPulled = map[string]bool{own: true}
	rel.applied = nil
	c, nr := setup([]inventory.Workload{w}, res, rel)
	var logs strings.Builder
	c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rel.applied) != 0 {
		t.Errorf("applied = %+v", rel.applied)
	}
	if got := testutil.ToFloat64(nr.WithLabelValues("flux-system", "shop", "skipped_pull_policy")); got != 1 {
		t.Errorf("skipped_pull_policy = %v", got)
	}
	if !strings.Contains(logs.String(), "imagePullPolicy: Always") || !strings.Contains(logs.String(), own) ||
		!strings.Contains(logs.String(), policy.ImagesAnnotation) {
		t.Errorf("logs = %s", logs.String())
	}
}

func TestRunReportsABlankImagesAnnotation(t *testing.T) {
	const img = "registry.example.com/shop/api:main"
	blank := optIn("shop")
	blank.Annotations[policy.ImagesAnnotation] = " , "
	rel := &releases{list: []policy.Release{blank}}
	c, nr := setup([]inventory.Workload{wl("api", "shop", img)}, resolver{img: "sha256:1"}, rel)
	var logs strings.Builder
	c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if err := c.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rel.applied) != 0 {
		t.Errorf("applied = %+v", rel.applied)
	}
	if got := testutil.ToFloat64(nr.WithLabelValues("flux-system", "shop", "skipped_no_images")); got != 1 {
		t.Errorf("skipped_no_images = %v", got)
	}
	if !strings.Contains(logs.String(), policy.ImagesAnnotation) {
		t.Errorf("logs = %s", logs.String())
	}
}
