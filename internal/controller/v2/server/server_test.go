package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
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

type testPKI struct {
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	caPEM      []byte
	serverCert tls.Certificate
	serverFile string
	keyFile    string
	caFile     string
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "arca-lb-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		t.Fatalf("marshal server key: %v", err)
	}
	dir := t.TempDir()
	serverFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	caFile := filepath.Join(dir, "ca.crt")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(serverFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}), 0600); err != nil {
		t.Fatalf("write server cert: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER}), 0600); err != nil {
		t.Fatalf("write server key: %v", err)
	}
	if err := os.WriteFile(caFile, caPEM, 0600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	return &testPKI{
		caCert:     caCert,
		caKey:      caKey,
		caPEM:      caPEM,
		serverCert: tls.Certificate{Certificate: [][]byte{serverDER}, PrivateKey: serverKey},
		serverFile: serverFile,
		keyFile:    keyFile,
		caFile:     caFile,
	}
}

func (p *testPKI) clientTLS(t *testing.T, identity string) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: identity},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if parsed, err := url.Parse(identity); err == nil && parsed.Scheme != "" {
		template.URIs = []*url.URL{parsed}
	} else {
		template.DNSNames = []string{identity}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		t.Fatalf("create client cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatalf("load client keypair: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(p.caPEM)
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   "localhost",
		MinVersion:   tls.VersionTLS12,
	}
}

func (p *testPKI) clientFiles(t *testing.T, identity string) (string, string) {
	t.Helper()
	tlsCfg := p.clientTLS(t, identity)
	if len(tlsCfg.Certificates) == 0 || len(tlsCfg.Certificates[0].Certificate) == 0 {
		t.Fatal("client certificate missing")
	}
	key, ok := tlsCfg.Certificates[0].PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		t.Fatalf("unexpected client key type %T", tlsCfg.Certificates[0].PrivateKey)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "client.crt")
	keyFile := filepath.Join(dir, "client.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsCfg.Certificates[0].Certificate[0]}), 0600); err != nil {
		t.Fatalf("write client cert: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	return certFile, keyFile
}

type testController struct {
	server   *Server
	listener net.Listener
	addr     string
	pki      *testPKI
}

func startTestController(t *testing.T, pki *testPKI, st store.Store) *testController {
	t.Helper()
	cfg := &config.Config{
		GRPC: config.GRPCConfig{
			ListenAddress:        "127.0.0.1:0",
			CertFile:             pki.serverFile,
			KeyFile:              pki.keyFile,
			ClientCAFile:         pki.caFile,
			ManagementIdentities: []string{"operator"},
		},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, st, logger)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		_ = srv.Serve(listener)
	}()
	tc := &testController{server: srv, listener: listener, addr: listener.Addr().String(), pki: pki}
	t.Cleanup(func() { tc.stop() })
	return tc
}

func (tc *testController) stop() {
	if tc.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = tc.server.Stop(ctx)
		tc.server = nil
	}
}

func (tc *testController) dial(t *testing.T, identity string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(tc.addr, grpc.WithTransportCredentials(credentials.NewTLS(tc.pki.clientTLS(t, identity))))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func testTarget() *pb.DeploymentTarget {
	return &pb.DeploymentTarget{Name: "k8s-a", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES, Region: "tokyo", Owner: "kubernetes"}
}

func testCluster(name, target string, nodes ...string) *pb.LBClusterConfig {
	return &pb.LBClusterConfig{Name: name, TargetRef: target, Nodes: nodes, Owner: "kubernetes"}
}

func testVIP(namespace, name, clusterRef, address string) *pb.VirtualIPConfig {
	return &pb.VirtualIPConfig{
		Namespace:  namespace,
		Name:       name,
		ClusterRef: clusterRef,
		Owner:      "kubernetes",
		Address:    address,
		Port:       80,
		Protocol:   "TCP",
		EncapType:  "GRE4",
		Backends:   []*pb.BackendConfig{{Address: "10.0.0.1", Weight: 1}},
	}
}

func importInitial(t *testing.T, mgmt pb.ManagementServiceClient, vips ...*pb.VirtualIPConfig) *pb.ImportSnapshotResponse {
	t.Helper()
	resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source:   "kubernetes",
		Target:   testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     vips,
		Prune:    true,
	})
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	return resp
}

