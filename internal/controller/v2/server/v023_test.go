package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/memory"
	"github.com/akam1o/arca-lb/internal/controller/v2/config"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

func startV023Controller(t *testing.T, pki *testPKI, st store.Store, cfg *config.Config) *testController {
	t.Helper()
	cfg.GRPC.ListenAddress = "127.0.0.1:0"
	cfg.GRPC.CertFile = pki.serverFile
	cfg.GRPC.KeyFile = pki.keyFile
	cfg.GRPC.ClientCAFile = pki.caFile
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, st, logger)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(listener) }()
	tc := &testController{server: srv, listener: listener, addr: listener.Addr().String(), pki: pki}
	t.Cleanup(tc.stop)
	return tc
}

func (tc *testController) dialTLS(t *testing.T, tlsConfig *tls.Config) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(tc.addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatalf("dial TLS: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func newV023Config() *config.Config {
	return &config.Config{
		GRPC: config.GRPCConfig{
			ManagementIdentities: []string{"operator"},
		},
	}
}

func v023Spec(namespace, name, clusterRef, address string) v1alpha1.VirtualIPSpec {
	vip, err := vipFromProto(testVIP(namespace, name, clusterRef, address))
	if err != nil {
		panic(err)
	}
	return vip.Spec
}

func TestAgentCertificateRotationRevocationAndRetirement(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startV023Controller(t, pki, st, newV023Config())
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))

	identity := "spiffe://arca/agent/lb1"
	connA := tc.dial(t, identity)
	agent := enrollAgent(t, connA, "k8s-a", "public", "lb1")
	if agent.AgentUuid == "" {
		t.Fatal("enrollment returned empty UUID")
	}
	streamA := openStream(t, connA, agent.AgentUuid, 0)
	if snapshot := recvMessage(t, streamA).GetSnapshot(); snapshot == nil || snapshot.Revision != 1 {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}
	if err := streamA.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 1, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
		t.Fatalf("ACK: %v", err)
	}
	if ack := recvMessage(t, streamA).GetApplyAck(); ack == nil || !ack.Accepted {
		t.Fatalf("ACK response = %+v", ack)
	}

	// Rotate: a new certificate with the same identity takes over the existing
	// registration and revokes the previous fingerprint.
	tlsB := pki.newClientTLS(t, identity)
	connB := tc.dialTLS(t, tlsB)
	agentB := enrollAgent(t, connB, "k8s-a", "public", "lb1")
	if agentB.AgentUuid != agent.AgentUuid {
		t.Fatalf("rotated enrollment UUID = %s, want %s", agentB.AgentUuid, agent.AgentUuid)
	}
	if _, err := pb.NewAgentServiceClient(connA).Enroll(context.Background(), &pb.EnrollAgentRequest{
		AgentUuid: agent.AgentUuid, TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("old certificate enroll after rotation = %v, want PermissionDenied", err)
	}
	if err := streamA.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatalf("old stream heartbeat send: %v", err)
	}
	if _, err := streamA.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("old stream after rotation = %v, want PermissionDenied", err)
	}
	streamB := openStream(t, connB, agent.AgentUuid, 1)
	if msg := recvMessage(t, streamB); msg.GetDelta() == nil && msg.GetSnapshot() == nil {
		t.Fatalf("rotated stream message = %+v, want configuration", msg)
	}

	certA, err := x509.ParseCertificate(pki.clientTLS(t, identity).Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("parse old cert: %v", err)
	}
	certB, err := x509.ParseCertificate(tlsB.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("parse new cert: %v", err)
	}
	agents, err := mgmt.ListAgentRegistrations(context.Background(), &pb.ListAgentRegistrationsRequest{})
	if err != nil || len(agents.GetAgents()) != 1 {
		t.Fatalf("agents after rotation = %+v err=%v", agents, err)
	}
	got := agents.GetAgents()[0]
	if got.GetCertFingerprint() != certificateFingerprint(certB) || !hasString(got.GetRevokedFingerprints(), certificateFingerprint(certA)) {
		t.Fatalf("rotation fingerprints = %+v", got)
	}

	// Revocation is a retirement tombstone: reconnect and active streams are
	// rejected, and the identity cannot enroll again.
	revoked, err := mgmt.RevokeAgentRegistration(context.Background(), &pb.RevokeAgentRegistrationRequest{AgentUuid: agent.AgentUuid, Reason: "node retired"})
	if err != nil || !revoked.GetChanged() {
		t.Fatalf("RevokeAgentRegistration = %+v err=%v", revoked, err)
	}
	again, err := mgmt.RevokeAgentRegistration(context.Background(), &pb.RevokeAgentRegistrationRequest{AgentUuid: agent.AgentUuid})
	if err != nil || again.GetChanged() {
		t.Fatalf("idempotent RevokeAgentRegistration = %+v err=%v", again, err)
	}
	if _, err := pb.NewAgentServiceClient(connB).Enroll(context.Background(), &pb.EnrollAgentRequest{
		AgentUuid: agent.AgentUuid, TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("revoked enroll = %v, want PermissionDenied", err)
	}
	if err := streamB.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatalf("revoked stream heartbeat send: %v", err)
	}
	if _, err := streamB.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("revoked active stream = %v, want PermissionDenied", err)
	}
	agents, err = mgmt.ListAgentRegistrations(context.Background(), &pb.ListAgentRegistrationsRequest{})
	if err != nil || !agents.GetAgents()[0].GetRevoked() || agents.GetAgents()[0].GetRevocationReason() != "node retired" {
		t.Fatalf("revoked agent list = %+v err=%v", agents, err)
	}
}

