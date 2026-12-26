package status

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newWriteReductionUpdater(t *testing.T, now *time.Time) (*Updater, client.Client, *v1alpha1.VirtualIP) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	vip := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "default",
			Name:       "web",
			UID:        types.UID("vip-1"),
			Generation: 3,
		},
		Spec: v1alpha1.VirtualIPSpec{
			Address:  "203.0.113.10",
			Port:     80,
			Protocol: v1alpha1.ProtocolTCP,
			Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.VirtualIP{}).
		WithObjects(vip).
		Build()
	updater := &Updater{
		client:         k8sClient,
		agentID:        "node-a",
		agentStatusTTL: 2 * time.Minute,
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:            func() time.Time { return *now },
	}
	return updater, k8sClient, vip
}

func TestUpdateVIPStatusSkipsRedundantWritesWithinRefreshInterval(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	updater, k8sClient, vip := newWriteReductionUpdater(t, &now)
	healthy := []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}}
	serving := metav1.Condition{Type: ConditionServing, Status: metav1.ConditionTrue, Reason: "BackendsHealthy", Message: "healthy"}

	if err := updater.UpdateVIPStatus(context.Background(), vip, healthy, serving); err != nil {
		t.Fatalf("first UpdateVIPStatus: %v", err)
	}
	var got v1alpha1.VirtualIP
	key := types.NamespacedName{Namespace: "default", Name: "web"}
	if err := k8sClient.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Status.AgentStatuses[0].LastUpdateTime.Time.Equal(now) {
		t.Fatalf("first LastUpdateTime = %v, want %v", got.Status.AgentStatuses[0].LastUpdateTime, now)
	}

	now = now.Add(10 * time.Second)
	if err := updater.UpdateVIPStatus(context.Background(), vip, healthy, serving); err != nil {
		t.Fatalf("redundant UpdateVIPStatus: %v", err)
	}
	if err := k8sClient.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Status.AgentStatuses[0].LastUpdateTime.Time.Equal(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("redundant write changed LastUpdateTime to %v", got.Status.AgentStatuses[0].LastUpdateTime)
	}

	// Refresh after half the TTL even when state is unchanged.
	now = now.Add(51 * time.Second)
	if err := updater.UpdateVIPStatus(context.Background(), vip, healthy, serving); err != nil {
		t.Fatalf("refresh UpdateVIPStatus: %v", err)
	}
	if err := k8sClient.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Status.AgentStatuses[0].LastUpdateTime.Time.Equal(now) {
		t.Fatalf("refresh LastUpdateTime = %v, want %v", got.Status.AgentStatuses[0].LastUpdateTime, now)
	}

	// A health change is written immediately.
	now = now.Add(1 * time.Second)
	down := metav1.Condition{Type: ConditionServing, Status: metav1.ConditionFalse, Reason: "NoHealthyBackends", Message: "down"}
	if err := updater.UpdateVIPStatus(context.Background(), vip, nil, down); err != nil {
		t.Fatalf("health change UpdateVIPStatus: %v", err)
	}
	if err := k8sClient.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status.HealthyBackends != 0 {
		t.Fatalf("HealthyBackends = %d, want 0", got.Status.HealthyBackends)
	}
	if !got.Status.AgentStatuses[0].LastUpdateTime.Time.Equal(now) {
		t.Fatalf("health change LastUpdateTime = %v, want %v", got.Status.AgentStatuses[0].LastUpdateTime, now)
	}
}

func TestUpdateHealthCheckConditionSkipsDuplicateWrite(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	updater, k8sClient, vip := newWriteReductionUpdater(t, &now)
	condition := metav1.Condition{Type: ConditionHealthCheckReady, Status: metav1.ConditionTrue, Reason: "Configured", Message: "Health check configured"}
	if err := updater.UpdateHealthCheckCondition(context.Background(), vip, condition); err != nil {
		t.Fatalf("first UpdateHealthCheckCondition: %v", err)
	}
	var got v1alpha1.VirtualIP
	key := types.NamespacedName{Namespace: "default", Name: "web"}
	if err := k8sClient.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	rv := got.ResourceVersion
	now = now.Add(5 * time.Second)
	if err := updater.UpdateHealthCheckCondition(context.Background(), vip, condition); err != nil {
		t.Fatalf("duplicate UpdateHealthCheckCondition: %v", err)
	}
	if err := k8sClient.Get(context.Background(), key, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ResourceVersion != rv {
		t.Fatalf("duplicate health check condition wrote status: resourceVersion %s -> %s", rv, got.ResourceVersion)
	}
}