func enrollAgent(t *testing.T, conn *grpc.ClientConn, targetRef, clusterRef, nodeName string) *pb.EnrollAgentResponse {
	t.Helper()
	resp, err := pb.NewAgentServiceClient(conn).Enroll(context.Background(), &pb.EnrollAgentRequest{
		TargetRef: targetRef, ClusterRef: clusterRef, NodeName: nodeName, Version: "0.16.0", Capabilities: []string{"snapshot-v1"},
	})
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	return resp
}

func openStream(t *testing.T, conn *grpc.ClientConn, agentUUID string, lastApplied int64) pb.AgentService_StreamClient {
	t.Helper()
	stream, err := pb.NewAgentServiceClient(conn).Stream(context.Background())
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Hello{Hello: &pb.AgentHello{
		AgentUuid: agentUUID, LastAppliedRevision: lastApplied, Version: "0.16.0",
	}}}); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	return stream
}

func recvMessage(t *testing.T, stream pb.AgentService_StreamClient) *pb.ControllerMessage {
	t.Helper()
	msg, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	return msg
}

func TestControllerAcceptanceEnrollmentSnapshotAckNackHeartbeatAndIsolation(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmtConn := tc.dial(t, "operator")
	mgmt := pb.NewManagementServiceClient(mgmtConn)

	first := importInitial(t, mgmt,
		testVIP("default", "web", "public", "10.80.0.100"),
		testVIP("default", "db", "internal", "10.82.0.100"),
	)
	if !first.Changed || first.Revision != 1 {
		t.Fatalf("initial import = %+v, want changed revision 1", first)
	}
	second := importInitial(t, mgmt,
		testVIP("default", "web", "public", "10.80.0.100"),
		testVIP("default", "db", "internal", "10.82.0.100"),
	)
	if second.Changed || second.Revision != 1 {
		t.Fatalf("idempotent import = %+v, want unchanged revision 1", second)
	}

	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	enrolled := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	if enrolled.AgentUuid == "" || enrolled.AuthIdentity != "spiffe://arca/agent/lb1" {
		t.Fatalf("enrollment = %+v", enrolled)
	}
	if _, err := pb.NewAgentServiceClient(agentConn).Enroll(context.Background(), &pb.EnrollAgentRequest{
		TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb3",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("enroll node outside cluster code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}

	// Impersonation: another certificate identity presenting the enrolled UUID.
	impostorConn := tc.dial(t, "spiffe://arca/agent/impostor")
	impostorStream := openStream(t, impostorConn, enrolled.AgentUuid, 0)
	if _, err := impostorStream.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("impersonation stream code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}
	if _, err := pb.NewAgentServiceClient(impostorConn).Enroll(context.Background(), &pb.EnrollAgentRequest{
		AgentUuid: enrolled.AgentUuid, TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("impersonation enroll code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}

	// Agent certificate cannot call ManagementService (cross-cluster reads).
	if _, err := pb.NewManagementServiceClient(agentConn).GetSnapshot(context.Background(), &pb.GetSnapshotRequest{ClusterRef: "internal"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("agent ManagementService call code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}

	stream := openStream(t, agentConn, enrolled.AgentUuid, 0)
	snapshotMsg := recvMessage(t, stream)
	snapshot := snapshotMsg.GetSnapshot()
	if snapshot == nil {
		t.Fatalf("first stream message = %+v, want snapshot", snapshotMsg)
	}
	if snapshot.Revision != 1 || snapshot.Cluster.GetName() != "public" || len(snapshot.Vips) != 1 || snapshot.Vips[0].Name != "web" {
		t.Fatalf("public snapshot = %+v, want revision 1 with only public/web", snapshot)
	}
	if snapshot.Target.GetName() != "k8s-a" || snapshot.AgentUuid != enrolled.AgentUuid || snapshot.NodeName != "lb1" {
		t.Fatalf("snapshot identity fields = target=%v agent=%s node=%s", snapshot.Target, snapshot.AgentUuid, snapshot.NodeName)
	}

	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: 1, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
	}}}); err != nil {
		t.Fatalf("send ACK: %v", err)
	}
	ack := recvMessage(t, stream).GetApplyAck()
	if ack == nil || !ack.Accepted || ack.Revision != 1 {
		t.Fatalf("ACK response = %+v", ack)
	}
	report, err := mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: enrolled.AgentUuid})
	if err != nil || !report.Found || report.Report.Revision != 1 || report.Report.Status != pb.ApplyStatus_APPLY_STATUS_APPLIED {
		t.Fatalf("report after ACK = %+v err=%v", report, err)
	}

	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: 999, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
	}}}); err != nil {
		t.Fatalf("send unknown revision: %v", err)
	}
	if ack := recvMessage(t, stream).GetApplyAck(); ack == nil || ack.Accepted {
		t.Fatalf("unknown revision ACK = %+v, want rejected", ack)
	}

	// Update public VIP -> revision 2; receive only public snapshot, NACK it.
	updated := testVIP("default", "web", "public", "10.80.0.100")
	updated.Backends = []*pb.BackendConfig{{Address: "10.0.0.2", Weight: 1}}
	resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     []*pb.VirtualIPConfig{updated, testVIP("default", "db", "internal", "10.82.0.100")},
		Prune:    true,
	})
	if err != nil || resp.Revision != 2 {
		t.Fatalf("update import = %+v err=%v", resp, err)
	}
	snapshot = recvMessage(t, stream).GetSnapshot()
	if snapshot == nil || snapshot.Revision != 2 || snapshot.Vips[0].Backends[0].Address != "10.0.0.2" {
		t.Fatalf("updated snapshot = %+v", snapshot)
	}
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: 2, Status: pb.ApplyStatus_APPLY_STATUS_FAILED, Error: "vpp apply failed",
	}}}); err != nil {
		t.Fatalf("send NACK: %v", err)
	}
	if ack := recvMessage(t, stream).GetApplyAck(); ack == nil || !ack.Accepted || ack.Revision != 2 {
		t.Fatalf("NACK response = %+v", ack)
	}
	report, err = mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: enrolled.AgentUuid})
	if err != nil || !report.Found || report.Report.Revision != 2 || report.Report.Status != pb.ApplyStatus_APPLY_STATUS_FAILED || report.Report.Error != "vpp apply failed" {
		t.Fatalf("report after NACK = %+v err=%v", report, err)
	}

	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 2}}}); err != nil {
		t.Fatalf("send heartbeat: %v", err)
	}
	hb := recvMessage(t, stream).GetHeartbeatAck()
	if hb == nil || hb.Revision != 2 || hb.ResyncRequired {
		t.Fatalf("heartbeat ack at revision 2 = %+v", hb)
	}

	// Revision 3 is committed; heartbeat with applied revision 2 asks for resync.
	resp, err = mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     []*pb.VirtualIPConfig{updated, testVIP("default", "db", "internal", "10.82.0.100"), testVIP("default", "web2", "public", "10.80.0.101")},
		Prune:    true,
	})
	if err != nil || resp.Revision != 3 {
		t.Fatalf("second update import = %+v err=%v", resp, err)
	}
	snapshot = recvMessage(t, stream).GetSnapshot()
	if snapshot == nil || snapshot.Revision != 3 || len(snapshot.Vips) != 2 {
		t.Fatalf("revision 3 snapshot = %+v", snapshot)
	}
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 2}}}); err != nil {
		t.Fatalf("send heartbeat: %v", err)
	}
	hb = recvMessage(t, stream).GetHeartbeatAck()
	if hb == nil || hb.Revision != 3 || !hb.ResyncRequired {
		t.Fatalf("heartbeat ack at revision 3 = %+v, want resync", hb)
	}

	// Separate Agent in internal cluster gets only internal VIP and its own report.
	internalConn := tc.dial(t, "spiffe://arca/agent/lb3")
	internalAgent := enrollAgent(t, internalConn, "k8s-a", "internal", "lb3")
	internalStream := openStream(t, internalConn, internalAgent.AgentUuid, 0)
	internalSnapshot := recvMessage(t, internalStream).GetSnapshot()
	if internalSnapshot == nil || internalSnapshot.Cluster.GetName() != "internal" || len(internalSnapshot.Vips) != 1 || internalSnapshot.Vips[0].Name != "db" {
		t.Fatalf("internal snapshot = %+v", internalSnapshot)
	}
	if err := internalStream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: internalSnapshot.Revision, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
	}}}); err != nil {
		t.Fatalf("internal ACK: %v", err)
	}
	if ack := recvMessage(t, internalStream).GetApplyAck(); ack == nil || !ack.Accepted {
		t.Fatalf("internal ACK response = %+v", ack)
	}
	report, err = mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: enrolled.AgentUuid})
	if err != nil || !report.Found || report.Report.Revision != 2 || report.Report.Status != pb.ApplyStatus_APPLY_STATUS_FAILED {
		t.Fatalf("public agent report changed by internal agent: %+v err=%v", report, err)
	}
}