func TestTargetAuthorizationIsolationForManagementAndREST(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	cfg := &config.Config{
		GRPC: config.GRPCConfig{ManagementIdentities: []string{"operator", "tenant-a"}},
		REST: config.RESTConfig{ListenAddress: "127.0.0.1:0", AllowedIdentities: []string{"operator", "tenant-a"}},
		Authorization: config.AuthorizationConfig{TargetPolicies: []config.TargetPolicy{
			{Identity: "operator", Targets: []string{"*"}},
			{Identity: "tenant-a", Targets: []string{"target-a"}},
		}},
	}
	tc := startV023Controller(t, pki, st, cfg)
	mgmtOp := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	mgmtTenant := pb.NewManagementServiceClient(tc.dial(t, "tenant-a"))
	ctx := context.Background()
	for _, target := range []*pb.DeploymentTarget{
		{Name: "target-a", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM},
		{Name: "target-b", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM},
	} {
		if _, err := mgmtOp.UpsertDeploymentTarget(ctx, &pb.UpsertDeploymentTargetRequest{Target: target}); err != nil {
			t.Fatalf("UpsertDeploymentTarget %s: %v", target.Name, err)
		}
	}
	for _, cluster := range []*pb.LBClusterConfig{
		{Name: "cluster-a", TargetRef: "target-a", Nodes: []string{"a1"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.80.0.0/24"}},
		{Name: "cluster-b", TargetRef: "target-b", Nodes: []string{"b1"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.82.0.0/24"}},
	} {
		if _, err := mgmtOp.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: cluster}); err != nil {
			t.Fatalf("UpsertLBCluster %s: %v", cluster.Name, err)
		}
	}
	if _, err := mgmtOp.UpsertAgentRegistration(ctx, &pb.UpsertAgentRegistrationRequest{Agent: &pb.AgentRegistration{
		AgentUuid: "11111111-1111-1111-1111-111111111111", TargetRef: "target-b", ClusterRef: "cluster-b", NodeName: "b1", AuthIdentity: "tenant-b-agent",
	}}); err != nil {
		t.Fatalf("operator register tenant-b agent: %v", err)
	}

	// Tenant A cannot place or modify resources on target B.
	if _, err := mgmtTenant.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: &pb.LBClusterConfig{
		Name: "cluster-b2", TargetRef: "target-b", Nodes: []string{"b2"},
	}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a cluster on target-b error = %v, want PermissionDenied", err)
	}
	if _, err := mgmtTenant.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: testVIP("default", "b-web", "cluster-b", "10.82.0.10")}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a VIP on target-b error = %v, want PermissionDenied", err)
	}
	if _, err := mgmtTenant.UpsertAgentRegistration(ctx, &pb.UpsertAgentRegistrationRequest{Agent: &pb.AgentRegistration{
		AgentUuid: "22222222-2222-2222-2222-222222222222", TargetRef: "target-b", ClusterRef: "cluster-b", NodeName: "b1", AuthIdentity: "tenant-a-agent",
	}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a agent registration on target-b error = %v, want PermissionDenied", err)
	}
	if _, err := mgmtTenant.DeleteLBCluster(ctx, &pb.DeleteLBClusterRequest{Name: "cluster-b"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a delete cluster-b error = %v, want PermissionDenied", err)
	}
	if _, err := mgmtTenant.ImportSnapshot(ctx, &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: &pb.DeploymentTarget{Name: "target-b", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a import target-b error = %v, want PermissionDenied", err)
	}
	if _, err := mgmtTenant.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: testVIP("default", "a-web", "cluster-a", "10.80.0.10")}); err != nil {
		t.Fatalf("tenant-a VIP on target-a: %v", err)
	}
	if _, err := mgmtOp.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: testVIP("default", "b-web", "cluster-b", "10.82.0.10")}); err != nil {
		t.Fatalf("operator VIP on target-b: %v", err)
	}
	clusters, err := mgmtTenant.ListLBClusters(ctx, &pb.ListLBClustersRequest{})
	if err != nil || len(clusters.GetClusters()) != 1 || clusters.GetClusters()[0].GetName() != "cluster-a" {
		t.Fatalf("tenant-a cluster list = %+v err=%v", clusters, err)
	}
	vips, err := mgmtTenant.ListVirtualIPs(ctx, &pb.ListVirtualIPsRequest{})
	if err != nil || len(vips.GetVips()) != 1 || vips.GetVips()[0].GetName() != "a-web" {
		t.Fatalf("tenant-a VIP list = %+v err=%v", vips, err)
	}
	agents, err := mgmtTenant.ListAgentRegistrations(ctx, &pb.ListAgentRegistrationsRequest{})
	if err != nil || len(agents.GetAgents()) != 0 {
		t.Fatalf("tenant-a agent list = %+v err=%v, want no target-b agents", agents, err)
	}
	if _, err := mgmtTenant.GetAgentReport(ctx, &pb.GetAgentReportRequest{AgentUuid: "11111111-1111-1111-1111-111111111111"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a target-b report error = %v, want PermissionDenied", err)
	}
	if _, err := mgmtTenant.RevokeAgentRegistration(ctx, &pb.RevokeAgentRegistrationRequest{AgentUuid: "11111111-1111-1111-1111-111111111111"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant-a target-b revoke error = %v, want PermissionDenied", err)
	}

	// REST target authorization applies to the certificate identity as well.
	rest, err := NewRESTServer(cfg, tc.server, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewRESTServer: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen REST: %v", err)
	}
	go func() { _ = rest.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = rest.Stop(ctx)
	})
	base := "https://" + listener.Addr().String()
	tenantClient := restHTTPClient(t, pki, "tenant-a")
	opClient := restHTTPClient(t, pki, "operator")
	bodyA := map[string]any{
		"metadata": map[string]any{"name": "rest-a", "namespace": "default"},
		"spec": map[string]any{"clusterRef": "cluster-a", "address": "10.80.0.11", "port": 80, "protocol": "TCP", "encapType": "GRE4",
			"backends": []map[string]any{{"address": "10.80.0.1", "weight": 1}}},
	}
	code, data := doREST(t, tenantClient, http.MethodPost, base+"/api/v1/vips", bodyA, nil)
	if code != http.StatusCreated {
		t.Fatalf("tenant-a REST create on target-a = %d %s, want 201", code, data)
	}
	bodyB := map[string]any{
		"metadata": map[string]any{"name": "rest-b", "namespace": "default"},
		"spec": map[string]any{"clusterRef": "cluster-b", "address": "10.82.0.11", "port": 80, "protocol": "TCP", "encapType": "GRE4",
			"backends": []map[string]any{{"address": "10.80.0.1", "weight": 1}}},
	}
	code, _ = doREST(t, tenantClient, http.MethodPost, base+"/api/v1/vips", bodyB, nil)
	if code != http.StatusForbidden {
		t.Fatalf("tenant-a REST create on target-b = %d, want 403", code)
	}
	code, data = doREST(t, opClient, http.MethodPost, base+"/api/v1/vips", bodyB, nil)
	if code != http.StatusCreated {
		t.Fatalf("operator REST create on target-b = %d %s, want 201", code, data)
	}
	code, data = doREST(t, tenantClient, http.MethodGet, base+"/api/v1/vips/default/rest-b", nil, nil)
	if code != http.StatusForbidden {
		t.Fatalf("tenant-a REST get target-b = %d %s, want 403", code, data)
	}
	code, data = doREST(t, tenantClient, http.MethodGet, base+"/api/v1/vips", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("tenant-a REST list = %d %s", code, data)
	}
	var listResp struct {
		Items []restVIPResponse `json:"items"`
	}
	if err := json.Unmarshal(data, &listResp); err != nil {
		t.Fatalf("decode REST list: %v", err)
	}
	for _, item := range listResp.Items {
		if item.Metadata.Name == "rest-b" {
			t.Fatalf("tenant-a REST list leaked target-b VIP: %+v", listResp.Items)
		}
	}
}

