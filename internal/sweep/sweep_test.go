package sweep

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/postmaxin/tagnudge/internal/inventory"
)

type fakeLister struct{ ws []inventory.Workload }

func (f *fakeLister) List(context.Context) ([]inventory.Workload, error) { return f.ws, nil }

type fakeResolver struct {
	mu     sync.Mutex
	digest map[string]string
	errs   map[string]error
	calls  map[string]int
}

func (f *fakeResolver) Digest(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[ref]++
	if err := f.errs[ref]; err != nil {
		return "", err
	}
	return f.digest[ref], nil
}

const (
	ours = "oci.crackerjack.net/findster/api"
	hub  = "index.docker.io/library/redis"
)

func fixture() ([]inventory.Workload, *fakeResolver) {
	ws := []inventory.Workload{
		{Namespace: "a", Kind: "Deployment", Name: "x", Images: []string{"oci.crackerjack.net/findster/api:meky", "redis:7"},
			Running: map[string][]string{"oci.crackerjack.net/findster/api:meky": {"sha256:old"}, "redis:7": {"sha256:r1"}}},
		{Namespace: "b", Kind: "DaemonSet", Name: "y", Images: []string{"oci.crackerjack.net/findster/api:meky",
			"ghcr.io/x/y@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},
	}
	res := &fakeResolver{digest: map[string]string{ours + ":meky": "sha256:new", hub + ":7": "sha256:r1"}}
	return ws, res
}

func TestSweepResolvesOncePerTagAndFlagsOutdated(t *testing.T) {
	ws, res := fixture()
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: res}
	snap, err := s.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.calls[ours+":meky"] != 1 || res.calls[hub+":7"] != 1 || len(res.calls) != 2 {
		t.Errorf("calls = %v (digest-pinned image must be skipped, shared tag resolved once)", res.calls)
	}
	if len(snap.Statuses) != 3 {
		t.Fatalf("statuses = %d", len(snap.Statuses))
	}
	byKey := map[string]ImageStatus{}
	for _, st := range snap.Statuses {
		byKey[st.Workload.ID()+" "+st.Image] = st
	}
	if st := byKey["a/Deployment/x oci.crackerjack.net/findster/api:meky"]; !st.Outdated || st.Digest != "sha256:new" {
		t.Errorf("ours should be outdated: %+v", st)
	}
	if st := byKey["a/Deployment/x redis:7"]; st.Outdated {
		t.Errorf("redis matches: %+v", st)
	}
	if st := byKey["b/DaemonSet/y oci.crackerjack.net/findster/api:meky"]; st.Outdated {
		t.Errorf("no running digest means not outdated: %+v", st)
	}
}

func TestSweepResolveFailureIsPerTag(t *testing.T) {
	ws, res := fixture()
	res.errs = map[string]error{hub + ":7": errors.New("boom")}
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: res}
	snap, err := s.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Failed[hub+":7"] == nil || snap.Resolved[ours+":meky"] == "" {
		t.Fatalf("failed=%v resolved=%v", snap.Failed, snap.Resolved)
	}
	for _, st := range snap.Statuses {
		if st.Image == "redis:7" && (st.Err == nil || st.Outdated) {
			t.Errorf("redis status: %+v", st)
		}
	}
}

func TestSweepBadImageIsReportedNotFatal(t *testing.T) {
	ws := []inventory.Workload{{Namespace: "a", Kind: "Deployment", Name: "x", Images: []string{"Not A Ref!"}}}
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: &fakeResolver{}}
	snap, err := s.Sweep(context.Background())
	if err != nil || snap.ParseFailed["Not A Ref!"] == nil || len(snap.Statuses) != 0 {
		t.Fatalf("err=%v snap=%+v", err, snap)
	}
}

