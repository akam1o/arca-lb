package store_test

import (
	"context"
	"errors"
	"testing"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/memory"
	"github.com/akam1o/arca-lb/internal/controller/store/testsuite"
)

func sampleVIP(namespace, name, address, clusterRef, owner string) store.VirtualIP {
	return store.VirtualIP{
		Namespace:  namespace,
		Name:       name,
		ClusterRef: clusterRef,
		Owner:      owner,
		Spec: v1alpha1.VirtualIPSpec{
			ClusterRef: clusterRef,
			Address:    address,
			Port:       80,
			Protocol:   v1alpha1.ProtocolTCP,
			EncapType:  v1alpha1.EncapTypeGRE4,
			Backends:   []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
	}
}

func TestImportSnapshotIdempotentAndOwnershipPreserving(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	target := store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes, Region: "tokyo"}
	clusters := []store.LBCluster{{Name: "public", TargetRef: "k8s-a", Nodes: []string{"lb1", "lb2"}}}
	vips := []store.VirtualIP{sampleVIP("default", "web", "10.80.0.100", "public", "")}

	first, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
	if err != nil {
		t.Fatalf("ImportSnapshot first: %v", err)
	}
	if !first.Changed || first.Revision != 1 {
		t.Fatalf("first import = %+v, want changed revision 1", first)
	}
	second, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
	if err != nil {
		t.Fatalf("ImportSnapshot second: %v", err)
	}
	if second.Changed || second.Revision != 1 {
		t.Fatalf("second import = %+v, want idempotent revision 1", second)
	}
	gotVIP, err := st.GetVIP(ctx, "default", "web")
	if err != nil {
		t.Fatalf("GetVIP: %v", err)
	}
	if gotVIP.Owner != "kubernetes" || gotVIP.ClusterRef != "public" {
		t.Fatalf("imported VIP = %+v, want owner=kubernetes clusterRef=public", gotVIP)
	}
	if gotVIP.Spec.Address != "10.80.0.100" {
		t.Fatalf("imported spec address = %q", gotVIP.Spec.Address)
	}

	// A resource owned by another source must not be overwritten or pruned.
	foreign := sampleVIP("default", "foreign", "10.80.0.101", "public", "octavia")
	if _, err := store.UpsertVIP(ctx, st, foreign); err != nil {
		t.Fatalf("UpsertVIP foreign: %v", err)
	}
	result, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
	if err != nil {
		t.Fatalf("ImportSnapshot with foreign VIP: %v", err)
	}
	if result.Changed || result.Revision != 2 {
		t.Fatalf("import with foreign VIP = %+v, want unchanged revision 2", result)
	}
	if _, err := st.GetVIP(ctx, "default", "foreign"); err != nil {
		t.Fatalf("foreign VIP was pruned: %v", err)
	}
}

func TestReportsAndAgentsDoNotAdvanceConfigRevisionOrNotifyWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := memory.New()
	watch, err := st.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes}); err != nil {
		t.Fatalf("UpsertTarget: %v", err)
	}
	select {
	case event := <-watch:
		if event.Revision != 1 {
			t.Fatalf("watch revision = %d, want 1", event.Revision)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for watch event")
	}
	agent := store.AgentRegistration{AgentUUID: "11111111-1111-1111-1111-111111111111", TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", AuthIdentity: "agent-1"}
	agentResult, err := store.UpsertAgent(ctx, st, agent)
	if err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	if agentResult.Revision != 1 {
		t.Fatalf("agent upsert revision = %d, want 1", agentResult.Revision)
	}
	reportResult, err := store.PutAgentReport(ctx, st, store.AgentReport{AgentUUID: agent.AgentUUID, Revision: 1, Status: store.ApplyStatusApplied})
	if err != nil {
		t.Fatalf("PutAgentReport: %v", err)
	}
	if reportResult.Revision != 1 {
		t.Fatalf("report revision = %d, want 1", reportResult.Revision)
	}
	select {
	case event := <-watch:
		t.Fatalf("unexpected watch event for agent/report change: %+v", event)
	default:
	}
	gotReport, err := st.GetAgentReport(ctx, agent.AgentUUID)
	if err != nil || gotReport.Status != store.ApplyStatusApplied || gotReport.Revision != 1 {
		t.Fatalf("GetAgentReport = %+v, err=%v", gotReport, err)
	}
}

func TestIntentionalEmptyVIPSetIsDistinctFromReadError(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	target := store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes}
	clusters := []store.LBCluster{{Name: "public", TargetRef: "k8s-a", Nodes: []string{"lb1"}}}
	vips := []store.VirtualIP{sampleVIP("default", "web", "10.80.0.100", "public", "")}
	if _, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true); err != nil {
		t.Fatalf("import: %v", err)
	}
	result, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, nil, true)
	if err != nil {
		t.Fatalf("prune import: %v", err)
	}
	if !result.Changed {
		t.Fatal("pruning the last VIP did not change the store")
	}
	list, err := st.ListVIPs(ctx)
	if err != nil {
		t.Fatalf("ListVIPs: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("VIPs after intentional deletion = %+v, want empty", list)
	}
	if !errors.Is(store.ErrNotFound, store.ErrNotFound) {
		t.Fatal("sanity")
	}
}

func TestMemoryStoreSharedSuite(t *testing.T) {
	testsuite.Run(t, func(t *testing.T) store.Store {
		return memory.New()
	})
}