type failingVIPStore struct {
	store.Store
	failVIPs atomic.Bool
}

func (s *failingVIPStore) ListVIPs(ctx context.Context) ([]store.VirtualIP, error) {
	if s.failVIPs.Load() {
		return nil, errors.New("simulated etcd read failure")
	}
	return s.Store.ListVIPs(ctx)
}

func TestFailedSnapshotReadNeverBecomesEmptySnapshot(t *testing.T) {
	pki := newTestPKI(t)
	base := memory.New()
	st := &failingVIPStore{Store: base}
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	snapshot := recvMessage(t, stream).GetSnapshot()
	if snapshot == nil || len(snapshot.Vips) != 1 {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}

	st.failVIPs.Store(true)
	if _, err := store.UpsertVIP(context.Background(), base, store.VirtualIP{
		Namespace: "default", Name: "web", ClusterRef: "public", Owner: "kubernetes",
		Spec: v1alpha1.VirtualIPSpec{ClusterRef: "public", Address: "10.80.0.100", Port: 80, Protocol: v1alpha1.ProtocolTCP, EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.3", Weight: 1}}},
	}); err != nil {
		t.Fatalf("UpsertVIP: %v", err)
	}
	errMsg := recvMessage(t, stream).GetError()
	if errMsg == nil || errMsg.Code != "snapshot_read_failed" || !errMsg.Retryable {
		t.Fatalf("failed read message = %+v, want retryable snapshot_read_failed", errMsg)
	}
	// The stream must remain usable without emitting an empty snapshot.
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatalf("heartbeat after failed read: %v", err)
	}
	if hb := recvMessage(t, stream).GetHeartbeatAck(); hb == nil || hb.Revision != 2 {
		t.Fatalf("heartbeat after failed read = %+v, want revision 2", hb)
	}
	st.failVIPs.Store(false)
	if _, err := store.UpsertVIP(context.Background(), base, store.VirtualIP{
		Namespace: "default", Name: "web", ClusterRef: "public", Owner: "kubernetes",
		Spec: v1alpha1.VirtualIPSpec{ClusterRef: "public", Address: "10.80.0.100", Port: 80, Protocol: v1alpha1.ProtocolTCP, EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.4", Weight: 1}}},
	}); err != nil {
		t.Fatalf("UpsertVIP recover: %v", err)
	}
	snapshot = recvMessage(t, stream).GetSnapshot()
	if snapshot == nil || snapshot.Revision != 3 || len(snapshot.Vips) != 1 {
		t.Fatalf("recovered snapshot = %+v, want revision 3 with one VIP", snapshot)
	}

	// Intentional deletion of all VIPs does produce an empty snapshot.
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     nil, Prune: true,
	}); err != nil {
		t.Fatalf("prune import: %v", err)
	}
	snapshot = recvMessage(t, stream).GetSnapshot()
	if snapshot == nil || snapshot.Revision != 4 || len(snapshot.Vips) != 0 {
		t.Fatalf("intentional empty snapshot = %+v, want revision 4 with zero VIPs", snapshot)
	}
}

