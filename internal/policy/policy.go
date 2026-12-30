// Package policy decides which workloads tagnudge may nudge and with what value.
package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"
	"strings"

	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

// Annotations on a HelmRelease.
const (
	// EnabledAnnotation opts the release in when its value is "true".
	EnabledAnnotation = "tagnudge.crackerjack.im/enabled"
	// ImagesAnnotation, if present, narrows the floating tags followed to those
	// under these registry hosts or repository prefixes (comma-separated).
	ImagesAnnotation = "tagnudge.crackerjack.im/images"
)

// Release is a HelmRelease as far as policy cares.
type Release struct {
	Ref         inventory.ReleaseRef
	Annotations map[string]string
	// Generation is metadata.generation as listed.
	Generation int64
	// Digests are the hashes tagnudge's patches on the release already carry,
	// by "Kind/name".
	Digests map[string]string
}

// Enabled reports whether the release opted in.
func (r Release) Enabled() bool { return r.Annotations[EnabledAnnotation] == "true" }

// scope is the set of images a release follows.
type scope struct {
	all      bool // no images annotation: every floating tag
	prefixes []string
}

// empty reports a scope that no image can be in.
func (s scope) empty() bool { return !s.all && len(s.prefixes) == 0 }

func (r Release) scope() scope {
	v, ok := r.Annotations[ImagesAnnotation]
	if !ok {
		return scope{all: true}
	}
	// A blank annotation must not widen to everything.
	var s scope
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSuffix(strings.TrimSpace(p), "/"); p != "" {
			s.prefixes = append(s.prefixes, hubHost(p))
		}
	}
	return s
}

// hubHost writes Docker Hub's host the way parsed references do.
func hubHost(s string) string {
	if s == "docker.io" || strings.HasPrefix(s, "docker.io/") {
		return "index." + s
	}
	return s
}

// WorkloadNudge is the value to assert on one workload's pod template.
type WorkloadNudge struct {
	Kind string
	Name string
	// Digests is the hash of the in-scope image digests of the workload. It
	// changes if and only if one of those digests changes (not when a tag name
	// changes while resolving to the same digest).
	Digests string
}

// Plan is what to assert on one opted-in release.
type Plan struct {
	Release   inventory.ReleaseRef
	Workloads []WorkloadNudge
	// Skip is non-empty when the release must be left alone this sweep, with
	// the reason. A skipped release is never partially applied: the patch list
	// is atomic, and dropping a workload's patch would remove its annotation
	// and roll its pods.
	Skip string
	// SkipPullPolicy marks a Skip caused by an in-scope container that does
	// not set imagePullPolicy: Always.
	SkipPullPolicy bool
	// SkipNoImages marks a Skip caused by there being no floating tag to follow.
	SkipNoImages bool
	// Generation and Previous are the release as it was listed, so that an
	// apply can tell whether it changed anything.
	Generation int64
	Previous   map[string]string
}

// Change is a hash that an apply changed on one workload. From is empty for a
// workload that had none, To for one whose patch was removed.
type Change struct {
	Workload string // "Kind/name"
	From, To string
}

