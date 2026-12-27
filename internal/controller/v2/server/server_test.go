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
	caCert           *x509.Certificate
	caKey            *ecdsa.PrivateKey
	caPEM            []byte
	serverCert       tls.Certificate
	serverFile       string
	keyFile          string
	caFile           string
	clientTLSConfigs map[string]*tls.Config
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
		caCert:           caCert,
		caKey:            caKey,
		caPEM:            caPEM,
		serverCert:       tls.Certificate{Certificate: [][]byte{serverDER}, PrivateKey: serverKey},
		serverFile:       serverFile,
		keyFile:          keyFile,
		caFile:           caFile,
		clientTLSConfigs: make(map[string]*tls.Config),
	}
}

// clientTLS returns one stable certificate per identity so reconnects reuse the
// same credential, matching a real Agent certificate. Use newClientTLS to model
// certificate rotation.
func (p *testPKI) clientTLS(t *testing.T, identity string) *tls.Config {
	t.Helper()
	if cfg, ok := p.clientTLSConfigs[identity]; ok {
		return cfg
	}
	cfg := p.newClientTLS(t, identity)
	p.clientTLSConfigs[identity] = cfg
	return cfg
}

func (p *testPKI) newClientTLS(t *testing.T, identity string) *tls.Config {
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
	return startTestControllerOn(t, pki, st, "127.0.0.1:0")
}

