// Package sweep inventories every workload image and resolves its tag digest.
package sweep

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/postmaxin/tagnudge/internal/imageref"
	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/registry"
)

// ImageStatus is one image of one workload after a sweep.
type ImageStatus struct {
	Workload inventory.Workload
	// Image is the reference as written in the workload.
	Image string
	Ref   imageref.Ref
	// Digest is what the tag points at now. Empty if it could not be resolved.
	Digest string
	// Running is the distinct digests the workload's pods report; empty if
	// unknown.
	Running []string
	// Outdated is true when any running digest differs from Digest in
	// content: a resolver that can compare them may find the images are the
	// same.
	Outdated bool
	// Since is when this sweeper first saw the tag at Digest. A tag first seen
	// at startup reports the startup time, so it undercounts after a restart.
	Since time.Time
	// Err is set when the digest could not be resolved.
	Err error
}

// Snapshot is the result of one sweep.
type Snapshot struct {
	At        time.Time
	Workloads []inventory.Workload
	Statuses  []ImageStatus
	// Resolved maps imageref Key to its current digest, for resolved tags only.
	Resolved map[string]string
	// Failed maps imageref Key to its resolve error.
	Failed map[string]error
	// ParseFailed maps an image string that could not be parsed to its error.
	// Such an image is in no ImageStatus, so consumers that must not act on a
	// workload they cannot fully see have to check it.
	ParseFailed map[string]error
}

// Sweeper runs sweeps. It is safe for one goroutine to call Sweep at a time.
type Sweeper struct {
	Lister      inventory.Lister
	Resolver    registry.Resolver
	Concurrency int
	// ResolveTimeout bounds each tag lookup, so one hung registry becomes a
	// per-tag failure instead of stalling the whole pass. Zero means 30s.
	ResolveTimeout time.Duration
	Now            func() time.Time

	seen map[string]seenDigest
	// same remembers answers of registry.Comparer. The registry may garbage
	// collect the older manifest later, so an answer is kept while the tag is.
	same map[comparison]bool
}

// comparison asks whether what runs has the same content as the tag now.
type comparison struct{ key, running, digest string }

type seenDigest struct {
	digest string
	since  time.Time
}

// Sweep lists all workloads and resolves each distinct tag once. Images pinned
// by digest and images that fail to parse are skipped (parse failures are
// reported in ParseFailed). Resolve failures do not fail
// the sweep; they are reported per tag.
func (s *Sweeper) Sweep(ctx context.Context) (Snapshot, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if s.seen == nil {
		s.seen = map[string]seenDigest{}
	}
	workloads, err := s.Lister.List(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("list workloads: %w", err)
	}
	snap := Snapshot{At: now(), Workloads: workloads, Resolved: map[string]string{}, Failed: map[string]error{}, ParseFailed: map[string]error{}}

	type item struct {
		w   inventory.Workload
		img string
		ref imageref.Ref
	}
	var items []item
	refs := map[string]imageref.Ref{}
	for _, w := range workloads {
		for _, img := range w.Images {
			ref, pinned, err := imageref.Parse(img)
			if pinned {
				continue
			}
			if err != nil {
				snap.ParseFailed[img] = err
				continue
			}
			refs[ref.Key()] = ref
			items = append(items, item{w, img, ref})
		}
	}

	type result struct {
		digest string
		err    error
	}
	results := make(map[string]result, len(refs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	workers := s.Concurrency
	if workers <= 0 {
		workers = 8
	}
	timeout := s.ResolveTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	sem := make(chan struct{}, workers)
	for key, ref := range refs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			rctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			d, err := s.Resolver.Digest(rctx, ref.Key())
			mu.Lock()
			results[key] = result{d, err}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}

	live := map[string]bool{}
	for key, r := range results {
		if r.err != nil {
			snap.Failed[key] = r.err
			// Keep the last known digest so a flaky registry does not reset
			// "since", but do not report it as resolved.
			if _, ok := s.seen[key]; ok {
				live[key] = true
			}
			continue
		}
		snap.Resolved[key] = r.digest
		live[key] = true
		if prev, ok := s.seen[key]; !ok || prev.digest != r.digest {
			s.seen[key] = seenDigest{digest: r.digest, since: snap.At}
		}
	}
	for key := range s.seen {
		if !live[key] {
			delete(s.seen, key)
		}
	}

	for _, it := range items {
		st := ImageStatus{Workload: it.w, Image: it.img, Ref: it.ref, Running: it.w.Running[it.img]}
		if d, ok := snap.Resolved[it.ref.Key()]; ok {
			st.Digest = d
			st.Since = s.seen[it.ref.Key()].since
			st.Outdated = slices.ContainsFunc(st.Running, func(r string) bool { return r != d })
		} else {
			st.Err = snap.Failed[it.ref.Key()]
		}
		snap.Statuses = append(snap.Statuses, st)
	}
	s.compare(ctx, &snap, live, workers, timeout)
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

// compare clears Outdated where the running manifest and the tag's manifest
// hold the same images (a push that only changed attestations). Anything it
// cannot establish stays outdated. All lookups share one timeout, so they
// cannot use up the whole pass.
func (s *Sweeper) compare(ctx context.Context, snap *Snapshot, live map[string]bool, workers int, timeout time.Duration) {
	c, ok := s.Resolver.(registry.Comparer)
	if !ok {
		return
	}
	if s.same == nil {
		s.same = map[comparison]bool{}
	}
	for q := range s.same {
		if !live[q.key] {
			delete(s.same, q)
		}
	}
	todo := map[comparison]bool{}
	for _, st := range snap.Statuses {
		if !st.Outdated {
			continue
		}
		for _, q := range comparisons(st) {
			if _, done := s.same[q]; !done {
				todo[q] = true
			}
		}
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	for q := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			same, err := c.SameContent(cctx, q.key, q.running, q.digest)
			if err != nil {
				return // asked again next sweep
			}
			mu.Lock()
			s.same[q] = same
			mu.Unlock()
		}()
	}
	wg.Wait()
	for i := range snap.Statuses {
		st := &snap.Statuses[i]
		if st.Outdated {
			st.Outdated = slices.ContainsFunc(comparisons(*st), func(q comparison) bool { return !s.same[q] })
		}
	}
}

// comparisons lists the running digests of st that are not the tag's digest.
func comparisons(st ImageStatus) []comparison {
	var out []comparison
	for _, r := range st.Running {
		if r != st.Digest {
			out = append(out, comparison{st.Ref.Key(), r, st.Digest})
		}
	}
	return out
}
