package metrics

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/postmaxin/tagnudge/internal/imageref"
	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

func status(ns, name, image string, outdated bool) sweep.ImageStatus {
	ref, _, _ := imageref.Parse(image)
	return sweep.ImageStatus{
		Workload: inventory.Workload{Namespace: ns, Kind: "Deployment", Name: name},
		Image:    image, Ref: ref, Outdated: outdated, Since: time.Unix(100, 0),
		Running: []string{"sha256:r"},
	}
}

func TestUpdateReplacesSeries(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)
	m.Update(sweep.Snapshot{
		At:       time.Unix(500, 0),
		Statuses: []sweep.ImageStatus{status("a", "x", "redis:7", true), status("a", "gone", "busybox:1", false)},
		Resolved: map[string]string{"r": "d", "b": "d"},
		Failed:   map[string]error{"ghcr.io/x/y:1": errors.New("boom")},
	})
	want := `
# HELP tagnudge_image_outdated 1 if the digest the workload's pods run differs from the digest the image tag points at now.
# TYPE tagnudge_image_outdated gauge
tagnudge_image_outdated{image="index.docker.io/library/busybox",namespace="a",tag="1",workload="Deployment/gone"} 0
tagnudge_image_outdated{image="index.docker.io/library/redis",namespace="a",tag="7",workload="Deployment/x"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "tagnudge_image_outdated"); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(m.resolveErrors); n != 1 {
		t.Errorf("resolve_failed series = %d", n)
	}

	// The workload disappears: its series must too.
	m.Update(sweep.Snapshot{At: time.Unix(600, 0), Statuses: []sweep.ImageStatus{status("a", "x", "redis:7", false)}})
	if n := testutil.CollectAndCount(m.outdated); n != 1 {
		t.Errorf("outdated series after removal = %d", n)
	}
	if n := testutil.CollectAndCount(m.resolveErrors); n != 0 {
		t.Errorf("resolve_failed must clear, got %d", n)
	}
}

func TestImageWithNothingToCompareHasNoOutdatedSeries(t *testing.T) {
	m := New(prometheus.NewRegistry())
	st := status("a", "x", "redis:7", false)
	st.Running = nil // no pod, or the runtime reports no registry digest
	m.Update(sweep.Snapshot{Statuses: []sweep.ImageStatus{st}})
	if n := testutil.CollectAndCount(m.outdated); n != 0 {
		t.Errorf("outdated series = %d, want none rather than a 0 nobody checked", n)
	}
	if n := testutil.CollectAndCount(m.sinceMoved); n != 1 {
		t.Errorf("since series = %d", n)
	}
}

func TestUnresolvedImagesHaveNoOutdatedSeries(t *testing.T) {
	m := New(prometheus.NewRegistry())
	st := status("a", "x", "redis:7", false)
	st.Err = errors.New("boom")
	m.Update(sweep.Snapshot{At: time.Now(), Statuses: []sweep.ImageStatus{st}})
	if n := testutil.CollectAndCount(m.outdated); n != 0 {
		t.Errorf("series = %d", n)
	}
}

func TestSharedLabelsAreCombinedWithOr(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)
	// Same label tuple; the outdated one sorts first and the current one last.
	m.Update(sweep.Snapshot{At: time.Unix(1, 0), Statuses: []sweep.ImageStatus{
		status("a", "x", "index.docker.io/library/redis:7", true),
		status("a", "x", "redis:7", false),
	}})
	want := `
# HELP tagnudge_image_outdated 1 if the digest the workload's pods run differs from the digest the image tag points at now.
# TYPE tagnudge_image_outdated gauge
tagnudge_image_outdated{image="index.docker.io/library/redis",namespace="a",tag="7",workload="Deployment/x"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "tagnudge_image_outdated"); err != nil {
		t.Fatal(err)
	}
}