func startTestControllerOn(t *testing.T, pki *testPKI, st store.Store, addr string) *testController {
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
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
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
	delta := recvMessage(t, stream).GetDelta()
	if delta == nil || delta.BaseRevision != 1 || delta.Revision != 2 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Backends[0].Address != "10.0.0.2" {
		t.Fatalf("revision 2 delta = %+v", delta)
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
	delta = recvMessage(t, stream).GetDelta()
	if delta == nil || delta.BaseRevision != 2 || delta.Revision != 3 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Name != "web2" {
		t.Fatalf("revision 3 delta = %+v", delta)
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

func (s *failingVIPStore) ListChanges(ctx context.Context, afterRevision int64, limit int) ([]store.ChangeRecord, error) {
	if s.failVIPs.Load() {
		return nil, errors.New("simulated etcd history read failure")
	}
	return s.Store.ListChanges(ctx, afterRevision, limit)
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
	delta := recvMessage(t, stream).GetDelta()
	if delta == nil || delta.BaseRevision != 1 || delta.Revision != 3 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Backends[0].Address != "10.0.0.4" {
		t.Fatalf("recovered delta = %+v, want revision 3 with one updated VIP", delta)
	}

	// Intentional deletion of all VIPs is delivered as a delta delete; a fresh
	// startup snapshot after the deletion is an intentional empty snapshot.
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{
		Source: "kubernetes", Target: testTarget(),
		Clusters: []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")},
		Vips:     nil, Prune: true,
	}); err != nil {
		t.Fatalf("prune import: %v", err)
	}
	delta = recvMessage(t, stream).GetDelta()
	if delta == nil || delta.BaseRevision != 3 || delta.Revision != 4 || len(delta.DeleteVips) != 1 || delta.DeleteVips[0].Name != "web" {
		t.Fatalf("intentional delete delta = %+v, want delete of web", delta)
	}
	freshStream := openStream(t, agentConn, agent.AgentUuid, 0)
	freshSnapshot := recvMessage(t, freshStream).GetSnapshot()
	if freshSnapshot == nil || freshSnapshot.Revision != 4 || len(freshSnapshot.Vips) != 0 {
		t.Fatalf("intentional empty snapshot = %+v, want revision 4 with zero VIPs", freshSnapshot)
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
	restartedStream := openStream(t, restartedConn, agent.AgentUuid, 0)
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

func TestDeltaReconnectFallsBackOnHistoryLossAndPolicyChange(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	clusters := []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")}
	web := testVIP("default", "web", "public", "10.80.0.100")
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{web}, Prune: true}); err != nil {
		t.Fatalf("import rev1: %v", err)
	}
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	if snapshot := recvMessage(t, stream).GetSnapshot(); snapshot == nil || snapshot.Revision != 1 {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}
	// rev2 adds web2; rev3 updates web.
	web2 := testVIP("default", "web2", "public", "10.80.0.101")
	if resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{web, web2}, Prune: true}); err != nil || resp.Revision != 2 {
		t.Fatalf("import rev2 = %+v err=%v", resp, err)
	}
	if delta := recvMessage(t, stream).GetDelta(); delta == nil || delta.BaseRevision != 1 || delta.Revision != 2 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Name != "web2" {
		t.Fatalf("live rev2 delta = %+v", delta)
	}
	webUpdated := testVIP("default", "web", "public", "10.80.0.100")
	webUpdated.Backends = []*pb.BackendConfig{{Address: "10.0.0.2", Weight: 1}}
	if resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{webUpdated, web2}, Prune: true}); err != nil || resp.Revision != 3 {
		t.Fatalf("import rev3 = %+v err=%v", resp, err)
	}
	if delta := recvMessage(t, stream).GetDelta(); delta == nil || delta.BaseRevision != 2 || delta.Revision != 3 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Name != "web" {
		t.Fatalf("live rev3 delta = %+v", delta)
	}

	// Reconnect from revision 1 receives all history changes as one delta.
	reconnect := openStream(t, agentConn, agent.AgentUuid, 1)
	delta := recvMessage(t, reconnect).GetDelta()
	if delta == nil || delta.BaseRevision != 1 || delta.Revision != 3 || len(delta.UpsertVips) != 2 {
		t.Fatalf("reconnect delta = %+v, want base 1 revision 3 with web and web2", delta)
	}

	// Pruned history forces a full snapshot on reconnect.
	if err := st.PruneChanges(context.Background(), 2); err != nil {
		t.Fatalf("PruneChanges: %v", err)
	}
	afterPrune := openStream(t, agentConn, agent.AgentUuid, 1)
	if snapshot := recvMessage(t, afterPrune).GetSnapshot(); snapshot == nil || snapshot.Revision != 3 || len(snapshot.Vips) != 2 {
		t.Fatalf("history-loss reconnect snapshot = %+v, want full revision 3", snapshot)
	}
	// A running revision ahead of the Controller (for example after restoring
	// an older backup) must not receive a stale snapshot.
	ahead := openStream(t, agentConn, agent.AgentUuid, 99)
	if errMsg := recvMessage(t, ahead).GetError(); errMsg == nil || errMsg.Code != "restore_reconciliation_required" || !errMsg.Retryable {
		t.Fatalf("ahead-base reconnect message = %+v, want retryable restore_reconciliation_required", errMsg)
	}
	if _, err := ahead.Recv(); err == nil {
		t.Fatal("ahead-base stream stayed open after restore reconciliation error")
	}
	// A cluster policy change also falls back to a full snapshot on the live stream.
	clusters[0].Nodes = []string{"lb1", "lb2", "lb5"}
	if resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{webUpdated, web2}, Prune: true}); err != nil || resp.Revision != 4 {
		t.Fatalf("import rev4 = %+v err=%v", resp, err)
	}
	if snapshot := recvMessage(t, stream).GetSnapshot(); snapshot == nil || snapshot.Revision != 4 || snapshot.Cluster.GetNodes()[2] != "lb5" {
		t.Fatalf("policy-change snapshot = %+v, want full revision 4", snapshot)
	}
}

