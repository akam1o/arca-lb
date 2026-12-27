// Package metrics exposes Controller Prometheus metrics and instruments the
// shared Store commit path for storage write latency.
package metrics

import (
	"context"
	"net/http"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics owns a per-Controller Prometheus registry. A separate registry per
// Controller keeps in-process tests independent.
type Metrics struct {
	registry       *prometheus.Registry
	commitDuration prometheus.Histogram
	commitErrors   prometheus.Counter
	applyResults   *prometheus.CounterVec
}

// New creates the Controller metrics registry with process, Go runtime,
// storage commit latency and Agent apply-result metrics.
func New() *Metrics {
	registry := prometheus.NewRegistry()
	commitDuration := prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: "arca_controller",
		Name:      "storage_commit_duration_seconds",
		Help:      "Duration of Controller configuration Commit calls in the shared store.",
		Buckets:   []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	})
	commitErrors := prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "arca_controller",
		Name:      "storage_commit_errors_total",
		Help:      "Number of failed Controller configuration Commit calls.",
	})
	applyResults := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "arca_controller",
		Name:      "apply_results_total",
		Help:      "Accepted Agent apply results by status (applied or failed/NACK).",
	}, []string{"status"})
	registry.MustRegister(
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewGoCollector(),
		commitDuration,
		commitErrors,
		applyResults,
	)
	return &Metrics{registry: registry, commitDuration: commitDuration, commitErrors: commitErrors, applyResults: applyResults}
}

// Handler returns the Prometheus HTTP handler for this Controller registry.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// ObserveCommit records one storage Commit call duration and error status.
func (m *Metrics) ObserveCommit(duration time.Duration, err error) {
	if m == nil {
		return
	}
	m.commitDuration.Observe(duration.Seconds())
	if err != nil {
		m.commitErrors.Inc()
	}
}

// RecordApplyResult records an accepted Agent APPLIED or FAILED (NACK) result.
func (m *Metrics) RecordApplyResult(status store.ApplyStatus) {
	if m == nil {
		return
	}
	switch status {
	case store.ApplyStatusApplied:
		m.applyResults.WithLabelValues("applied").Inc()
	case store.ApplyStatusFailed:
		m.applyResults.WithLabelValues("failed").Inc()
	}
}

// WrapStore returns a Store that measures configuration Commit duration while
// preserving all other Store methods.
func (m *Metrics) WrapStore(st store.Store) store.Store {
	if m == nil || st == nil {
		return st
	}
	return &instrumentedStore{Store: st, metrics: m}
}

type instrumentedStore struct {
	store.Store
	metrics *Metrics
}

func (s *instrumentedStore) Commit(ctx context.Context, changes store.ChangeSet) (store.CommitResult, error) {
	start := time.Now()
	result, err := s.Store.Commit(ctx, changes)
	s.metrics.ObserveCommit(time.Since(start), err)
	return result, err
}
