package status

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestUpdateVIPStatusEmitsConditionEvents(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	vip := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web", UID: types.UID("vip-1"), Generation: 2},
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
	recorder := record.NewFakeRecorder(10)
	updater := &Updater{
		client:   k8sClient,
		recorder: recorder,
		agentID:  "node-a",
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if err := updater.UpdateVIPStatus(context.Background(), vip, []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}}); err != nil {
		t.Fatalf("UpdateVIPStatus: %v", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Changed") {
			t.Fatalf("event = %q, want condition change event", event)
		}
	case <-time.After(time.Second):
		t.Fatal("expected condition change event")
	}
}
