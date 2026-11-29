// Package sweep inventories every workload image and resolves its tag digest.
package sweep

import (
	"context"
	"fmt"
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
	// Running is the digest the workload's pods report; empty if unknown.
	Running string
	// Outdated is true when both digests are known and differ.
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
}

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
			st.Outdated = st.Running != "" && st.Running != d
		} else {
			st.Err = snap.Failed[it.ref.Key()]
		}
		snap.Statuses = append(snap.Statuses, st)
	}
	return snap, nil
}