func TestActiveActiveControllersRejectStaleSessionReports(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tcA := startTestController(t, pki, st)
	tcB := startTestController(t, pki, st)
	mgmtA := pb.NewManagementServiceClient(tcA.dial(t, "operator"))
	mgmtB := pb.NewManagementServiceClient(tcB.dial(t, "operator"))
	clusters := []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")}
	web := testVIP("default", "web", "public", "10.80.0.100")
	if resp, err := mgmtA.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{web}, Prune: true}); err != nil || resp.Revision != 1 {
		t.Fatalf("import rev1 via A = %+v err=%v", resp, err)
	}
	connA := tcA.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, connA, "k8s-a", "public", "lb1")
	streamA := openStream(t, connA, agent.AgentUuid, 0)
	if snapshot := recvMessage(t, streamA).GetSnapshot(); snapshot == nil || snapshot.Revision != 1 {
		t.Fatalf("stream A initial snapshot = %+v", snapshot)
	}

	// Commit revision 2 through Controller B; the stream on Controller A sees
	// exactly one delta from shared storage.
	webUpdated := testVIP("default", "web", "public", "10.80.0.100")
	webUpdated.Backends = []*pb.BackendConfig{{Address: "10.0.0.2", Weight: 1}}
	if resp, err := mgmtB.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{webUpdated}, Prune: true}); err != nil || resp.Revision != 2 {
		t.Fatalf("import rev2 via B = %+v err=%v", resp, err)
	}
	delta := recvMessage(t, streamA).GetDelta()
	if delta == nil || delta.BaseRevision != 1 || delta.Revision != 2 || len(delta.UpsertVips) != 1 {
		t.Fatalf("stream A delta = %+v", delta)
	}
	if err := streamA.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 1, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
		t.Fatalf("stream A ACK rev1: %v", err)
	}
	if ack := recvMessage(t, streamA).GetApplyAck(); ack == nil || !ack.Accepted {
		t.Fatalf("stream A ACK = %+v", ack)
	}

	// Reconnect the same Agent to Controller B at revision 2 (new session).
	connB := tcB.dial(t, "spiffe://arca/agent/lb1")
	streamB := openStream(t, connB, agent.AgentUuid, 2)
	if deltaB := recvMessage(t, streamB).GetDelta(); deltaB == nil || deltaB.BaseRevision != 2 || deltaB.Revision != 2 {
		t.Fatalf("stream B reconnect delta = %+v, want empty base/rev 2", deltaB)
	}
	if err := streamB.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 2, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
		t.Fatalf("stream B ACK rev2: %v", err)
	}
	if ack := recvMessage(t, streamB).GetApplyAck(); ack == nil || !ack.Accepted || ack.Revision != 2 {
		t.Fatalf("stream B ACK = %+v", ack)
	}
	// Stale stream A tries to report an older failed revision: rejected.
	if err := streamA.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 1, Status: pb.ApplyStatus_APPLY_STATUS_FAILED, Error: "stale session"}}}); err != nil {
		t.Fatalf("stream A stale report send: %v", err)
	}
	if ack := recvMessage(t, streamA).GetApplyAck(); ack == nil || ack.Accepted {
		t.Fatalf("stale session report ACK = %+v, want rejected", ack)
	}
	reportA, err := mgmtA.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agent.AgentUuid})
	reportB, errB := mgmtB.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agent.AgentUuid})
	if err != nil || errB != nil || !reportA.GetFound() || !reportB.GetFound() ||
		reportA.GetReport().Revision != 2 || reportA.GetReport().Status != pb.ApplyStatus_APPLY_STATUS_APPLIED ||
		reportB.GetReport().Revision != 2 || reportB.GetReport().Status != pb.ApplyStatus_APPLY_STATUS_APPLIED {
		t.Fatalf("reports across replicas A=%+v B=%+v errs=%v/%v, want revision 2 applied", reportA, reportB, err, errB)
	}
	// Old stream heartbeat is rejected as a stale session.
	if err := streamA.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatalf("stream A heartbeat send: %v", err)
	}
	if ctrlErr := recvMessage(t, streamA).GetError(); ctrlErr == nil || ctrlErr.Code != "stale_session" || ctrlErr.Retryable {
		t.Fatalf("stale heartbeat response = %+v, want non-retryable stale_session", ctrlErr)
	}
}

type failingCommitStore struct {
	store.Store
	failCommits atomic.Bool
}

func (s *failingCommitStore) Commit(ctx context.Context, changes store.ChangeSet) (store.CommitResult, error) {
	if s.failCommits.Load() {
		return store.CommitResult{}, errors.New("simulated storage outage")
	}
	return s.Store.Commit(ctx, changes)
}

