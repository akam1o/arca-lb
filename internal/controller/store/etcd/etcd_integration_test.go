//go:build integration

package etcd

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/testsuite"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func integrationEndpoints() []string {
	if value := os.Getenv("ETCD_ENDPOINTS"); value != "" {
		return []string{value}
	}
	return []string{"http://127.0.0.1:2379"}
}

func newIntegrationStore(t *testing.T) (*Store, string) {
	t.Helper()
	prefix := fmt.Sprintf("/arca-lb/controller/v1-test-%d", time.Now().UnixNano())
	st, err := New(context.Background(), Config{Endpoints: integrationEndpoints(), KeyPrefix: prefix, DialTimeout: 3 * time.Second, RequestTimeout: 3 * time.Second})
	if err != nil {
		t.Skipf("etcd unavailable at %v: %v", integrationEndpoints(), err)
	}
	cleanupClient, _ := clientv3.New(clientv3.Config{Endpoints: integrationEndpoints()})
	t.Cleanup(func() {
		if cleanupClient != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = cleanupClient.Delete(ctx, prefix, clientv3.WithPrefix())
			_ = cleanupClient.Close()
		}
		_ = st.Close()
	})
	return st, prefix
}

func integrationVIP(namespace, name, address, clusterRef, owner string) store.VirtualIP {
	return store.VirtualIP{
		Namespace: namespace, Name: name, ClusterRef: clusterRef, Owner: owner,
		Spec: v1alpha1.VirtualIPSpec{
			ClusterRef: clusterRef, Address: address, Port: 80, Protocol: v1alpha1.ProtocolTCP,
			EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
	}
}

func TestEtcdStoreImportIdempotencyWatchAndFailedRead(t *testing.T) {
	ctx := context.Background()
	st, _ := newIntegrationStore(t)
	target := store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes, Region: "tokyo"}
	clusters := []store.LBCluster{{Name: "public", TargetRef: "k8s-a", Nodes: []string{"lb1", "lb2"}}}
	vips := []store.VirtualIP{integrationVIP("default", "web", "10.80.0.100", "public", "")}

	watch, err := st.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	first, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if !first.Changed || first.Revision != 1 {
		t.Fatalf("first import = %+v, want revision 1", first)
	}
	select {
	case event := <-watch:
		if event.Revision != 1 {
			t.Fatalf("watch event revision = %d, want 1", event.Revision)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for etcd watch event")
	}
	second, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if second.Changed || second.Revision != 1 {
		t.Fatalf("second import = %+v, want idempotent revision 1", second)
	}
	got, err := st.GetVIP(ctx, "default", "web")
	if err != nil || got.Owner != "kubernetes" || got.ClusterRef != "public" || got.Spec.Address != "10.80.0.100" {
		t.Fatalf("GetVIP = %+v err=%v", got, err)
	}
	agent := store.AgentRegistration{AgentUUID: "11111111-1111-1111-1111-111111111111", TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", AuthIdentity: "spiffe://arca/agent/lb1"}
	agentResult, err := store.UpsertAgent(ctx, st, agent)
	if err != nil || agentResult.Revision != 1 {
		t.Fatalf("UpsertAgent = %+v err=%v", agentResult, err)
	}
	reportResult, err := store.PutAgentReport(ctx, st, store.AgentReport{AgentUUID: agent.AgentUUID, Revision: 1, Status: store.ApplyStatusApplied})
	if err != nil || reportResult.Revision != 1 {
		t.Fatalf("PutAgentReport = %+v err=%v", reportResult, err)
	}
	select {
	case event := <-watch:
		t.Fatalf("unexpected etcd watch event for agent/report change: %+v", event)
	default:
	}
	report, err := st.GetAgentReport(ctx, agent.AgentUUID)
	if err != nil || report.Status != store.ApplyStatusApplied || report.Revision != 1 {
		t.Fatalf("GetAgentReport = %+v err=%v", report, err)
	}

	// Intentional deletion of all VIPs advances the config revision and returns an empty list.
	pruned, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, nil, true)
	if err != nil || !pruned.Changed || pruned.Revision != 2 {
		t.Fatalf("prune import = %+v err=%v", pruned, err)
	}
	list, err := st.ListVIPs(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("ListVIPs after prune = %+v err=%v", list, err)
	}

	// A failed read must return an error, never an empty list that could be mistaken for deletion.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := st.ListVIPs(ctx); err == nil {
		t.Fatal("ListVIPs on closed etcd client returned nil error")
	}
}

func TestEtcdStoreRestartPersistsConfiguration(t *testing.T) {
	ctx := context.Background()
	st, prefix := newIntegrationStore(t)
	target := store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes}
	clusters := []store.LBCluster{{Name: "public", TargetRef: "k8s-a", Nodes: []string{"lb1"}}}
	vips := []store.VirtualIP{integrationVIP("default", "web", "10.80.0.100", "public", "")}
	if _, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true); err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	restarted, err := New(ctx, Config{Endpoints: integrationEndpoints(), KeyPrefix: prefix, DialTimeout: 3 * time.Second, RequestTimeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	defer restarted.Close()
	rev, err := restarted.GetRevision(ctx)
	if err != nil || rev != 1 {
		t.Fatalf("revision after restart = %d err=%v, want 1", rev, err)
	}
	got, err := restarted.ListVIPs(ctx)
	if err != nil || len(got) != 1 || got[0].Name != "web" || got[0].ClusterRef != "public" {
		t.Fatalf("VIPs after restart = %+v err=%v", got, err)
	}
}

func TestEtcdStoreSharedSuite(t *testing.T) {
	testsuite.Run(t, func(t *testing.T) store.Store {
		st, _ := newIntegrationStore(t)
		return st
	})
}
