package metrics

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/memory"
)

func TestMetricsExposeStorageCommitAndApplyResults(t *testing.T) {
	metrics := New()
	st := metrics.WrapStore(memory.New())
	ctx := context.Background()
	if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "target-a", Type: store.TargetTypeVM}); err != nil {
		t.Fatalf("UpsertTarget: %v", err)
	}
	if _, err := st.Commit(ctx, store.ChangeSet{TargetsPut: []store.DeploymentTarget{{Name: ""}}}); err == nil {
		t.Fatal("invalid commit unexpectedly succeeded")
	}
	metrics.RecordApplyResult(store.ApplyStatusApplied)
	metrics.RecordApplyResult(store.ApplyStatusApplied)
	metrics.RecordApplyResult(store.ApplyStatusFailed)
	labels := AgentLabels{AgentUUID: "agent-1", NodeName: "lb03", TargetRef: "vm-site", ClusterRef: "vm-edge"}
	metrics.ObserveDelivery(labels, 25*time.Millisecond, store.ApplyStatusApplied)
	metrics.ObserveDelivery(labels, 50*time.Millisecond, store.ApplyStatusFailed)
	metrics.RecordAgentNACK(labels)
	syncTime := time.Unix(1700000000, 0).UTC()
	metrics.RecordAgentReport(labels, store.AgentReport{
		AgentUUID:     "agent-1",
		Revision:      7,
		LastSync:      syncTime,
		LastHeartbeat: syncTime.Add(time.Second),
	})
	metrics.RecordStorageError("watch")
	metrics.SetStorageUp(true)

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if recorder.Code != 200 {
		t.Fatalf("metrics status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	agentLabels := `agent_uuid="agent-1",cluster_ref="vm-edge",node_name="lb03",target_ref="vm-site"`
	for _, want := range []string{
		"arca_controller_storage_commit_duration_seconds_count 2",
		"arca_controller_storage_commit_errors_total 1",
		"arca_controller_storage_up 1",
		`arca_controller_storage_errors_total{operation="watch"} 1`,
		`arca_controller_apply_results_total{status="applied"} 2`,
		`arca_controller_apply_results_total{status="failed"} 1`,
		`arca_controller_delivery_latency_seconds_count{result="applied"} 1`,
		`arca_controller_delivery_latency_seconds_count{result="failed"} 1`,
		`arca_controller_agent_last_sync_timestamp_seconds{` + agentLabels + `} 1.7e+09`,
		`arca_controller_agent_last_heartbeat_timestamp_seconds{` + agentLabels + `} 1.700000001e+09`,
		`arca_controller_agent_last_delivery_latency_seconds{` + agentLabels + `} 0.05`,
		`arca_controller_agent_applied_revision{` + agentLabels + `} 7`,
		`arca_controller_agent_nacks_total{` + agentLabels + `} 2`,
		"process_cpu_seconds_total",
		"process_resident_memory_bytes",
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestNilMetricsAreSafe(t *testing.T) {
	var metrics *Metrics
	metrics.ObserveCommit(0, nil)
	metrics.RecordApplyResult(store.ApplyStatusApplied)
	if metrics.WrapStore(nil) != nil {
		t.Fatal("nil store should stay nil")
	}
	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if recorder.Code != 404 {
		t.Fatalf("nil metrics status = %d, want 404", recorder.Code)
	}
}