func TestStorageOutageSuspendsCommitsAndAgentKeepsPreviousConfig(t *testing.T) {
	pki := newTestPKI(t)
	base := memory.New()
	st := &failingCommitStore{Store: base}
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	clusters := []*pb.LBClusterConfig{testCluster("public", "k8s-a", "lb1", "lb2"), testCluster("internal", "k8s-a", "lb3", "lb4")}
	web := testVIP("default", "web", "public", "10.80.0.100")
	if resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{web}, Prune: true}); err != nil || resp.Revision != 1 {
		t.Fatalf("import rev1 = %+v err=%v", resp, err)
	}
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	if snapshot := recvMessage(t, stream).GetSnapshot(); snapshot == nil || snapshot.Revision != 1 {
		t.Fatalf("initial snapshot = %+v", snapshot)
	}
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 1, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
		t.Fatalf("ACK rev1: %v", err)
	}
	_ = recvMessage(t, stream)

	st.failCommits.Store(true)
	webUpdated := testVIP("default", "web", "public", "10.80.0.100")
	webUpdated.Backends = []*pb.BackendConfig{{Address: "10.0.0.9", Weight: 1}}
	if _, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{webUpdated}, Prune: true}); err == nil {
		t.Fatal("commit succeeded during simulated storage outage")
	}
	// Heartbeat still reaches revision 1 and no new config is delivered.
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: 1}}}); err != nil {
		t.Fatalf("heartbeat during outage: %v", err)
	}
	if hb := recvMessage(t, stream).GetHeartbeatAck(); hb == nil || hb.Revision != 1 || hb.ResyncRequired {
		t.Fatalf("heartbeat during storage outage = %+v, want revision 1 unchanged", hb)
	}
	// Storage recovers: commit succeeds and Agent converges via delta.
	st.failCommits.Store(false)
	if resp, err := mgmt.ImportSnapshot(context.Background(), &pb.ImportSnapshotRequest{Source: "kubernetes", Target: testTarget(), Clusters: clusters, Vips: []*pb.VirtualIPConfig{webUpdated}, Prune: true}); err != nil || resp.Revision != 2 {
		t.Fatalf("import after recovery = %+v err=%v", resp, err)
	}
	delta := recvMessage(t, stream).GetDelta()
	if delta == nil || delta.BaseRevision != 1 || delta.Revision != 2 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Backends[0].Address != "10.0.0.9" {
		t.Fatalf("recovery delta = %+v, want base 1 revision 2 with updated web", delta)
	}
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: 2, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
		t.Fatalf("ACK rev2: %v", err)
	}
	if ack := recvMessage(t, stream).GetApplyAck(); ack == nil || !ack.Accepted || ack.Revision != 2 {
		t.Fatalf("recovery ACK = %+v", ack)
	}
	report, err := mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agent.AgentUuid})
	if err != nil || !report.GetFound() || report.GetReport().Revision != 2 || report.GetReport().Status != pb.ApplyStatus_APPLY_STATUS_APPLIED {
		t.Fatalf("report after recovery = %+v err=%v", report, err)
	}
}