// Build returns one Plan per enabled release, sorted by release. A release with
// nothing to follow gets a skipped one, so that a mistake in its annotation is
// reported. One that has no workloads (yet) gets none.
func Build(snap sweep.Snapshot, releases []Release) []Plan {
	byRelease := map[inventory.ReleaseRef][]sweep.ImageStatus{}
	workloads := map[inventory.ReleaseRef]map[string]inventory.Workload{}
	for _, w := range snap.Workloads {
		if w.Release == nil {
			continue
		}
		if workloads[*w.Release] == nil {
			workloads[*w.Release] = map[string]inventory.Workload{}
		}
		workloads[*w.Release][w.ID()] = w
	}
	for _, st := range snap.Statuses {
		if st.Workload.Release != nil {
			byRelease[*st.Workload.Release] = append(byRelease[*st.Workload.Release], st)
		}
	}

	var plans []Plan
	for _, rel := range releases {
		if !rel.Enabled() {
			continue
		}
		scope := rel.scope()
		if scope.empty() {
			plans = append(plans, Plan{Release: rel.Ref, SkipNoImages: true,
				Skip: "the " + ImagesAnnotation + " annotation is blank, so it matches no image; list registries or repositories in it, or remove it to follow every floating tag"})
			continue
		}
		perWorkload := map[string][]string{} // workload ID -> digests of its in-scope images
		skip := ""
		cached := "" // an in-scope image a node may not pull again
		// An in-scope image that does not parse is in no status, but acting on
		// the release without it would drop its workload's patch.
		for _, w := range workloads[rel.Ref] {
			for _, img := range w.Images {
				if snap.ParseFailed[img] != nil && scope.rawMatches(img) {
					skip = "cannot parse " + img + ": " + snap.ParseFailed[img].Error()
				}
			}
		}
		for _, st := range byRelease[rel.Ref] {
			if !scope.matches(st) {
				continue
			}
			// A rolled pod on a node that has the old image would keep running
			// it, and the hash would not change again to retry.
			if st.Workload.NotAlwaysPulled[st.Image] {
				cached = st.Workload.ID() + " image " + st.Image
			}
			if st.Err != nil {
				skip = "cannot resolve " + st.Ref.Key() + ": " + st.Err.Error()
				continue
			}
			id := st.Workload.ID()
			perWorkload[id] = append(perWorkload[id], st.Digest)
		}
		if cached != "" {
			skip = cached + " is not imagePullPolicy: Always, so rolling its pods may not pull the new image; set it, or leave the image out with the " +
				ImagesAnnotation + " annotation"
		}
		if len(perWorkload) == 0 && skip == "" {
			if len(workloads[rel.Ref]) > 0 {
				reason := "it has no floating image tag to follow"
				if !scope.all {
					reason = "the " + ImagesAnnotation + " annotation matches none of its floating image tags"
				}
				plans = append(plans, Plan{Release: rel.Ref, SkipNoImages: true, Skip: reason})
			}
			continue
		}
		plan := Plan{Release: rel.Ref, Skip: skip, SkipPullPolicy: cached != "", Generation: rel.Generation, Previous: rel.Digests}
		if skip == "" {
			ids := make([]string, 0, len(perWorkload))
			for id := range perWorkload {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			// The patch target selects by kind and name only (the namespace a
			// chart's resources get is not visible to a post-renderer), so a
			// same-kind, same-name workload in another namespace would be hit
			// too. Leave such releases alone.
			seenName := map[string]bool{}
			for _, w := range workloads[rel.Ref] {
				k := w.Kind + "/" + w.Name
				if seenName[k] {
					plan.Skip = "workloads named " + k + " exist in several namespaces; patch target cannot tell them apart"
				}
				seenName[k] = true
			}
			if plan.Skip != "" {
				plans = append(plans, plan)
				continue
			}
			for _, id := range ids {
				w := workloads[rel.Ref][id]
				plan.Workloads = append(plan.Workloads, WorkloadNudge{Kind: w.Kind, Name: w.Name, Digests: hash(perWorkload[id])})
			}
		}
		plans = append(plans, plan)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].Release.String() < plans[j].Release.String() })
	return plans
}

// rawMatches is matches for an image string that could not be parsed.
func (s scope) rawMatches(img string) bool {
	if s.all {
		return true
	}
	// Short names are Docker Hub's: "redis:x", "team/app:x".
	if host, _, slash := strings.Cut(img, "/"); !slash {
		img = "index.docker.io/library/" + img
	} else if !strings.ContainsAny(host, ".:") && host != "localhost" {
		img = "index.docker.io/" + img
	}
	img = hubHost(img)
	for _, p := range s.prefixes {
		if img == p || strings.HasPrefix(img, p+"/") {
			return true
		}
		// p naming a repository may be followed by a bad tag or digest. A bare
		// host may not: "reg:5000/x" is another registry than "reg".
		if strings.Contains(p, "/") && (strings.HasPrefix(img, p+":") || strings.HasPrefix(img, p+"@")) {
			return true
		}
	}
	return false
}

func (s scope) matches(st sweep.ImageStatus) bool {
	return s.all || slices.ContainsFunc(s.prefixes, st.Ref.Matches)
}

func hash(lines []string) string {
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}
