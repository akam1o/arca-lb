package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestUpdateStatusEmitsConditionChangeEvents(t *testing.T) {
	scheme := newTestScheme(t)
	vip := newTestVirtualIP("default", "web")
	vip.Spec.Backends = nil // Ready=False (NoBackends)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.VirtualIP{}).
		WithObjects(vip).
		Build()
	recorder := record.NewFakeRecorder(10)
	reconciler := &VirtualIPReconciler{
		Client:   k8sClient,
		Scheme:   scheme,
		Recorder: recorder,
	}

	if err := reconciler.updateStatus(context.Background(), vip); err != nil {
		t.Fatalf("updateStatus: %v", err)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "ReadyChanged") || !strings.Contains(event, "NoBackends") {
			t.Fatalf("event = %q, want ReadyChanged NoBackends", event)
		}
	case <-time.After(time.Second):
		t.Fatal("expected condition change event")
	}
}

func TestUpdateStatusDoesNotEmitUnchangedEvents(t *testing.T) {
	scheme := newTestScheme(t)
	vip := newTestVirtualIP("default", "web")
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.VirtualIP{}).
		WithObjects(vip).
		Build()
	recorder := record.NewFakeRecorder(10)
	reconciler := &VirtualIPReconciler{Client: k8sClient, Scheme: scheme, Recorder: recorder}

	if err := reconciler.updateStatus(context.Background(), vip); err != nil {
		t.Fatalf("first updateStatus: %v", err)
	}
	// Drain first event(s).
	for {
		select {
		case <-recorder.Events:
			continue
		default:
		}
		break
	}
	var got v1alpha1.VirtualIP
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "web"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := reconciler.updateStatus(context.Background(), &got); err != nil {
		t.Fatalf("second updateStatus: %v", err)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event on unchanged status: %q", event)
	case <-time.After(100 * time.Millisecond):
	}
}