func TestRestoreReconciliationFencesRunningRevisionAndReconcilesRegistrations(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startV023Controller(t, pki, st, newV023Config())
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	ctx := context.Background()
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))
	// Preserve REST ownership and annotations in the restored store.
	restVIP := store.VirtualIP{
		Namespace: "default", Name: "rest-web", ClusterRef: "public", Owner: "rest:rest-client",
		Annotations: map[string]string{"arca.io/test": "restored"},
		Spec:        v023Spec("default", "rest-web", "public", "10.80.0.101"),
	}
	if _, err := st.Commit(ctx, store.ChangeSet{VIPsPut: []store.VirtualIP{restVIP}}); err != nil {
		t.Fatalf("seed REST-owned VIP: %v", err)
	}
	// A running Agent reconnects with revision 5 while the restored Controller
	// is at revision 2. It must not receive the stale snapshot.
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 5)
	if errMsg := recvMessage(t, stream).GetError(); errMsg == nil || errMsg.Code != "restore_reconciliation_required" || !errMsg.Retryable {
		t.Fatalf("restore blocked message = %+v", errMsg)
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("restore-blocked stream stayed open")
	}
	report, err := mgmt.GetAgentReport(ctx, &pb.GetAgentReportRequest{AgentUuid: agent.AgentUuid})
	if err != nil || !report.GetFound() || report.GetReport().GetRevision() != 5 || report.GetReport().GetStatus() != pb.ApplyStatus_APPLY_STATUS_FAILED {
		t.Fatalf("restore-blocked report = %+v err=%v", report, err)
	}
	// Invalid non-revoked registration is reconciled away; revoked tombstones remain.
	if _, err := store.UpsertAgent(ctx, st, store.AgentRegistration{
		AgentUUID: "22222222-2222-4222-8222-222222222222", TargetRef: "k8s-a", ClusterRef: "missing", NodeName: "lb9", AuthIdentity: "invalid-agent",
	}); err != nil {
		t.Fatalf("seed invalid agent: %v", err)
	}
	if _, err := store.UpsertAgent(ctx, st, store.AgentRegistration{
		AgentUUID: "33333333-3333-4333-8333-333333333333", TargetRef: "k8s-a", ClusterRef: "missing", NodeName: "lb8", AuthIdentity: "revoked-agent", Revoked: true,
	}); err != nil {
		t.Fatalf("seed revoked agent: %v", err)
	}
	reconcile, err := mgmt.ReconcileRestore(ctx, &pb.ReconcileRestoreRequest{})
	if err != nil {
		t.Fatalf("ReconcileRestore: %v", err)
	}
	if reconcile.GetPreviousRevision() != 2 || reconcile.GetMaxObservedRevision() != 5 || reconcile.GetNewRevision() != 6 || reconcile.GetAgentsRemoved() != 1 || reconcile.GetAgents() != 2 || !reconcile.GetForceSnapshot() {
		t.Fatalf("ReconcileRestore = %+v", reconcile)
	}
	rev, err := st.GetRevision(ctx)
	if err != nil || rev != 6 {
		t.Fatalf("revision after reconcile = %d err=%v, want 6", rev, err)
	}
	if _, err := st.GetAgent(ctx, "22222222-2222-4222-8222-222222222222"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("invalid registration survived reconcile: %v", err)
	}
	if _, err := st.GetAgent(ctx, "33333333-3333-4333-8333-333333333333"); err != nil {
		t.Fatalf("revoked tombstone lost during reconcile: %v", err)
	}
	storedVIP, err := st.GetVIP(ctx, "default", "rest-web")
	if err != nil || storedVIP.Owner != "rest:rest-client" || storedVIP.Annotations["arca.io/test"] != "restored" {
		t.Fatalf("ownership/annotations after reconcile = %+v err=%v", storedVIP, err)
	}
	// Reconnect after reconcile: forced full snapshot at the new revision.
	reconnect := openStream(t, agentConn, agent.AgentUuid, 5)
	snapshot := recvMessage(t, reconnect).GetSnapshot()
	if snapshot == nil || snapshot.Revision != 6 || len(snapshot.Vips) != 2 {
		t.Fatalf("post-reconcile snapshot = %+v, want full revision 6 with 2 VIPs", snapshot)
	}
	if err := reconnect.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 6, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
		t.Fatalf("post-reconcile ACK: %v", err)
	}
	if ack := recvMessage(t, reconnect).GetApplyAck(); ack == nil || !ack.Accepted {
		t.Fatalf("post-reconcile ACK response = %+v", ack)
	}
	records, err := st.ListChanges(ctx, 5, 10)
	if err != nil || len(records) != 1 || !records[0].Changes.ForceSnapshot {
		t.Fatalf("force snapshot history = %+v err=%v", records, err)
	}
}
