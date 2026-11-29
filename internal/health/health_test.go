package health

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestReadiness(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := &Tracker{MaxAge: time.Minute, Now: func() time.Time { return now }}
	h := Handler(tr, prometheus.NewRegistry())

	if get(h, "/healthz").Code != 200 {
		t.Error("healthz must be ok while the process is up")
	}
	if get(h, "/readyz").Code != 503 {
		t.Error("not ready before the first sweep")
	}
	tr.Success()
	if get(h, "/readyz").Code != 200 {
		t.Error("ready after a success")
	}
	now = now.Add(2 * time.Minute)
	rec := get(h, "/readyz")
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "ago") {
		t.Errorf("stale success must fail: %d %q", rec.Code, rec.Body.String())
	}
	tr.Success()
	if get(h, "/readyz").Code != 200 {
		t.Error("ready again after a new success")
	}
}

func TestMetricsEndpoint(t *testing.T) {
	reg := prometheus.NewRegistry()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "x_test", Help: "h"})
	reg.MustRegister(g)
	g.Set(3)
	rec := get(Handler(&Tracker{}, reg), "/metrics")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "x_test 3") {
		t.Errorf("%d %q", rec.Code, rec.Body.String())
	}
}
