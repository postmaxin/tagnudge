// Package controller runs one sweep-and-nudge pass.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/postmaxin/tagnudge/internal/metrics"
	"github.com/postmaxin/tagnudge/internal/nudge"
	"github.com/postmaxin/tagnudge/internal/policy"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

// Releases lists HelmReleases and applies nudges.
type Releases interface {
	Releases(ctx context.Context) ([]policy.Release, error)
	Apply(ctx context.Context, plan policy.Plan) ([]policy.Change, error)
}

// Controller ties the sweep, metrics, policy and nudge together.
type Controller struct {
	Sweeper  *sweep.Sweeper
	Metrics  *metrics.Metrics
	Releases Releases
	Log      *slog.Logger
	// NudgeResult counts apply outcomes by result: applied, conflict, error,
	// skipped, skipped_pull_policy, skipped_no_images.
	NudgeResult *prometheus.CounterVec
	// Changes counts applies that changed a release's hashes.
	Changes *prometheus.CounterVec
	// DryRun says Releases persists nothing, so changes are logged as ones
	// that would happen and are not counted.
	DryRun bool
}

// NewNudgeResult registers the nudge outcome counter on reg.
func NewNudgeResult(reg prometheus.Registerer) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tagnudge_nudge_total",
		Help: "Nudge attempts per HelmRelease by result: applied, conflict, error, skipped, skipped_pull_policy, skipped_no_images.",
	}, []string{"namespace", "release", "result"})
	reg.MustRegister(c)
	return c
}

// NewChanges registers the counter of real hash changes on reg.
func NewChanges(reg prometheus.Registerer) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tagnudge_nudge_changes_total",
		Help: "Applies that changed the hashes on a HelmRelease, which rolls its pods.",
	}, []string{"namespace", "release"})
	reg.MustRegister(c)
	return c
}

// Run does one pass. Sweep and metrics always happen; nudging is attempted for
// every opted-in release every pass, because the postRenderers list is atomic
// and another manifest can overwrite it. Re-asserting an unchanged value does
// not roll pods. An error is returned when the workloads or the HelmReleases
// could not be listed, not when a single nudge failed.
func (c *Controller) Run(ctx context.Context) error {
	snap, err := c.Sweeper.Sweep(ctx)
	if err != nil {
		c.Metrics.SweepFailed()
		return fmt.Errorf("sweep: %w", err)
	}
	c.Metrics.Update(snap)

	releases, err := c.Releases.Releases(ctx)
	if err != nil {
		// The image metrics above are still good, but nothing was nudged.
		c.Metrics.SweepFailed()
		return err
	}
	c.Metrics.Completed(snap.At)
	for _, plan := range policy.Build(snap, releases) {
		c.nudge(ctx, plan)
	}
	return nil
}

func (c *Controller) count(plan policy.Plan, result string) {
	if c.NudgeResult != nil {
		c.NudgeResult.WithLabelValues(plan.Release.Namespace, plan.Release.Name, result).Inc()
	}
}

func (c *Controller) nudge(ctx context.Context, plan policy.Plan) {
	log := c.Log.With("release", plan.Release.String())
	if plan.Skip != "" {
		log.Warn("not nudging this sweep", "reason", plan.Skip)
		result := "skipped"
		switch {
		case plan.SkipPullPolicy:
			result = "skipped_pull_policy"
		case plan.SkipNoImages:
			result = "skipped_no_images"
		}
		c.count(plan, result)
		return
	}
	changes, err := c.Releases.Apply(ctx, plan)
	if len(changes) > 0 {
		msg := "tagnudge changed release"
		if c.DryRun {
			msg = "dry run: tagnudge would change release"
		} else if c.Changes != nil {
			c.Changes.WithLabelValues(plan.Release.Namespace, plan.Release.Name).Inc()
		}
		for _, ch := range changes {
			log.Info(msg, "workload", ch.Workload, "from", orNone(ch.From), "to", orNone(ch.To))
		}
	}
	switch {
	case err == nil:
		c.count(plan, "applied")
	case errors.Is(err, nudge.ErrConflict):
		log.Warn("cannot nudge: another field manager owns spec.postRenderers", "err", err)
		c.count(plan, "conflict")
	default:
		log.Error("nudge failed", "err", err)
		c.count(plan, "error")
	}
}

func orNone(hash string) string {
	if hash == "" {
		return "none"
	}
	return hash
}