func TestBareMetalAndVMDeploymentsWithoutKubernetes(t *testing.T) {
	for _, tcCase := range []struct {
		name       string
		targetType pb.DeploymentTargetType
	}{
		{name: "baremetal", targetType: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL},
		{name: "vm", targetType: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			pki := newTestPKI(t)
			st := memory.New()
			tc := startTestController(t, pki, st)
			mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
			ctx := context.Background()
			targetName := "site-" + tcCase.name
			if _, err := mgmt.UpsertDeploymentTarget(ctx, &pb.UpsertDeploymentTargetRequest{Target: &pb.DeploymentTarget{
				Name: targetName, Type: tcCase.targetType, Region: "lab",
			}}); err != nil {
				t.Fatalf("UpsertDeploymentTarget: %v", err)
			}
			clusterName := "edge-" + tcCase.name
			if _, err := mgmt.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: &pb.LBClusterConfig{
				Name: clusterName, TargetRef: targetName, Nodes: []string{"node1"},
				AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.90.0.0/24"},
			}}); err != nil {
				t.Fatalf("UpsertLBCluster: %v", err)
			}
			web := testVIP("default", "web", clusterName, "10.90.0.10")
			up, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: web})
			if err != nil || !up.Changed {
				t.Fatalf("UpsertVirtualIP create = %+v err=%v", up, err)
			}
			// Placement rules use the same schema/policy as Kubernetes.
			badNS := testVIP("other", "bad", clusterName, "10.90.0.11")
			if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: badNS}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("out-of-namespace VIP error = %v, want InvalidArgument", err)
			}
			badRange := testVIP("default", "bad-range", clusterName, "10.91.0.11")
			if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: badRange}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("out-of-range VIP error = %v, want InvalidArgument", err)
			}
			if _, err := mgmt.DeleteLBCluster(ctx, &pb.DeleteLBClusterRequest{Name: clusterName}); status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("in-use cluster delete error = %v, want FailedPrecondition", err)
			}

			agentConn := tc.dial(t, "spiffe://"+tcCase.name+"/node1")
			agent := enrollAgent(t, agentConn, targetName, clusterName, "node1")
			stream := openStream(t, agentConn, agent.AgentUuid, 0)
			snapshot := recvMessage(t, stream).GetSnapshot()
			if snapshot == nil || len(snapshot.Vips) != 1 || snapshot.Vips[0].Address != "10.90.0.10" || snapshot.Target.GetType() != tcCase.targetType {
				t.Fatalf("snapshot = %+v", snapshot)
			}
			rev := snapshot.Revision
			if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{Revision: rev, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED}}}); err != nil {
				t.Fatalf("ACK: %v", err)
			}
			if ack := recvMessage(t, stream).GetApplyAck(); ack == nil || !ack.Accepted {
				t.Fatalf("ACK response = %+v", ack)
			}
			// Update and delete VIP through management API; Agent receives deltas.
			webUpdated := testVIP("default", "web", clusterName, "10.90.0.10")
			webUpdated.Backends = []*pb.BackendConfig{{Address: "10.0.0.5", Weight: 1}}
			if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: webUpdated}); err != nil {
				t.Fatalf("UpsertVirtualIP update: %v", err)
			}
			delta := recvMessage(t, stream).GetDelta()
			if delta == nil || delta.BaseRevision != rev || delta.Revision != rev+1 || len(delta.UpsertVips) != 1 || delta.UpsertVips[0].Backends[0].Address != "10.0.0.5" {
				t.Fatalf("update delta = %+v", delta)
			}
			rev = delta.Revision
			if _, err := mgmt.DeleteVirtualIP(ctx, &pb.DeleteVirtualIPRequest{Namespace: "default", Name: "web", Owner: "kubernetes"}); err != nil {
				t.Fatalf("DeleteVirtualIP: %v", err)
			}
			delta = recvMessage(t, stream).GetDelta()
			if delta == nil || delta.BaseRevision != rev || delta.Revision != rev+1 || len(delta.DeleteVips) != 1 || delta.DeleteVips[0].Name != "web" {
				t.Fatalf("delete delta = %+v", delta)
			}
			if _, err := mgmt.DeleteLBCluster(ctx, &pb.DeleteLBClusterRequest{Name: clusterName}); err != nil {
				t.Fatalf("DeleteLBCluster after VIP removal: %v", err)
			}
		})
	}
}

