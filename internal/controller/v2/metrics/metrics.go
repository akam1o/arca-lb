// Package metrics exposes Controller Prometheus metrics and instruments the
// shared Store path for storage write latency and availability.
package metrics

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// AgentLabels identifies one Agent in per-Agent Controller metrics.
type AgentLabels struct {
	AgentUUID  string
	NodeName   string
	TargetRef  string
	ClusterRef string
}

func (l AgentLabels) values() []string {
	return []string{l.AgentUUID, l.NodeName, l.TargetRef, l.ClusterRef}
}

var agentLabelNames = []string{"agent_uuid", "node_name", "target_ref", "cluster_ref"}

// Metrics owns a per-Controller Prometheus registry. A separate registry per
// Controller keeps in-process tests independent.
type Metrics struct {
	registry        *prometheus.Registry
	commitDuration  prometheus.Histogram
	commitErrors    prometheus.Counter
	applyResults    *prometheus.CounterVec
	deliveryLatency *prometheus.HistogramVec
	agentLastSync   *prometheus.GaugeVec
	agentHeartbeat  *prometheus.GaugeVec
	agentDelivery   *prometheus.GaugeVec
	agentRevision   *prometheus.GaugeVec
	agentNacks      *prometheus.CounterVec
	storageUp       prometheus.Gauge
	storageErrors   *prometheus.CounterVec
	revision        prometheus.Gauge
}

// New creates the Controller metrics registry with process, Go runtime,
// storage, delivery latency and per-Agent synchronization metrics.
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
	deliveryLatency := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "arca_controller",
		Name:      "delivery_latency_seconds",
		Help:      "Time from Controller sending a configuration revision to an Agent apply result.",
		Buckets:   []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
	}, []string{"result"})
	agentLastSync := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "arca_controller",
		Name:      "agent_last_sync_timestamp_seconds",
		Help:      "Unix timestamp of the last successful Agent configuration synchronization report.",
	}, agentLabelNames)
	agentHeartbeat := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "arca_controller",
		Name:      "agent_last_heartbeat_timestamp_seconds",
		Help:      "Unix timestamp of the last accepted Agent heartbeat or report.",
	}, agentLabelNames)
	agentDelivery := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "arca_controller",
		Name:      "agent_last_delivery_latency_seconds",
		Help:      "Most recent Controller send-to-apply-result latency for this Agent.",
	}, agentLabelNames)
	agentRevision := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "arca_controller",
		Name:      "agent_applied_revision",
		Help:      "Last revision reported by this Agent.",
	}, agentLabelNames)
	agentNacks := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "arca_controller",
		Name:      "agent_nacks_total",
		Help:      "Accepted failed/NACK apply results per Agent.",
	}, agentLabelNames)
	storageUp := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "arca_controller",
		Name:      "storage_up",
		Help:      "1 when the last shared storage operation succeeded, 0 when it failed.",
	})
	storageUp.Set(1)
	storageErrors := prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "arca_controller",
		Name:      "storage_errors_total",
		Help:      "Failed shared storage operations by operation name.",
	}, []string{"operation"})
	revision := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "arca_controller",
		Name:      "revision",
		Help:      "Current configuration revision observed by this Controller.",
	})
	registry.MustRegister(
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewGoCollector(),
		commitDuration,
		commitErrors,
		applyResults,
		deliveryLatency,
		agentLastSync,
		agentHeartbeat,
		agentDelivery,
		agentRevision,
		agentNacks,
		storageUp,
		storageErrors,
		revision,
	)
	return &Metrics{
		registry:        registry,
		commitDuration:  commitDuration,
		commitErrors:    commitErrors,
		applyResults:    applyResults,
		deliveryLatency: deliveryLatency,
		agentLastSync:   agentLastSync,
		agentHeartbeat:  agentHeartbeat,
		agentDelivery:   agentDelivery,
		agentRevision:   agentRevision,
		agentNacks:      agentNacks,
		storageUp:       storageUp,
		storageErrors:   storageErrors,
		revision:        revision,
	}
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
		m.SetStorageUp(false)
		return
	}
	m.SetStorageUp(true)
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

