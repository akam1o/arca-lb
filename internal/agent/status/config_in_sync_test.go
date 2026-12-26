package status

import (
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRefreshAggregateStatusSetsConfigInSyncCondition(t *testing.T) {
	now := time.Now()
	fresh := metav1.NewTime(now.Add(-5 * time.Second))
	vip := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web", Generation: 4},
		Spec: v1alpha1.VirtualIPSpec{
			Address:  "203.0.113.10",
			Port:     80,
			Protocol: v1alpha1.ProtocolTCP,
			Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
		Status: v1alpha1.VirtualIPStatus{
			AgentStatuses: []v1alpha1.AgentStatus{{
				AgentID:            "node-a",
				ObservedGeneration: 4,
				HealthyBackends:    1,
				TotalBackends:      1,
				LastUpdateTime:     &fresh,
				TTLSeconds:         60,
				Conditions: []metav1.Condition{
					{Type: ConditionServing, Status: metav1.ConditionTrue, Reason: "Serving"},
					{Type: ConditionRouteAdvertised, Status: metav1.ConditionTrue, Reason: "Advertised"},
					{Type: ConditionDataPlaneReady, Status: metav1.ConditionTrue, Reason: "Applied"},
				},
			}},
		},
	}

	RefreshAggregateStatus(vip, 4, now, time.Minute)
	cond := meta.FindStatusCondition(vip.Status.Conditions, ConditionConfigInSync)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "InSync" {
		t.Fatalf("ConfigInSync = %+v, want True/InSync", cond)
	}

	stale := metav1.NewTime(now.Add(-2 * time.Minute))
	vip.Status.AgentStatuses[0].LastUpdateTime = &stale
	RefreshAggregateStatus(vip, 4, now, time.Minute)
	cond = meta.FindStatusCondition(vip.Status.Conditions, ConditionConfigInSync)
	if cond == nil || cond.Status != metav1.ConditionUnknown {
		t.Fatalf("ConfigInSync with expired agent = %+v, want Unknown", cond)
	}
}