func TestControllerRestartRebuildsSamePlacement(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	first := recvMessage(t, stream).GetSnapshot()
	if first == nil || first.Revision != 1 || len(first.Vips) != 1 {
		t.Fatalf("initial snapshot = %+v", first)
	}
	tc.stop()

	restarted := startTestController(t, pki, st)
	restartedConn := restarted.dial(t, "spiffe://arca/agent/lb1")
	restartedStream := openStream(t, restartedConn, agent.AgentUuid, first.Revision)
	second := recvMessage(t, restartedStream).GetSnapshot()
	if second == nil || second.Revision != first.Revision || len(second.Vips) != len(first.Vips) || second.Vips[0].Address != first.Vips[0].Address || second.Cluster.GetName() != first.Cluster.GetName() {
		t.Fatalf("restarted snapshot = %+v, want same placement as %+v", second, first)
	}
}

func TestFailedOrConflictingCommitNeverReachesAgentStream(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	if snapshot := recvMessage(t, stream).GetSnapshot(); snapshot == nil || snapshot.Revision != 1 {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}

	// Failed import (VIP references unknown cluster) must not commit or notify Agents.
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     []*pb.VirtualIPConfig{testVIP("default", "bad", "missing", "10.80.0.200")},
		Prune:    true,
	}); err == nil {
		t.Fatal("invalid import succeeded")
	}

	// Conflicting CAS commit must fail and not advance revision.
	expected := int64(99)
	if _, err := st.Commit(context.Background(), store.ChangeSet{
		ExpectedRevision: &expected,
		VIPsPut: []store.VirtualIP{{
			Namespace: "default", Name: "web", ClusterRef: "public", Owner: "kubernetes",
			Spec: v1alpha1.VirtualIPSpec{ClusterRef: "public", Address: "10.80.0.100", Port: 80, Protocol: v1alpha1.ProtocolTCP, EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.9", Weight: 1}}},
		}},
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("conflicting commit error = %v, want ErrConflict", err)
	}

	// Heartbeat proves the stream is still at revision 1 and no snapshot was sent.
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	msg := recvMessage(t, stream)
	hb := msg.GetHeartbeatAck()
	if hb == nil || hb.Revision != 1 || hb.ResyncRequired {
		t.Fatalf("message after failed commits = %+v, want HeartbeatAck revision 1 without resync", msg)
	}
}

func TestSameNodeNameOnDifferentTargetsCannotReadOrOverwriteEachOther(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))

	targetA := &pb.DeploymentTarget{Name: "k8s-a", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES, Owner: "kubernetes"}
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: targetA,
		Clusters: []*pb.LBClusterConfig{testCluster("public-a", "k8s-a", "lb01")},
		Vips:     []*pb.VirtualIPConfig{testVIP("default", "vip-a", "public-a", "10.80.0.10")}, Prune: true,
	}); err != nil {
		t.Fatalf("import target A: %v", err)
	}
	targetB := &pb.DeploymentTarget{Name: "k8s-b", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES, Owner: "kubernetes"}
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: targetB,
		Clusters: []*pb.LBClusterConfig{testCluster("public-b", "k8s-b", "lb01")},
		Vips:     []*pb.VirtualIPConfig{testVIP("default", "vip-b", "public-b", "10.80.0.20")}, Prune: true,
	}); err != nil {
		t.Fatalf("import target B: %v", err)
	}

	connA := tc.dial(t, "spiffe://target-a/agent/lb01")
	agentA := enrollAgent(t, connA, "k8s-a", "public-a", "lb01")
	connB := tc.dial(t, "spiffe://target-b/agent/lb01")
	agentB := enrollAgent(t, connB, "k8s-b", "public-b", "lb01")
	if agentA.AgentUuid == agentB.AgentUuid {
		t.Fatal("identically named nodes on different targets shared an Agent UUID")
	}
	streamA := openStream(t, connA, agentA.AgentUuid, 0)
	snapA := recvMessage(t, streamA).GetSnapshot()
	if snapA == nil || snapA.Cluster.GetName() != "public-a" || len(snapA.Vips) != 1 || snapA.Vips[0].Name != "vip-a" {
		t.Fatalf("target A snapshot = %+v", snapA)
	}
	streamB := openStream(t, connB, agentB.AgentUuid, 0)
	snapB := recvMessage(t, streamB).GetSnapshot()
	if snapB == nil || snapB.Cluster.GetName() != "public-b" || len(snapB.Vips) != 1 || snapB.Vips[0].Name != "vip-b" {
		t.Fatalf("target B snapshot = %+v", snapB)
	}

	// Agent B cannot present Agent A's UUID.
	impostor := openStream(t, connB, agentA.AgentUuid, 0)
	if _, err := impostor.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-target UUID impersonation code = %v, want PermissionDenied", status.Code(err))
	}

	// Different reports for the same node name must remain isolated.
	if err := streamA.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: snapA.Revision, Status: pb.ApplyStatus_APPLY_STATUS_FAILED, Error: "target A failure",
	}}}); err != nil {
		t.Fatalf("A result: %v", err)
	}
	_ = recvMessage(t, streamA)
	if err := streamB.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: snapB.Revision, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
	}}}); err != nil {
		t.Fatalf("B result: %v", err)
	}
	_ = recvMessage(t, streamB)
	reportA, err := mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agentA.AgentUuid})
	if err != nil || !reportA.GetFound() || reportA.GetReport().GetStatus() != pb.ApplyStatus_APPLY_STATUS_FAILED {
		t.Fatalf("report A = %+v err=%v", reportA, err)
	}
	reportB, err := mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agentB.AgentUuid})
	if err != nil || !reportB.GetFound() || reportB.GetReport().GetStatus() != pb.ApplyStatus_APPLY_STATUS_APPLIED {
		t.Fatalf("report B = %+v err=%v", reportB, err)
	}
}