// ObserveDelivery records send-to-apply-result latency for an Agent and
// updates per-Agent delivery/NACK metrics.
func (m *Metrics) ObserveDelivery(labels AgentLabels, latency time.Duration, status store.ApplyStatus) {
	if m == nil {
		return
	}
	result := "failed"
	if status == store.ApplyStatusApplied {
		result = "applied"
	} else {
		m.agentNacks.WithLabelValues(labels.values()...).Inc()
	}
	m.deliveryLatency.WithLabelValues(result).Observe(latency.Seconds())
	m.agentDelivery.WithLabelValues(labels.values()...).Set(latency.Seconds())
}

// RecordAgentNACK increments the per-Agent NACK counter without a delivery
// latency sample, for example when a reconnect is refused before delivery.
func (m *Metrics) RecordAgentNACK(labels AgentLabels) {
	if m == nil {
		return
	}
	m.agentNacks.WithLabelValues(labels.values()...).Inc()
}

// RecordAgentReport updates per-Agent sync, heartbeat and revision gauges.
func (m *Metrics) RecordAgentReport(labels AgentLabels, report store.AgentReport) {
	if m == nil {
		return
	}
	values := labels.values()
	if !report.LastSync.IsZero() {
		m.agentLastSync.WithLabelValues(values...).Set(float64(report.LastSync.UnixNano()) / 1e9)
	}
	if !report.LastHeartbeat.IsZero() {
		m.agentHeartbeat.WithLabelValues(values...).Set(float64(report.LastHeartbeat.UnixNano()) / 1e9)
	}
	m.agentRevision.WithLabelValues(values...).Set(float64(report.Revision))
}

// SetRevision records the current configuration revision.
func (m *Metrics) SetRevision(revision int64) {
	if m == nil || revision < 0 {
		return
	}
	m.revision.Set(float64(revision))
}

// SetStorageUp records whether the last storage operation succeeded.
func (m *Metrics) SetStorageUp(up bool) {
	if m == nil {
		return
	}
	if up {
		m.storageUp.Set(1)
		return
	}
	m.storageUp.Set(0)
}

// RecordStorageError records a failed shared storage operation and marks
// storage unavailable until a later operation succeeds.
func (m *Metrics) RecordStorageError(operation string) {
	if m == nil {
		return
	}
	m.storageErrors.WithLabelValues(operation).Inc()
	m.SetStorageUp(false)
}

// WrapStore returns a Store that measures Commit latency/errors and tracks
// storage availability for Commit, GetRevision and RecordAgentReport.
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
	if err == nil && result.Revision > 0 {
		s.metrics.SetRevision(result.Revision)
	}
	return result, err
}

func (s *instrumentedStore) GetRevision(ctx context.Context) (int64, error) {
	revision, err := s.Store.GetRevision(ctx)
	if err != nil {
		s.metrics.RecordStorageError("get_revision")
		return 0, err
	}
	s.metrics.SetStorageUp(true)
	s.metrics.SetRevision(revision)
	return revision, nil
}

func (s *instrumentedStore) RecordAgentReport(ctx context.Context, report store.AgentReport) (bool, error) {
	accepted, err := s.Store.RecordAgentReport(ctx, report)
	if err != nil {
		s.metrics.RecordStorageError("record_report")
		return false, err
	}
	s.metrics.SetStorageUp(true)
	return accepted, nil
}

func (s *instrumentedStore) GetAgent(ctx context.Context, agentUUID string) (*store.AgentRegistration, error) {
	agent, err := s.Store.GetAgent(ctx, agentUUID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.metrics.RecordStorageError("get_agent")
		}
		return nil, err
	}
	s.metrics.SetStorageUp(true)
	return agent, nil
}
