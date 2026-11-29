// Package health serves liveness, readiness and metrics endpoints.
package health

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Tracker records the last successful pass.
type Tracker struct {
	// MaxAge is how old the last success may be before /readyz fails.
	MaxAge time.Duration
	Now    func() time.Time

	mu   sync.Mutex
	last time.Time
}

// Success records a successful pass.
func (t *Tracker) Success() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = t.now()
}

func (t *Tracker) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// Ready reports whether a pass succeeded within MaxAge.
func (t *Tracker) Ready() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.last.IsZero() {
		return fmt.Errorf("no successful sweep yet")
	}
	if age := t.now().Sub(t.last); age > t.MaxAge {
		return fmt.Errorf("last successful sweep was %s ago (limit %s)", age.Round(time.Second), t.MaxAge)
	}
	return nil
}

// Handler serves /healthz (the process is up), /readyz (sweeps are succeeding)
// and /metrics.
func Handler(t *Tracker, gatherer prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if err := t.Ready(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.Handle("/metrics", promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}))
	return mux
}