func TestNodeAuthorizationRejectsCrossClusterReadsAndStatusWrites(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmtConn := tc.dial(t, "operator")
	mgmt := pb.NewManagementServiceClient(mgmtConn)
	ctx := context.Background()
	if _, err := mgmt.UpsertDeploymentTarget(ctx, &pb.UpsertDeploymentTargetRequest{Target: &pb.DeploymentTarget{
		Name: "baremetal-a", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL,
	}}); err != nil {
		t.Fatalf("UpsertDeploymentTarget: %v", err)
	}
	for _, cluster := range []*pb.LBClusterConfig{
		{Name: "edge-a", TargetRef: "baremetal-a", Nodes: []string{"node1"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.90.0.0/24"}},
		{Name: "edge-b", TargetRef: "baremetal-a", Nodes: []string{"node2"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.90.1.0/24"}},
	} {
		if _, err := mgmt.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: cluster}); err != nil {
			t.Fatalf("UpsertLBCluster %s: %v", cluster.Name, err)
		}
	}
	for _, vip := range []*pb.VirtualIPConfig{
		testVIP("default", "a", "edge-a", "10.90.0.10"),
		testVIP("default", "b", "edge-b", "10.90.1.10"),
	} {
		if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: vip}); err != nil {
			t.Fatalf("UpsertVirtualIP %s: %v", vip.Name, err)
		}
	}
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: testVIP("default", "a", "edge-b", "10.90.0.10")}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("reassign clusterRef error = %v, want InvalidArgument", err)
	}

	node1Conn := tc.dial(t, "spiffe://baremetal-a/node1")
	node2Conn := tc.dial(t, "spiffe://baremetal-a/node2")
	node1 := enrollAgent(t, node1Conn, "baremetal-a", "edge-a", "node1")
	node2 := enrollAgent(t, node2Conn, "baremetal-a", "edge-b", "node2")

	// A node identity cannot obtain a second registration for another cluster
	// or another UUID, even when it supplies an explicit agentUuid.
	if _, err := pb.NewAgentServiceClient(node1Conn).Enroll(ctx, &pb.EnrollAgentRequest{
		AgentUuid: "22222222-2222-2222-2222-222222222222", TargetRef: "baremetal-a", ClusterRef: "edge-b", NodeName: "node2",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-cluster enroll with new UUID code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}
	if _, err := pb.NewAgentServiceClient(node1Conn).Enroll(ctx, &pb.EnrollAgentRequest{
		AgentUuid: "33333333-3333-3333-3333-333333333333", TargetRef: "baremetal-a", ClusterRef: "edge-a", NodeName: "node1",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("duplicate UUID enroll code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}

	// A node cannot open another node's stream or read/write its status.
	impersonatingStream := openStream(t, node1Conn, node2.AgentUuid, 0)
	if _, err := impersonatingStream.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-cluster stream code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}
	if _, err := pb.NewManagementServiceClient(node1Conn).GetAgentReport(ctx, &pb.GetAgentReportRequest{AgentUuid: node2.AgentUuid}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-cluster report read code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}

	stream1 := openStream(t, node1Conn, node1.AgentUuid, 0)
	snapshot1 := recvMessage(t, stream1).GetSnapshot()
	if snapshot1 == nil || snapshot1.Cluster.GetName() != "edge-a" || len(snapshot1.Vips) != 1 || snapshot1.Vips[0].Name != "a" {
		t.Fatalf("node1 snapshot = %+v, want only edge-a/a", snapshot1)
	}
	stream2 := openStream(t, node2Conn, node2.AgentUuid, 0)
	snapshot2 := recvMessage(t, stream2).GetSnapshot()
	if snapshot2 == nil || snapshot2.Cluster.GetName() != "edge-b" || len(snapshot2.Vips) != 1 || snapshot2.Vips[0].Name != "b" {
		t.Fatalf("node2 snapshot = %+v, want only edge-b/b", snapshot2)
	}
	rev := snapshot1.Revision
	if snapshot2.Revision != rev {
		t.Fatalf("snapshot revisions differ: node1=%d node2=%d", rev, snapshot2.Revision)
	}
	for _, stream := range []pb.AgentService_StreamClient{stream1, stream2} {
		if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
			Revision: rev, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
		}}}); err != nil {
			t.Fatalf("send ACK: %v", err)
		}
		if ack := recvMessage(t, stream).GetApplyAck(); ack == nil || !ack.Accepted {
			t.Fatalf("ACK = %+v", ack)
		}
	}

	// Updating edge-a reaches only node1; node2's next message is the
	// heartbeat ack, never a cross-cluster delta.
	updatedA := testVIP("default", "a", "edge-a", "10.90.0.10")
	updatedA.Backends = []*pb.BackendConfig{{Address: "10.0.0.21", Weight: 1}}
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: updatedA}); err != nil {
		t.Fatalf("update edge-a VIP: %v", err)
	}
	delta1 := recvMessage(t, stream1).GetDelta()
	if delta1 == nil || delta1.BaseRevision != rev || delta1.Revision != rev+1 || len(delta1.UpsertVips) != 1 || delta1.UpsertVips[0].Name != "a" {
		t.Fatalf("node1 delta = %+v", delta1)
	}
	if err := stream2.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: rev}}}); err != nil {
		t.Fatalf("node2 heartbeat: %v", err)
	}
	if hb := recvMessage(t, stream2).GetHeartbeatAck(); hb == nil || hb.Revision != rev+1 || !hb.ResyncRequired {
		t.Fatalf("node2 heartbeat after edge-a update = %+v, want heartbeat ack without edge-a delta", hb)
	}

	// ACK node1's delta, then update edge-b and verify the reverse direction.
	if err := stream1.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: rev + 1, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
	}}}); err != nil {
		t.Fatalf("node1 ACK delta: %v", err)
	}
	if ack := recvMessage(t, stream1).GetApplyAck(); ack == nil || !ack.Accepted || ack.Revision != rev+1 {
		t.Fatalf("node1 delta ACK = %+v", ack)
	}
	updatedB := testVIP("default", "b", "edge-b", "10.90.1.10")
	updatedB.Backends = []*pb.BackendConfig{{Address: "10.0.0.22", Weight: 1}}
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: updatedB}); err != nil {
		t.Fatalf("update edge-b VIP: %v", err)
	}
	delta2 := recvMessage(t, stream2).GetDelta()
	if delta2 == nil || delta2.BaseRevision != rev+1 || delta2.Revision != rev+2 || len(delta2.UpsertVips) != 1 || delta2.UpsertVips[0].Name != "b" {
		t.Fatalf("node2 delta = %+v, want base %d revision %d", delta2, rev+1, rev+2)
	}
	if err := stream1.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{AppliedRevision: rev + 1}}}); err != nil {
		t.Fatalf("node1 heartbeat: %v", err)
	}
	if hb := recvMessage(t, stream1).GetHeartbeatAck(); hb == nil || hb.Revision != rev+2 || !hb.ResyncRequired {
		t.Fatalf("node1 heartbeat after edge-b update = %+v, want heartbeat ack without edge-b delta", hb)
	}
}

