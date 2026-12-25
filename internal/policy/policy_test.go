package policy

import (
	"errors"
	"testing"

	"github.com/postmaxin/tagnudge/internal/imageref"
	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

const own = "oci.crackerjack.net"

var (
	relA = inventory.ReleaseRef{Namespace: "flux-system", Name: "findster"}
	relB = inventory.ReleaseRef{Namespace: "flux-system", Name: "authentik"}
)

func st(ref inventory.ReleaseRef, kind, name, image, digest string) sweep.ImageStatus {
	r, _, _ := imageref.Parse(image)
	rr := ref
	return sweep.ImageStatus{
		Workload: inventory.Workload{Namespace: "ns", Kind: kind, Name: name, Release: &rr},
		Image:    image, Ref: r, Digest: digest,
	}
}

func snapOf(sts ...sweep.ImageStatus) sweep.Snapshot {
	snap := sweep.Snapshot{Statuses: sts}
	seen := map[string]bool{}
	for _, s := range sts {
		if !seen[s.Workload.ID()] {
			seen[s.Workload.ID()] = true
			snap.Workloads = append(snap.Workloads, s.Workload)
		}
	}
	return snap
}

func enabled(ref inventory.ReleaseRef, extra string) Release {
	a := map[string]string{EnabledAnnotation: "true"}
	if extra != "" {
		a[ExtraAnnotation] = extra
	}
	return Release{Ref: ref, Annotations: a}
}

func TestNotOptedInIsNeverPlanned(t *testing.T) {
	snap := snapOf(st(relB, "Deployment", "server", own+"/x:meky", "sha256:1"))
	for _, ann := range []map[string]string{nil, {EnabledAnnotation: "false"}, {EnabledAnnotation: "yes"}, {ExtraAnnotation: own}} {
		if plans := Build(snap, []Release{{Ref: relB, Annotations: ann}}, own); len(plans) != 0 {
			t.Errorf("annotations %v planned: %+v", ann, plans)
		}
	}
}

func TestOnlyOwnRegistryByDefault(t *testing.T) {
	snap := snapOf(
		st(relA, "Deployment", "api", own+"/findster/api:meky", "sha256:1"),
		st(relA, "Deployment", "api", "redis:7", "sha256:2"),
		st(relA, "Deployment", "cache", "redis:7", "sha256:2"),
	)
	plans := Build(snap, []Release{enabled(relA, "")}, own)
	if len(plans) != 1 || plans[0].Skip != "" || len(plans[0].Workloads) != 1 || plans[0].Workloads[0].Name != "api" {
		t.Fatalf("plans = %+v (the redis-only workload must not be nudged)", plans)
	}
}

func TestDigestsOnlyChangeWithInScopeDigests(t *testing.T) {
	build := func(own1, redis string) string {
		snap := snapOf(
			st(relA, "Deployment", "api", own+"/findster/api:meky", own1),
			st(relA, "Deployment", "api", "redis:7", redis),
		)
		return Build(snap, []Release{enabled(relA, "")}, own)[0].Workloads[0].Digests
	}
	base := build("sha256:1", "sha256:r1")
	if got := build("sha256:1", "sha256:r2"); got != base {
		t.Error("an out-of-scope sidecar tag moving must not change the value")
	}
	if got := build("sha256:2", "sha256:r1"); got == base {
		t.Error("an in-scope digest moving must change the value")
	}
	if got := build("sha256:1", "sha256:r1"); got != base {
		t.Error("value must be stable for unchanged digests")
	}
}

func TestExtraImagesAnnotation(t *testing.T) {
	snap := snapOf(
		st(relA, "StatefulSet", "db", "index.docker.io/library/postgres:16", "sha256:1"),
		st(relA, "Deployment", "other", "ghcr.io/z/q:1", "sha256:3"),
	)
	plans := Build(snap, []Release{enabled(relA, " index.docker.io/library/postgres , ")}, own)
	if len(plans) != 1 || len(plans[0].Workloads) != 1 || plans[0].Workloads[0].Kind != "StatefulSet" {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestUnresolvedInScopeImageSkipsWholeRelease(t *testing.T) {
	bad := st(relA, "Deployment", "api", own+"/findster/api:meky", "")
	bad.Err = errors.New("timeout")
	snap := snapOf(bad, st(relA, "Deployment", "web", own+"/findster/web:meky", "sha256:9"))
	plans := Build(snap, []Release{enabled(relA, "")}, own)
	if len(plans) != 1 || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestUnresolvedOutOfScopeImageDoesNotBlock(t *testing.T) {
	bad := st(relA, "Deployment", "api", "redis:7", "")
	bad.Err = errors.New("timeout")
	snap := snapOf(bad, st(relA, "Deployment", "api", own+"/findster/api:meky", "sha256:1"))
	plans := Build(snap, []Release{enabled(relA, "")}, own)
	if len(plans) != 1 || plans[0].Skip != "" {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestPlansAreSortedAndNoInScopeMeansNoPlan(t *testing.T) {
	snap := snapOf(
		st(relA, "Deployment", "api", own+"/a:meky", "sha256:1"),
		st(relB, "Deployment", "srv", own+"/b:meky", "sha256:2"),
	)
	plans := Build(snap, []Release{enabled(relA, ""), enabled(relB, "")}, own)
	if len(plans) != 2 || plans[0].Release != relB || plans[1].Release != relA {
		t.Fatalf("plans = %+v", plans)
	}
	only3rd := snapOf(st(relA, "Deployment", "api", "redis:7", "sha256:1"))
	if plans := Build(only3rd, []Release{enabled(relA, "")}, own); len(plans) != 0 {
		t.Errorf("no in-scope images must not plan: %+v", plans)
	}
}

func TestSameNameInTwoNamespacesSkipsRelease(t *testing.T) {
	a := st(relA, "Deployment", "api", own+"/a:meky", "sha256:1")
	b := st(relA, "Deployment", "api", "redis:7", "sha256:2")
	b.Workload.Namespace = "other"
	plans := Build(snapOf(a, b), []Release{enabled(relA, "")}, own)
	if len(plans) != 1 || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestSameDigestUnderADifferentTagKeepsTheValue(t *testing.T) {
	build := func(image string) string {
		return Build(snapOf(st(relA, "Deployment", "api", image, "sha256:1")), []Release{enabled(relA, "")}, own)[0].Workloads[0].Digests
	}
	if build(own+"/api:meky") != build(own+"/api:stable") {
		t.Error("retagging to the same digest must not change the value (it would roll pods)")
	}
}

func TestUnparseableInScopeImageSkipsRelease(t *testing.T) {
	snap := snapOf(st(relA, "Deployment", "web", own+"/findster/web:meky", "sha256:9"))
	snap.Workloads[0].Images = []string{own + "/findster/web:meky", own + "/Bad Image!"}
	snap.ParseFailed = map[string]error{own + "/Bad Image!": errors.New("bad")}
	plans := Build(snap, []Release{enabled(relA, "")}, own)
	if len(plans) != 1 || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
	// Out of scope: does not block.
	snap.Workloads[0].Images = []string{own + "/findster/web:meky", "Not A Ref!"}
	snap.ParseFailed = map[string]error{"Not A Ref!": errors.New("bad")}
	if plans := Build(snap, []Release{enabled(relA, "")}, own); len(plans) != 1 || plans[0].Skip != "" {
		t.Fatalf("out-of-scope parse failure blocked: %+v", plans)
	}
}

func TestMalformedReferenceUnderARepositoryPrefixIsInScope(t *testing.T) {
	scope := []string{"oci.crackerjack.net", "ghcr.io/team/api"}
	for img, want := range map[string]bool{
		"ghcr.io/team/api:bad tag":      true,
		"ghcr.io/team/api@sha256:short": true,
		"ghcr.io/team/api/sub:bad tag":  true,
		"ghcr.io/team/api-worker:bad t": false,
		"oci.crackerjack.net:x/a":       false,
	} {
		if got := rawInScope(img, scope); got != want {
			t.Errorf("rawInScope(%q) = %v", img, got)
		}
	}
}
