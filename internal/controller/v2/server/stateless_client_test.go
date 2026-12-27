package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/agent/dataplane"
	"github.com/akam1o/arca-lb/internal/agent/routing"
	"github.com/akam1o/arca-lb/internal/agent/stateless"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/memory"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
)

func TestStatelessAgentClientStreamsAppliesAndReports(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))

	certFile, keyFile := pki.clientFiles(t, "spiffe://arca/agent/lb1")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	applier := stateless.NewApplier(dataplane.NewNoop(), routing.NewNoop(), nil, logger)
	client, err := stateless.NewClient(stateless.ClientConfig{
		Endpoint:          tc.addr,
		CertFile:          certFile,
		KeyFile:           keyFile,
		CAFile:            pki.caFile,
		TargetRef:         "k8s-a",
		ClusterRef:        "public",
		NodeName:          "lb1",
		Version:           "0.18.0",
		Capabilities:      []string{"controller-source", "full-snapshot", "ack-nack", "stateless"},
		HeartbeatInterval: 20 * time.Millisecond,
		ReconnectMin:      10 * time.Millisecond,
		ReconnectMax:      50 * time.Millisecond,
	}, applier, logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synced := make(chan int64, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(ctx, func() { synced <- client.LastAppliedRevision() })
	}()

	select {
	case rev := <-synced:
		if rev != 1 {
			t.Fatalf("first applied revision = %d, want 1", rev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first stateless snapshot")
	}
	agentUUID := client.AgentUUID()
	if agentUUID == "" {
		t.Fatal("client did not retain enrolled UUID")
	}
	waitReport := func(wantRev int64, wantStatus pb.ApplyStatus) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			resp, err := mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agentUUID})
			if err == nil && resp.GetFound() && resp.GetReport().GetRevision() == wantRev && resp.GetReport().GetStatus() == wantStatus {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("report = %+v err=%v, want revision %d status %v", resp, err, wantRev, wantStatus)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitReport(1, pb.ApplyStatus_APPLY_STATUS_APPLIED)

	// Commit revision 2 and verify the stateless client applies and ACKs it.
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     []*pb.VirtualIPConfig{testVIP("default", "web", "public", "10.80.0.100"), testVIP("default", "web2", "public", "10.80.0.101")},
		Prune:    true,
	}); err != nil {
		t.Fatalf("revision 2 import: %v", err)
	}
	select {
	case rev := <-synced:
		if rev != 2 {
			t.Fatalf("second applied revision = %d, want 2", rev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revision 2 snapshot")
	}
	waitReport(2, pb.ApplyStatus_APPLY_STATUS_APPLIED)
	if applier.LastGoodCount() != 2 {
		t.Fatalf("applier last good count = %d, want 2", applier.LastGoodCount())
	}

	// Capability negotiation is persisted on the AgentRegistration.
	agentsResp, err := mgmt.ListAgentRegistrations(context.Background(), &pb.ListAgentRegistrationsRequest{})
	if err != nil || len(agentsResp.GetAgents()) != 1 || !hasString(agentsResp.GetAgents()[0].GetCapabilities(), "stateless") {
		t.Fatalf("ListAgentRegistrations = %+v err=%v", agentsResp, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stateless client did not stop after context cancellation")
	}
}

type trackingDP struct {
	dataplane.DataPlane
	calls atomic.Int64
}

func (d *trackingDP) ApplyVIP(ctx context.Context, vip *v1alpha1.VirtualIP, healthy []v1alpha1.BackendSpec) error {
	d.calls.Add(1)
	return d.DataPlane.ApplyVIP(ctx, vip, healthy)
}
func (d *trackingDP) RemoveVIP(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	d.calls.Add(1)
	return d.DataPlane.RemoveVIP(ctx, vip)
}

type trackingRouter struct {
	routing.Router
	calls atomic.Int64
}

func (r *trackingRouter) AnnounceVIP(ctx context.Context, address string) error {
	r.calls.Add(1)
	return r.Router.AnnounceVIP(ctx, address)
}
func (r *trackingRouter) WithdrawVIP(ctx context.Context, address string) error {
	r.calls.Add(1)
	return r.Router.WithdrawVIP(ctx, address)
}

func TestStatelessAgentStartupWithUnreachableControllerPreservesRetainedState(t *testing.T) {
	pki := newTestPKI(t)
	certFile, keyFile := pki.clientFiles(t, "spiffe://arca/agent/lb1")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dp := &trackingDP{DataPlane: dataplane.NewNoop()}
	router := &trackingRouter{Router: routing.NewNoop()}
	applier := stateless.NewApplier(dp, router, nil, logger)
	client, err := stateless.NewClient(stateless.ClientConfig{
		Endpoint: "127.0.0.1:1", CertFile: certFile, KeyFile: keyFile, CAFile: pki.caFile,
		TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", Version: "0.18.0",
		Capabilities: []string{"controller-source"}, HeartbeatInterval: 20 * time.Millisecond,
		ReconnectMin: 10 * time.Millisecond, ReconnectMax: 20 * time.Millisecond,
	}, applier, logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = client.Run(ctx, nil)
	if dp.calls.Load() != 0 || router.calls.Load() != 0 || applier.LastGoodCount() != 0 {
		t.Fatalf("unreachable Controller touched retained state: dp=%d router=%d good=%d", dp.calls.Load(), router.calls.Load(), applier.LastGoodCount())
	}
}

func hasString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestStatelessClientReconnectDeltaAfterControllerOutage(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	first := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(first.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))

	certFile, keyFile := pki.clientFiles(t, "spiffe://arca/agent/lb1")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dp := &trackingDP{DataPlane: dataplane.NewNoop()}
	router := &trackingRouter{Router: routing.NewNoop()}
	applier := stateless.NewApplier(dp, router, nil, logger)
	client, err := stateless.NewClient(stateless.ClientConfig{
		Endpoint: first.addr, CertFile: certFile, KeyFile: keyFile, CAFile: pki.caFile,
		TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", Version: "0.18.0",
		Capabilities:      []string{"controller-source", "full-snapshot", "ack-nack", "stateless"},
		HeartbeatInterval: 20 * time.Millisecond, ReconnectMin: 10 * time.Millisecond, ReconnectMax: 30 * time.Millisecond,
	}, applier, logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synced := make(chan int64, 8)
	go func() {
		_ = client.Run(ctx, func() { synced <- client.LastAppliedRevision() })
	}()
	waitRevision := func(want int64) time.Duration {
		t.Helper()
		start := time.Now()
		for {
			select {
			case rev := <-synced:
				if rev == want {
					return time.Since(start)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for revision %d", want)
			}
		}
	}
	waitRevision(1)

	// Controller outage: committed changes cannot be delivered yet, but the
	// running Agent keeps its last good configuration and forwarding state.
	endpoint := first.addr
	first.stop()
	time.Sleep(80 * time.Millisecond)
	if applier.LastGoodCount() != 1 || dp.calls.Load() == 0 || router.calls.Load() == 0 {
		t.Fatalf("state lost during Controller outage: good=%d dpCalls=%d routerCalls=%d", applier.LastGoodCount(), dp.calls.Load(), router.calls.Load())
	}
	if _, err := store.UpsertVIP(context.Background(), st, store.VirtualIP{
		Namespace: "default", Name: "web", ClusterRef: "public", Owner: "kubernetes",
		Spec: v1alpha1.VirtualIPSpec{ClusterRef: "public", Address: "10.80.0.100", Port: 80, Protocol: v1alpha1.ProtocolTCP, EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.7", Weight: 1}}},
	}); err != nil {
		t.Fatalf("commit during outage: %v", err)
	}

	// Restart the Controller on the same endpoint against the same storage. The
	// same Agent reconnects with base revision 1 and converges via delta.
	restarted := startTestControllerOn(t, pki, st, endpoint)
	_ = restarted
	reconnectStart := time.Now()
	select {
	case rev := <-synced:
		if rev != 2 {
			t.Fatalf("post-restart applied revision = %d, want 2", rev)
		}
		t.Logf("post-restart delta convergence: %s", time.Since(reconnectStart))
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for post-restart revision 2")
	}
}

type failOnceDP struct {
	dataplane.DataPlane
	remaining atomic.Int32
	attempts  atomic.Int64
}

func (d *failOnceDP) ApplyVIP(ctx context.Context, vip *v1alpha1.VirtualIP, healthy []v1alpha1.BackendSpec) error {
	d.attempts.Add(1)
	if d.remaining.Add(-1) >= 0 {
		return fmt.Errorf("data plane not ready")
	}
	return d.DataPlane.ApplyVIP(ctx, vip, healthy)
}

func TestStatelessClientRetriesAfterApplyFailure(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))

	certFile, keyFile := pki.clientFiles(t, "spiffe://arca/agent/lb1")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dp := &failOnceDP{DataPlane: dataplane.NewNoop()}
	dp.remaining.Store(1)
	applier := stateless.NewApplier(dp, routing.NewNoop(), nil, logger)
	client, err := stateless.NewClient(stateless.ClientConfig{
		Endpoint: tc.addr, CertFile: certFile, KeyFile: keyFile, CAFile: pki.caFile,
		TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", Version: "0.20.0",
		Capabilities:      []string{"controller-source", "full-snapshot", "ack-nack", "stateless"},
		HeartbeatInterval: 20 * time.Millisecond, ReconnectMin: 10 * time.Millisecond, ReconnectMax: 20 * time.Millisecond,
	}, applier, logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synced := make(chan int64, 4)
	go func() {
		_ = client.Run(ctx, func() { synced <- client.LastAppliedRevision() })
	}()
	select {
	case rev := <-synced:
		if rev != 1 {
			t.Fatalf("applied revision = %d, want 1", rev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for retry after failed apply")
	}
	if dp.attempts.Load() < 2 {
		t.Fatalf("ApplyVIP attempts = %d, want at least 2 (failed then retried)", dp.attempts.Load())
	}
	if applier.LastGoodCount() != 1 {
		t.Fatalf("last good count = %d, want 1", applier.LastGoodCount())
	}
}

func TestStatelessClientAutoResolvesClusterAndReportsStatus(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))

	certFile, keyFile := pki.clientFiles(t, "spiffe://arca/agent/lb1")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	applier := stateless.NewApplier(dataplane.NewNoop(), routing.NewNoop(), nil, logger)
	client, err := stateless.NewClient(stateless.ClientConfig{
		Endpoint: tc.addr, CertFile: certFile, KeyFile: keyFile, CAFile: pki.caFile,
		TargetRef: "k8s-a", NodeName: "lb1", Version: "0.21.0",
		Capabilities:      []string{"controller-source", "full-snapshot", "ack-nack", "stateless"},
		HeartbeatInterval: 20 * time.Millisecond, StatusFreshness: 200 * time.Millisecond,
		ReconnectMin: 10 * time.Millisecond, ReconnectMax: 30 * time.Millisecond,
	}, applier, logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synced := make(chan int64, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(ctx, func() { synced <- client.LastAppliedRevision() })
	}()
	select {
	case rev := <-synced:
		if rev != 1 {
			t.Fatalf("applied revision = %d, want 1", rev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for auto-resolved snapshot")
	}
	agents, err := mgmt.ListAgentRegistrations(context.Background(), &pb.ListAgentRegistrationsRequest{})
	if err != nil || len(agents.GetAgents()) != 1 || agents.GetAgents()[0].GetClusterRef() != "public" {
		t.Fatalf("auto-resolved registration = %+v err=%v, want cluster public", agents, err)
	}
	status := client.Status(time.Now())
	if !status.Connected || !status.Fresh || status.AppliedRevision != 1 || status.LastSync.IsZero() || status.LastContact.IsZero() {
		t.Fatalf("client status = %+v, want connected/fresh revision 1 with timestamps", status)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not stop")
	}
	if status := client.Status(time.Now()); status.Connected {
		t.Fatalf("client status after shutdown = %+v, want disconnected", status)
	}
}

func TestStatelessClientReconnectRemovesVIPDeletedDuringOutage(t *testing.T) {
	for _, historyLoss := range []bool{false, true} {
		name := "delta"
		if historyLoss {
			name = "snapshot"
		}
		t.Run(name, func(t *testing.T) {
			pki := newTestPKI(t)
			st := memory.New()
			first := startTestController(t, pki, st)
			mgmt := pb.NewManagementServiceClient(first.dial(t, "operator"))
			importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))

			certFile, keyFile := pki.clientFiles(t, "spiffe://arca/agent/lb1")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			dp := dataplane.NewNoop()
			router := routing.NewNoop()
			applier := stateless.NewApplier(dp, router, nil, logger)
			client, err := stateless.NewClient(stateless.ClientConfig{
				Endpoint: first.addr, CertFile: certFile, KeyFile: keyFile, CAFile: pki.caFile,
				TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", Version: "0.21.0",
				Capabilities:      []string{"controller-source", "full-snapshot", "ack-nack", "stateless"},
				HeartbeatInterval: 20 * time.Millisecond, StatusFreshness: 500 * time.Millisecond,
				ReconnectMin: 10 * time.Millisecond, ReconnectMax: 30 * time.Millisecond,
			}, applier, logger)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer func() { _ = client.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			synced := make(chan int64, 4)
			go func() { _ = client.Run(ctx, func() { synced <- client.LastAppliedRevision() }) }()
			select {
			case rev := <-synced:
				if rev != 1 {
					t.Fatalf("first revision = %d, want 1", rev)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for initial snapshot")
			}
			state, err := dp.GetState(context.Background())
			if err != nil || len(state.VIPs) != 1 || !router.IsAnnounced("10.80.0.100") {
				t.Fatalf("initial dataplane state = %+v err=%v announced=%v", state, err, router.IsAnnounced("10.80.0.100"))
			}

			// Management outage: delete the VIP while the Agent cannot reach
			// the Controller. The running Agent keeps forwarding the old VIP.
			endpoint := first.addr
			first.stop()
			time.Sleep(80 * time.Millisecond)
			if state, err := dp.GetState(context.Background()); err != nil || len(state.VIPs) != 1 || !router.IsAnnounced("10.80.0.100") {
				t.Fatalf("state lost during outage: %+v err=%v announced=%v", state, err, router.IsAnnounced("10.80.0.100"))
			}
			if _, err := st.Commit(context.Background(), store.ChangeSet{
				VIPsDelete: []store.VIPKey{{Namespace: "default", Name: "web"}},
			}); err != nil {
				t.Fatalf("delete VIP during outage: %v", err)
			}
			if historyLoss {
				if err := st.PruneChanges(context.Background(), 2); err != nil {
					t.Fatalf("PruneChanges: %v", err)
				}
			}

			restarted := startTestControllerOn(t, pki, st, endpoint)
			_ = restarted
			reconnectStart := time.Now()
			select {
			case rev := <-synced:
				if rev != 2 {
					t.Fatalf("post-reconnect revision = %d, want 2", rev)
				}
				t.Logf("%s convergence after reconnect: %s", name, time.Since(reconnectStart))
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for reconnect convergence")
			}
			state, err = dp.GetState(context.Background())
			if err != nil || len(state.VIPs) != 0 {
				t.Fatalf("dataplane state after reconnect = %+v err=%v, want empty", state, err)
			}
			if router.IsAnnounced("10.80.0.100") {
				t.Fatal("route remained announced after VIP deletion converged")
			}
			if applier.LastGoodCount() != 0 {
				t.Fatalf("last good VIP count = %d, want 0", applier.LastGoodCount())
			}
			status := client.Status(time.Now())
			if !status.Connected || !status.Fresh || status.AppliedRevision != 2 || time.Since(status.LastSync) > time.Second {
				t.Fatalf("client status after reconnect = %+v", status)
			}
		})
	}
}