func TestSinceTracksDigestChanges(t *testing.T) {
	ws, res := fixture()
	now := time.Unix(1000, 0)
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: res, Now: func() time.Time { return now }}
	since := func(snap Snapshot) time.Time {
		for _, st := range snap.Statuses {
			if st.Image == "redis:7" {
				return st.Since
			}
		}
		t.Fatal("no redis status")
		return time.Time{}
	}
	snap, _ := s.Sweep(context.Background())
	if got := since(snap); !got.Equal(now) {
		t.Fatalf("first sight: %v", got)
	}
	now = time.Unix(2000, 0)
	snap, _ = s.Sweep(context.Background())
	if got := since(snap); got.Unix() != 1000 {
		t.Errorf("unchanged digest must keep since, got %v", got)
	}
	// A flaky registry does not reset it either.
	res.errs = map[string]error{hub + ":7": errors.New("boom")}
	now = time.Unix(3000, 0)
	s.Sweep(context.Background())
	res.errs = nil
	now = time.Unix(4000, 0)
	snap, _ = s.Sweep(context.Background())
	if got := since(snap); got.Unix() != 1000 {
		t.Errorf("since after a failed sweep = %v", got)
	}
	// A moved tag resets it.
	res.digest[hub+":7"] = "sha256:r2"
	now = time.Unix(5000, 0)
	snap, _ = s.Sweep(context.Background())
	if got := since(snap); got.Unix() != 5000 {
		t.Errorf("moved tag since = %v", got)
	}
}

func TestSweepListFailure(t *testing.T) {
	s := &Sweeper{Lister: failLister{}, Resolver: &fakeResolver{}}
	if _, err := s.Sweep(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

type failLister struct{}

func (failLister) List(context.Context) ([]inventory.Workload, error) { return nil, errors.New("nope") }

type hangResolver struct{ fakeResolver }

func (h *hangResolver) Digest(ctx context.Context, ref string) (string, error) {
	if strings.HasPrefix(ref, "ghcr.io/") {
		<-ctx.Done() // a registry that never answers
		return "", ctx.Err()
	}
	return h.fakeResolver.Digest(ctx, ref)
}

func TestHungRegistryBecomesPerTagFailure(t *testing.T) {
	ws := []inventory.Workload{{Namespace: "a", Kind: "Deployment", Name: "x",
		Images: []string{"oci.crackerjack.net/findster/api:meky", "ghcr.io/x/y:1"}}}
	res := &hangResolver{fakeResolver{digest: map[string]string{ours + ":meky": "sha256:new"}}}
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: res, ResolveTimeout: 50 * time.Millisecond}

	// The outer deadline is far longer than the per-tag timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	snap, err := s.Sweep(ctx)
	if err != nil {
		t.Fatalf("a hung registry must not fail the sweep: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("sweep took %v", time.Since(start))
	}
	if snap.Resolved[ours+":meky"] != "sha256:new" || snap.Failed["ghcr.io/x/y:1"] == nil {
		t.Errorf("resolved=%v failed=%v", snap.Resolved, snap.Failed)
	}
}

type comparingResolver struct {
	*fakeResolver
	same  bool
	err   error
	asked int
}

func (c *comparingResolver) SameContent(context.Context, string, string, string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	return c.same, c.err
}

func TestSameContentIsNotOutdatedAndIsRemembered(t *testing.T) {
	ws, res := fixture()
	c := &comparingResolver{fakeResolver: res, err: errors.New("gone")}
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: c}
	outdated := func() bool {
		t.Helper()
		snap, err := s.Sweep(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range snap.Statuses {
			if st.Workload.Name == "x" && st.Ref.Tag == "meky" {
				return st.Outdated
			}
		}
		t.Fatal("no status")
		return false
	}
	if !outdated() {
		t.Error("a failed comparison must leave the image outdated")
	}
	c.err, c.same = nil, true
	if outdated() {
		t.Error("same content must not be outdated")
	}
	// The old manifest is garbage collected: the answer is already known.
	c.err, c.same = errors.New("gone"), false
	if outdated() {
		t.Error("answer was not remembered")
	}
	if c.asked != 2 {
		t.Errorf("asked %d times, want 2", c.asked)
	}
}

// A current replica must not hide a stale one.
func TestAnyStaleReplicaMakesTheImageOutdated(t *testing.T) {
	ws, res := fixture()
	ws[0].Running["redis:7"] = []string{"sha256:r1", "sha256:r2"}
	s := &Sweeper{Lister: &fakeLister{ws}, Resolver: res}
	snap, err := s.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range snap.Statuses {
		if st.Image == "redis:7" && !st.Outdated {
			t.Errorf("one stale replica: %+v", st)
		}
	}
}
