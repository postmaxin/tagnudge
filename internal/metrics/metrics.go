// Package metrics exports sweep results to Prometheus.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/postmaxin/tagnudge/internal/sweep"
)

// Metrics holds the tagnudge collectors.
type Metrics struct {
	outdated      *prometheus.GaugeVec
	sinceMoved    *prometheus.GaugeVec
	resolveErrors *prometheus.GaugeVec
	sweepTime     prometheus.Gauge
	sweepFailures prometheus.Counter
	images        prometheus.Gauge
}

// New registers the collectors on reg.
func New(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		outdated: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tagnudge_image_outdated",
			Help: "1 if the digest the workload's pods run differs from the digest the image tag points at now.",
		}, []string{"namespace", "workload", "image", "tag"}),
		sinceMoved: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tagnudge_image_tag_digest_since_timestamp_seconds",
			Help: "Unix time tagnudge first saw the tag at its current digest (startup time if it never saw it move).",
		}, []string{"namespace", "workload", "image", "tag"}),
		resolveErrors: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tagnudge_image_resolve_failed",
			Help: "1 if the tag's digest could not be resolved in the last sweep.",
		}, []string{"image"}),
		sweepTime: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tagnudge_last_sweep_timestamp_seconds",
			Help: "Unix time of the last completed sweep.",
		}),
		sweepFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tagnudge_sweep_failures_total",
			Help: "Sweeps that failed outright (could not list workloads or HelmReleases).",
		}),
		images: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tagnudge_images_tracked",
			Help: "Distinct image tags (not digest-pinned) seen in the last sweep.",
		}),
	}
	reg.MustRegister(m.outdated, m.sinceMoved, m.resolveErrors, m.sweepTime, m.sweepFailures, m.images)
	return m
}

// SweepFailed counts a failed sweep.
func (m *Metrics) SweepFailed() { m.sweepFailures.Inc() }

// Completed records when a sweep that could also nudge was made.
func (m *Metrics) Completed(at time.Time) { m.sweepTime.Set(float64(at.Unix())) }

// Update replaces the per-image series with those of snap, so series for
// workloads or images that no longer exist disappear.
func (m *Metrics) Update(snap sweep.Snapshot) {
	m.outdated.Reset()
	m.sinceMoved.Reset()
	m.resolveErrors.Reset()
	// Distinct references can share a label tuple (redis:7 and
	// index.docker.io/library/redis:7); combine them so the last Set cannot
	// hide an outdated one.
	type group struct {
		labels   prometheus.Labels
		outdated bool
		known    bool // some pod reports a digest to compare
		since    time.Time
	}
	groups := map[string]*group{}
	for _, st := range snap.Statuses {
		if st.Err != nil {
			continue
		}
		labels := prometheus.Labels{
			"namespace": st.Workload.Namespace,
			"workload":  st.Workload.Kind + "/" + st.Workload.Name,
			"image":     st.Ref.Repository,
			"tag":       st.Ref.Tag,
		}
		k := labels["namespace"] + "|" + labels["workload"] + "|" + labels["image"] + "|" + labels["tag"]
		g := groups[k]
		if g == nil {
			g = &group{labels: labels, since: st.Since}
			groups[k] = g
		}
		g.outdated = g.outdated || st.Outdated
		g.known = g.known || len(st.Running) > 0
		if st.Since.After(g.since) {
			g.since = st.Since
		}
	}
	for _, g := range groups {
		if g.known {
			v := 0.0
			if g.outdated {
				v = 1
			}
			m.outdated.With(g.labels).Set(v)
		}
		m.sinceMoved.With(g.labels).Set(float64(g.since.Unix()))
	}
	for key := range snap.Failed {
		m.resolveErrors.WithLabelValues(key).Set(1)
	}
	m.images.Set(float64(len(snap.Resolved) + len(snap.Failed)))
}
