package registration

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/akam1o/arca-lb/internal/lbcluster"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestRegistrarCreatesAndRenewsLease(t *testing.T) {
	client := fake.NewSimpleClientset()
	reg := NewWithClient(client, "arca-lb-system", "lb01", "lb01", "0.15.0", time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := reg.RegisterOnce(context.Background()); err != nil {
		t.Fatalf("RegisterOnce: %v", err)
	}
	lease, err := client.CoordinationV1().Leases("arca-lb-system").Get(context.Background(), lbcluster.AgentLeaseName("lb01"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get lease: %v", err)
	}
	if lease.Annotations[lbcluster.AnnotationClusterCapable] != "true" {
		t.Fatalf("capable annotation = %q", lease.Annotations[lbcluster.AnnotationClusterCapable])
	}
	if lease.Annotations[lbcluster.AnnotationAgentVersion] != "0.15.0" {
		t.Fatalf("version annotation = %q", lease.Annotations[lbcluster.AnnotationAgentVersion])
	}
	if lease.Spec.RenewTime == nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "lb01" {
		t.Fatalf("lease spec = %+v", lease.Spec)
	}

	firstRenew := lease.Spec.RenewTime.Time
	reg.now = func() time.Time { return firstRenew.Add(5 * time.Second) }
	if err := reg.RegisterOnce(context.Background()); err != nil {
		t.Fatalf("second RegisterOnce: %v", err)
	}
	lease, err = client.CoordinationV1().Leases("arca-lb-system").Get(context.Background(), lbcluster.AgentLeaseName("lb01"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get lease: %v", err)
	}
	if !lease.Spec.RenewTime.Time.Equal(firstRenew.Add(5 * time.Second)) {
		t.Fatalf("renew time = %v, want %v", lease.Spec.RenewTime.Time, firstRenew.Add(5*time.Second))
	}
}