func TestMultiClusterTargetsAutoResolveClusterAndIsolate(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	ctx := context.Background()
	for _, target := range []*pb.DeploymentTarget{
		{Name: "tokyo-k8s", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES, Region: "tokyo"},
		{Name: "osaka-k8s", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES, Region: "osaka"},
	} {
		if _, err := mgmt.UpsertDeploymentTarget(ctx, &pb.UpsertDeploymentTargetRequest{Target: target}); err != nil {
			t.Fatalf("UpsertDeploymentTarget %s: %v", target.Name, err)
		}
	}
	for _, cluster := range []*pb.LBClusterConfig{
		{Name: "tokyo-public", TargetRef: "tokyo-k8s", Nodes: []string{"lb01", "lb02"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.80.0.0/24"}},
		{Name: "tokyo-internal", TargetRef: "tokyo-k8s", Nodes: []string{"lb03", "lb04"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.82.0.0/24"}},
		// Reuse node names from tokyo on a different target.
		{Name: "osaka-public", TargetRef: "osaka-k8s", Nodes: []string{"lb01", "lb02"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.90.0.0/24"}},
	} {
		if _, err := mgmt.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: cluster}); err != nil {
			t.Fatalf("UpsertLBCluster %s: %v", cluster.Name, err)
		}
	}
	// The same node on the same target must still be rejected.
	if _, err := mgmt.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: &pb.LBClusterConfig{
		Name: "tokyo-conflict", TargetRef: "tokyo-k8s", Nodes: []string{"lb01"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.81.0.0/24"},
	}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("same-target node overlap error = %v, want InvalidArgument", err)
	}
	for _, vip := range []*pb.VirtualIPConfig{
		testVIP("default", "tokyo-web", "tokyo-public", "10.80.0.10"),
		testVIP("default", "tokyo-db", "tokyo-internal", "10.82.0.10"),
		testVIP("default", "osaka-web", "osaka-public", "10.90.0.10"),
	} {
		if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: vip}); err != nil {
			t.Fatalf("UpsertVirtualIP %s: %v", vip.Name, err)
		}
	}

	enrollAuto := func(identity, target, node string) (*pb.EnrollAgentResponse, *grpc.ClientConn) {
		t.Helper()
		conn := tc.dial(t, identity)
		resp, err := pb.NewAgentServiceClient(conn).Enroll(ctx, &pb.EnrollAgentRequest{TargetRef: target, NodeName: node, Version: "0.21.0"})
		if err != nil {
			t.Fatalf("auto enroll %s/%s: %v", target, node, err)
		}
		return resp, conn
	}
	tokyoPublic, tokyoPublicConn := enrollAuto("spiffe://tokyo/lb01", "tokyo-k8s", "lb01")
	tokyoInternal, tokyoInternalConn := enrollAuto("spiffe://tokyo/lb03", "tokyo-k8s", "lb03")
	osakaPublic, osakaPublicConn := enrollAuto("spiffe://osaka/lb01", "osaka-k8s", "lb01")
	if tokyoPublic.GetClusterRef() != "tokyo-public" || tokyoInternal.GetClusterRef() != "tokyo-internal" || osakaPublic.GetClusterRef() != "osaka-public" {
		t.Fatalf("auto-resolved clusters = %q, %q, %q", tokyoPublic.GetClusterRef(), tokyoInternal.GetClusterRef(), osakaPublic.GetClusterRef())
	}
	if tokyoPublic.GetAgentUuid() == osakaPublic.GetAgentUuid() {
		t.Fatal("same node name on different targets shared an Agent UUID")
	}
	// Explicit enrollment into a cluster that does not contain the node is rejected.
	if _, err := pb.NewAgentServiceClient(tokyoPublicConn).Enroll(ctx, &pb.EnrollAgentRequest{
		TargetRef: "tokyo-k8s", ClusterRef: "tokyo-internal", NodeName: "lb01",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong cluster enrollment code = %v, want PermissionDenied", err)
	}

	open := func(conn *grpc.ClientConn, uuid string) *pb.ConfigSnapshot {
		t.Helper()
		stream := openStream(t, conn, uuid, 0)
		return recvMessage(t, stream).GetSnapshot()
	}
	snapPublic := open(tokyoPublicConn, tokyoPublic.GetAgentUuid())
	snapInternal := open(tokyoInternalConn, tokyoInternal.GetAgentUuid())
	snapOsaka := open(osakaPublicConn, osakaPublic.GetAgentUuid())
	if snapPublic.GetCluster().GetName() != "tokyo-public" || len(snapPublic.GetVips()) != 1 || snapPublic.GetVips()[0].GetName() != "tokyo-web" {
		t.Fatalf("tokyo-public snapshot = %+v", snapPublic)
	}
	if snapInternal.GetCluster().GetName() != "tokyo-internal" || len(snapInternal.GetVips()) != 1 || snapInternal.GetVips()[0].GetName() != "tokyo-db" {
		t.Fatalf("tokyo-internal snapshot = %+v", snapInternal)
	}
	if snapOsaka.GetCluster().GetName() != "osaka-public" || len(snapOsaka.GetVips()) != 1 || snapOsaka.GetVips()[0].GetName() != "osaka-web" {
		t.Fatalf("osaka-public snapshot = %+v", snapOsaka)
	}
}

func TestAgentReportFreshnessAndLastSync(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	importInitial(t, mgmt, testVIP("default", "web", "public", "10.80.0.100"))
	agentConn := tc.dial(t, "spiffe://arca/agent/lb1")
	agent := enrollAgent(t, agentConn, "k8s-a", "public", "lb1")
	stream := openStream(t, agentConn, agent.AgentUuid, 0)
	snapshot := recvMessage(t, stream).GetSnapshot()
	if snapshot == nil {
		t.Fatal("missing initial snapshot")
	}
	if err := stream.Send(&pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: snapshot.GetRevision(), Status: pb.ApplyStatus_APPLY_STATUS_APPLIED,
	}}}); err != nil {
		t.Fatalf("send ACK: %v", err)
	}
	_ = recvMessage(t, stream)

	report, err := mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agent.AgentUuid})
	if err != nil || !report.GetFound() {
		t.Fatalf("GetAgentReport = %+v err=%v", report, err)
	}
	if !report.GetReport().GetFresh() || report.GetReport().GetLastSyncUnixNano() == 0 || report.GetReport().GetStatusAgeSeconds() > 2 {
		t.Fatalf("fresh report = %+v, want fresh with lastSync and small age", report.GetReport())
	}

	// Age the stored heartbeat past the default 30s freshness threshold while
	// preserving the successful sync timestamp.
	stored, err := st.GetAgentReport(context.Background(), agent.AgentUuid)
	if err != nil {
		t.Fatalf("GetAgentReport store: %v", err)
	}
	stored.LastHeartbeat = time.Now().UTC().Add(-2 * time.Minute)
	if accepted, err := st.RecordAgentReport(context.Background(), *stored); err != nil || !accepted {
		t.Fatalf("RecordAgentReport stale = %v err=%v", accepted, err)
	}
	report, err = mgmt.GetAgentReport(context.Background(), &pb.GetAgentReportRequest{AgentUuid: agent.AgentUuid})
	if err != nil || !report.GetFound() {
		t.Fatalf("GetAgentReport stale = %+v err=%v", report, err)
	}
	if report.GetReport().GetFresh() || report.GetReport().GetStatusAgeSeconds() < 119 || report.GetReport().GetLastSyncUnixNano() == 0 {
		t.Fatalf("stale report = %+v, want fresh=false age>=119 and lastSync preserved", report.GetReport())
	}
}
