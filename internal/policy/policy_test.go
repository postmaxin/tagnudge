package policy

import (
	"errors"
	"strings"
	"testing"

	"github.com/postmaxin/tagnudge/internal/imageref"
	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

const own = "registry.example.com"

var (
	relA = inventory.ReleaseRef{Namespace: "flux-system", Name: "shop"}
	relB = inventory.ReleaseRef{Namespace: "flux-system", Name: "blog"}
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

// enabled opts ref in. images, if given, is the images annotation.
func enabled(ref inventory.ReleaseRef, images ...string) Release {
	a := map[string]string{EnabledAnnotation: "true"}
	if len(images) > 0 {
		a[ImagesAnnotation] = images[0]
	}
	return Release{Ref: ref, Annotations: a}
}

func TestNotOptedInIsNeverPlanned(t *testing.T) {
	snap := snapOf(st(relB, "Deployment", "server", own+"/x:main", "sha256:1"))
	for _, ann := range []map[string]string{nil, {EnabledAnnotation: "false"}, {EnabledAnnotation: "yes"}, {ImagesAnnotation: own}} {
		if plans := Build(snap, []Release{{Ref: relB, Annotations: ann}}); len(plans) != 0 {
			t.Errorf("annotations %v planned: %+v", ann, plans)
		}
	}
}

func TestEveryFloatingTagIsInScopeByDefault(t *testing.T) {
	snap := snapOf(
		st(relA, "Deployment", "api", own+"/shop/api:main", "sha256:1"),
		st(relA, "Deployment", "cache", "redis:7", "sha256:2"),
		st(relA, "StatefulSet", "db", "ghcr.io/example/db:16", "sha256:3"),
	)
	plans := Build(snap, []Release{enabled(relA)})
	if len(plans) != 1 || plans[0].Skip != "" || len(plans[0].Workloads) != 3 {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestImagesAnnotationNarrows(t *testing.T) {
	snap := snapOf(
		st(relA, "StatefulSet", "db", "postgres:16", "sha256:1"),
		st(relA, "Deployment", "api", own+"/shop/api:main", "sha256:2"),
		st(relA, "Deployment", "other", "ghcr.io/z/q:1", "sha256:3"),
	)
	plans := Build(snap, []Release{enabled(relA, " index.docker.io/library/postgres , "+own+"/ ")})
	if len(plans) != 1 || plans[0].Skip != "" || len(plans[0].Workloads) != 2 ||
		plans[0].Workloads[0].Name != "api" || plans[0].Workloads[1].Name != "db" {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestBlankImagesAnnotationMatchesNothingAndIsReported(t *testing.T) {
	snap := snapOf(st(relA, "Deployment", "api", own+"/shop/api:main", "sha256:1"))
	for _, images := range []string{"", "  ", ",", " , ,", "/"} {
		for name, s := range map[string]sweep.Snapshot{"with images": snap, "without workloads": {}} {
			plans := Build(s, []Release{enabled(relA, images)})
			if len(plans) != 1 || !plans[0].SkipNoImages || !strings.Contains(plans[0].Skip, ImagesAnnotation) || len(plans[0].Workloads) != 0 {
				t.Errorf("images=%q %s: plans = %+v", images, name, plans)
			}
		}
	}
}

func TestPinnedImagesAreIgnored(t *testing.T) {
	const pinned = "redis@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	w := inventory.Workload{Namespace: "ns", Kind: "Deployment", Name: "cache", Release: &relA,
		Images: []string{pinned}, NotAlwaysPulled: map[string]bool{pinned: true}}
	// The sweep gives a pinned image no status and no parse failure.
	api := st(relA, "Deployment", "api", own+"/shop/api:main", "sha256:1")
	snap := snapOf(api)
	snap.Workloads = append(snap.Workloads, w)
	plans := Build(snap, []Release{enabled(relA)})
	if len(plans) != 1 || plans[0].Skip != "" || len(plans[0].Workloads) != 1 || plans[0].Workloads[0].Name != "api" {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestDigestsOnlyChangeWithInScopeDigests(t *testing.T) {
	build := func(own1, redis string) string {
		snap := snapOf(
			st(relA, "Deployment", "api", own+"/shop/api:main", own1),
			st(relA, "Deployment", "api", "redis:7", redis),
		)
		return Build(snap, []Release{enabled(relA, own)})[0].Workloads[0].Digests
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

func TestUnresolvedInScopeImageSkipsWholeRelease(t *testing.T) {
	bad := st(relA, "Deployment", "api", own+"/shop/api:main", "")
	bad.Err = errors.New("timeout")
	snap := snapOf(bad, st(relA, "Deployment", "web", own+"/shop/web:main", "sha256:9"))
	plans := Build(snap, []Release{enabled(relA, own)})
	if len(plans) != 1 || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestUnresolvedOutOfScopeImageDoesNotBlock(t *testing.T) {
	bad := st(relA, "Deployment", "api", "redis:7", "")
	bad.Err = errors.New("timeout")
	snap := snapOf(bad, st(relA, "Deployment", "api", own+"/shop/api:main", "sha256:1"))
	plans := Build(snap, []Release{enabled(relA, own)})
	if len(plans) != 1 || plans[0].Skip != "" {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestPlansAreSorted(t *testing.T) {
	snap := snapOf(
		st(relA, "Deployment", "api", own+"/a:main", "sha256:1"),
		st(relB, "Deployment", "srv", own+"/b:main", "sha256:2"),
	)
	plans := Build(snap, []Release{enabled(relA, own), enabled(relB, own)})
	if len(plans) != 2 || plans[0].Release != relB || plans[1].Release != relA {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestNothingToFollowIsReported(t *testing.T) {
	redis := snapOf(st(relA, "Deployment", "api", "redis:7", "sha256:1"))
	pinned := snapOf(st(relA, "Deployment", "api", "redis:7", "sha256:1"))
	pinned.Statuses = nil // the sweep leaves digest-pinned images out
	all := Release{Ref: relA, Annotations: map[string]string{EnabledAnnotation: "true"}}
	for name, plans := range map[string][]Plan{
		"annotation matches nothing": Build(redis, []Release{enabled(relA, own)}),
		"only pinned images":         Build(pinned, []Release{all}),
	} {
		if len(plans) != 1 || !plans[0].SkipNoImages || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
			t.Errorf("%s: plans = %+v", name, plans)
		}
	}
	if plans := Build(sweep.Snapshot{}, []Release{enabled(relA, own)}); len(plans) != 0 {
		t.Errorf("a release without workloads must not plan: %+v", plans)
	}
}

func TestDockerHubNamesInTheImagesAnnotation(t *testing.T) {
	snap := snapOf(st(relA, "Deployment", "api", "redis:7", "sha256:1"))
	for prefix, want := range map[string]bool{
		"docker.io": true, "docker.io/": true, "docker.io/library/redis": true,
		"index.docker.io/library/redis": true, "docker.io/library/red": false, "docker.io.example.com": false,
	} {
		plans := Build(snap, []Release{enabled(relA, prefix)})
		if got := len(plans) == 1 && len(plans[0].Workloads) == 1; got != want {
			t.Errorf("%q follows redis:7 = %v, plans = %+v", prefix, got, plans)
		}
	}
	hub := enabled(relA, "docker.io").scope()
	for img, want := range map[string]bool{
		"redis:bad tag": true, "team/app:bad tag": true, "docker.io/team/app:bad tag": true,
		"localhost/app:bad tag": false, "reg:5000/app:bad tag": false,
	} {
		if got := hub.rawMatches(img); got != want {
			t.Errorf("rawMatches(%q) = %v", img, got)
		}
	}
}

func TestSameNameInTwoNamespacesSkipsRelease(t *testing.T) {
	a := st(relA, "Deployment", "api", own+"/a:main", "sha256:1")
	b := st(relA, "Deployment", "api", "redis:7", "sha256:2")
	b.Workload.Namespace = "other"
	plans := Build(snapOf(a, b), []Release{enabled(relA, own)})
	if len(plans) != 1 || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestSameDigestUnderADifferentTagKeepsTheValue(t *testing.T) {
	build := func(image string) string {
		return Build(snapOf(st(relA, "Deployment", "api", image, "sha256:1")), []Release{enabled(relA, own)})[0].Workloads[0].Digests
	}
	if build(own+"/api:main") != build(own+"/api:stable") {
		t.Error("retagging to the same digest must not change the value (it would roll pods)")
	}
}

func TestUnparseableInScopeImageSkipsRelease(t *testing.T) {
	snap := snapOf(st(relA, "Deployment", "web", own+"/shop/web:main", "sha256:9"))
	snap.Workloads[0].Images = []string{own + "/shop/web:main", own + "/Bad Image!"}
	snap.ParseFailed = map[string]error{own + "/Bad Image!": errors.New("bad")}
	plans := Build(snap, []Release{enabled(relA, own)})
	if len(plans) != 1 || plans[0].Skip == "" || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
	// Out of scope: does not block.
	snap.Workloads[0].Images = []string{own + "/shop/web:main", "Not A Ref!"}
	snap.ParseFailed = map[string]error{"Not A Ref!": errors.New("bad")}
	if plans := Build(snap, []Release{enabled(relA, own)}); len(plans) != 1 || plans[0].Skip != "" {
		t.Fatalf("out-of-scope parse failure blocked: %+v", plans)
	}
}

func TestAnyUnparseableImageSkipsAReleaseWithoutAnImagesAnnotation(t *testing.T) {
	snap := snapOf(st(relA, "Deployment", "web", own+"/shop/web:main", "sha256:9"))
	snap.Workloads[0].Images = []string{own + "/shop/web:main", "Not A Ref!"}
	snap.ParseFailed = map[string]error{"Not A Ref!": errors.New("bad")}
	plans := Build(snap, []Release{enabled(relA)})
	if len(plans) != 1 || !strings.Contains(plans[0].Skip, "Not A Ref!") || len(plans[0].Workloads) != 0 {
		t.Fatalf("plans = %+v", plans)
	}
}

func TestMalformedReferenceUnderARepositoryPrefixIsInScope(t *testing.T) {
	s := scope{prefixes: []string{"registry.example.com", "ghcr.io/team/api"}}
	for img, want := range map[string]bool{
		"ghcr.io/team/api:bad tag":      true,
		"ghcr.io/team/api@sha256:short": true,
		"ghcr.io/team/api/sub:bad tag":  true,
		"ghcr.io/team/api-worker:bad t": false,
		"registry.example.com:x/a":      false,
	} {
		if got := s.rawMatches(img); got != want {
			t.Errorf("rawMatches(%q) = %v", img, got)
		}
	}
}
