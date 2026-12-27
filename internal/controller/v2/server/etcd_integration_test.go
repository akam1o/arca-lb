//go:build integration

package server

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store/etcd"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestControllerEtcdRestartRebuildsSamePlacement(t *testing.T) {
	endpoints := []string{"http://127.0.0.1:2379"}
	if value := os.Getenv("ETCD_ENDPOINTS"); value != "" {
		endpoints = []string{value}
	}
	prefix := fmt.Sprintf("/arca-lb/controller/v1-server-test-%d", time.Now().UnixNano())
	ctx := context.Background()
	st, err := etcd.New(ctx, etcd.Config{Endpoints: endpoints, KeyPrefix: prefix, DialTimeout: 3 * time.Second, RequestTimeout: 3 * time.Second})
	if err != nil {
		t.Skipf("etcd unavailable at %v: %v", endpoints, err)
	}
	cleanupClient, _ := clientv3.New(clientv3.Config{Endpoints: endpoints})
	defer func() {
		if cleanupClient != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = cleanupClient.Delete(cctx, prefix, clientv3.WithPrefix())
			_ = cleanupClient.Close()
		}
	}()

	pki := newTestPKI(t)
	first := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(first.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))
	agentConn := first.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	before := recvMessage(t, stream).GetSnapshot()
	if before == nil || before.Revision != 1 || len(before.Vips) != 1 || before.Vips[0].Name != "web" {
		t.Fatalf("snapshot before restart = %+v", before)
	}
	first.stop()
	_ = st.Close()

	restartedStore, err := etcd.New(ctx, etcd.Config{Endpoints: endpoints, KeyPrefix: prefix, DialTimeout: 3 * time.Second, RequestTimeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("reopen etcd store: %v", err)
	}
	defer restartedStore.Close()
	restarted := startTestController(t, pki, restartedStore)
	restartedConn := restarted.dial(t, "spiffe://arca/agent/lb1")
	restartedStream := openStream(t, restartedConn, agent.AgentUuid, 0)
	after := recvMessage(t, restartedStream).GetSnapshot()
	if after == nil || after.Revision != before.Revision || len(after.Vips) != 1 || after.Vips[0].Address != before.Vips[0].Address || after.Cluster.GetName() != before.Cluster.GetName() {
		t.Fatalf("snapshot after etcd-backed Controller restart = %+v, want %+v", after, before)
	}

	// A committed change after restart is delivered to the same placement.
	mgmt2 := pb.NewManagementServiceClient(restarted.dial(t, "operator"))
	updated := testVIP("default", "web", "public", "10.80.0.100")
	updated.Backends = []*pb.BackendConfig{{Address: "10.0.0.9", Weight: 1}}
	resp, err := mgmt2.ImportSnapshot(ctx, &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     []*pb.VirtualIPConfig{updated}, Prune: true,
	})
	if err != nil || resp.Revision != 2 {
		t.Fatalf("post-restart import = %+v err=%v", resp, err)
	}
	delta := recvMessage(t, restartedStream).GetDelta()
	if delta == nil || delta.BaseRevision != 1 || delta.Revision != 2 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Backends[0].Address != "10.0.0.9" {
		t.Fatalf("post-restart update delta = %+v", delta)
	}
}
