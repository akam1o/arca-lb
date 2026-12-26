package webhook

import (
	"context"
	"strings"
	"testing"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newWebhookScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return scheme
}

func TestVirtualIPWebhookRejectsReassignmentAndInvalidPlacement(t *testing.T) {
	scheme := newWebhookScheme(t)
	cluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "internal"},
		Spec: v1alpha1.LBClusterSpec{
			Nodes:             []string{"lb03"},
			AllowedNamespaces: []string{"default"},
			VIPRanges:         []string{"10.82.0.0/24"},
		},
		Status: v1alpha1.LBClusterStatus{Active: true},
	}
	oldVIP := validVIP()
	oldVIP.Namespace = "default"
	oldVIP.Name = "web"
	oldVIP.Spec.Address = "10.82.0.10"
	oldVIP.Spec.ClusterRef = "internal"
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, oldVIP).Build()
	validator := &VirtualIPValidator{Client: client}

	reassigned := oldVIP.DeepCopy()
	reassigned.Spec.ClusterRef = "default"
	if _, err := validator.ValidateUpdate(context.Background(), oldVIP, reassigned); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("ValidateUpdate reassignment error = %v, want immutable rejection", err)
	}

	unknown := oldVIP.DeepCopy()
	unknown.Name = "unknown"
	unknown.Spec.ClusterRef = "missing"
	if _, err := validator.ValidateCreate(context.Background(), unknown); err == nil || !strings.Contains(err.Error(), "UnknownCluster") {
		t.Fatalf("ValidateCreate unknown cluster error = %v", err)
	}

	outOfRange := oldVIP.DeepCopy()
	outOfRange.Name = "range"
	outOfRange.Spec.Address = "10.83.0.10"
	if _, err := validator.ValidateCreate(context.Background(), outOfRange); err == nil || !strings.Contains(err.Error(), "AddressOutOfRange") {
		t.Fatalf("ValidateCreate out-of-range error = %v", err)
	}

	validNew := oldVIP.DeepCopy()
	validNew.Name = "valid-new"
	validNew.Spec.Address = "10.82.0.11"
	if _, err := validator.ValidateCreate(context.Background(), validNew); err != nil {
		t.Fatalf("ValidateCreate valid VIP: %v", err)
	}
}

func TestLBClusterWebhookRejectsOverlapAndInUseDelete(t *testing.T) {
	scheme := newWebhookScheme(t)
	a := &v1alpha1.LBCluster{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1alpha1.LBClusterSpec{Nodes: []string{"lb1", "lb2"}}}
	vip := validVIP()
	vip.Namespace = "default"
	vip.Name = "web"
	vip.Spec.ClusterRef = "a"
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, vip).Build()
	validator := &LBClusterValidator{Client: client}

	overlap := &v1alpha1.LBCluster{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: v1alpha1.LBClusterSpec{Nodes: []string{"lb2"}}}
	if _, err := validator.ValidateCreate(context.Background(), overlap); err == nil || !strings.Contains(err.Error(), "NodeOverlap") {
		t.Fatalf("ValidateCreate overlap error = %v", err)
	}
	if _, err := validator.ValidateDelete(context.Background(), a); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("ValidateDelete in-use error = %v", err)
	}
}
