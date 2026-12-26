package reconciler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/akam1o/arca-lb/internal/agent/routing"
)

type fakeReconcileMetrics struct {
	mu         sync.Mutex
	desired    map[string]int64
	applied    map[string]int64
	serving    map[string]bool
	route      map[string]bool
	reconciles map[string]int
	failures   map[string]int
	deleted    map[string]bool
}

func newFakeReconcileMetrics() *fakeReconcileMetrics {
	return &fakeReconcileMetrics{
		desired:    map[string]int64{},
		applied:    map[string]int64{},
		serving:    map[string]bool{},
		route:      map[string]bool{},
		reconciles: map[string]int{},
		failures:   map[string]int{},
		deleted:    map[string]bool{},
	}
}

func (f *fakeReconcileMetrics) ObserveDesiredVIP(vip, _ string, _ int, _ string, generation int64) {
	f.mu.Lock()
	f.desired[vip] = generation
	f.mu.Unlock()
}

func (f *fakeReconcileMetrics) ObserveAppliedVIP(vip string, generation int64) {
	f.mu.Lock()
	f.applied[vip] = generation
	f.mu.Unlock()
}

func (f *fakeReconcileMetrics) ObserveVIPState(vip string, _, _ int, serving, routeAdvertised bool) {
	f.mu.Lock()
	f.serving[vip] = serving
	f.route[vip] = routeAdvertised
	f.mu.Unlock()
}

func (f *fakeReconcileMetrics) ObserveReconcile(vip string, _ time.Duration) {
	f.mu.Lock()
	f.reconciles[vip]++
	f.mu.Unlock()
}

func (f *fakeReconcileMetrics) ObserveFailure(vip, component string) {
	f.mu.Lock()
	f.failures[vip+":"+component]++
	f.mu.Unlock()
}

func (f *fakeReconcileMetrics) DeleteVIP(vip string) {
	f.mu.Lock()
	f.deleted[vip] = true
	f.mu.Unlock()
}

func TestManagerRecordsReconcileMetrics(t *testing.T) {
	dp := newRecordingDataPlane()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(dp, routing.NewNoop(), nil, nil, time.Hour, logger)
	metrics := newFakeReconcileMetrics()
	mgr.SetMetricsRecorder(metrics)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Stop()

	vip := newV2TestVIP("default", "web", "uid-1")
	vip.Generation = 3
	mgr.OnVIPUpdate(vip)
	waitFor(t, func() bool {
		metrics.mu.Lock()
		defer metrics.mu.Unlock()
		return metrics.applied["default/web"] == 3 && metrics.reconciles["default/web"] > 0
	}, "metrics to record applied generation and reconcile")

	metrics.mu.Lock()
	desired := metrics.desired["default/web"]
	serving := metrics.serving["default/web"]
	route := metrics.route["default/web"]
	metrics.mu.Unlock()
	if desired != 3 {
		t.Fatalf("desired generation = %d, want 3", desired)
	}
	if !serving || !route {
		t.Fatalf("serving=%v route=%v, want true/true", serving, route)
	}

	mgr.OnVIPDelete(vip)
	waitFor(t, func() bool {
		metrics.mu.Lock()
		defer metrics.mu.Unlock()
		return metrics.deleted["default/web"]
	}, "metrics DeleteVIP call")
}

func TestManagerRecordsDataplaneFailureMetric(t *testing.T) {
	dp := newRecordingDataPlane()
	dp.applyErr = errors.New("vpp unavailable")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(dp, routing.NewNoop(), nil, nil, time.Hour, logger)
	metrics := newFakeReconcileMetrics()
	mgr.SetMetricsRecorder(metrics)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Stop()

	mgr.OnVIPUpdate(newV2TestVIP("default", "web", "uid-1"))
	waitFor(t, func() bool {
		metrics.mu.Lock()
		defer metrics.mu.Unlock()
		return metrics.failures["default/web:dataplane"] > 0
	}, "dataplane failure metric")
}
