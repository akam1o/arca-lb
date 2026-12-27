package server

import (
	"bytes"
	"context"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func startTestRESTServer(t *testing.T, pki *testPKI, st store.Store, allowed ...string) (*Server, *RESTServer, string) {
	t.Helper()
	cfg := &config.Config{
		GRPC: config.GRPCConfig{
			ListenAddress:        "127.0.0.1:0",
			CertFile:             pki.serverFile,
			KeyFile:              pki.keyFile,
			ClientCAFile:         pki.caFile,
			ManagementIdentities: []string{"operator"},
		},
		REST: config.RESTConfig{ListenAddress: "127.0.0.1:0", AllowedIdentities: allowed},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, st, logger)
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	rest, err := NewRESTServer(cfg, srv, logger)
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
	return srv, rest, listener.Addr().String()
}

func restHTTPClient(t *testing.T, pki *testPKI, identity string) *http.Client {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: pki.clientTLS(t, identity)}
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func doREST(t *testing.T, client *http.Client, method, url string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, data
}

func restVIPBody(name, namespace, address string) map[string]any {
	return map[string]any{
		"apiVersion": "arca.io/v1alpha1",
		"kind":       "VirtualIP",
		"metadata": map[string]any{
			"name":        name,
			"namespace":   namespace,
			"annotations": map[string]string{"arca.io/octavia-listener-id": "listener-1"},
		},
		"spec": map[string]any{
			"clusterRef": "vm-edge",
			"address":    address,
			"port":       80,
			"protocol":   "TCP",
			"encapType":  "GRE4",
			"backends": []map[string]any{
				{"address": "10.80.0.11", "weight": 1},
			},
		},
	}
}

func decodeRESTVIP(t *testing.T, data []byte) restVIPResponse {
	t.Helper()
	var resp restVIPResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatalf("decode VIP response: %v (%s)", err, data)
	}
	return resp
}

func TestRESTVirtualIPCRUDIdempotencyPlacementAndOwnership(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	ctx := context.Background()
	target := store.DeploymentTarget{Name: "vm-site", Type: store.TargetTypeVM}
	clusters := []store.LBCluster{{Name: "vm-edge", TargetRef: "vm-site", Nodes: []string{"lb1"}, AllowedNamespaces: []string{"default"}, VIPRanges: []string{"10.82.0.0/24"}}}
	if _, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, nil, true); err != nil {
		t.Fatalf("seed target/cluster: %v", err)
	}
	_, _, addr := startTestRESTServer(t, pki, st, "rest-client", "rest-other", "octavia-driver")
	base := "https://" + addr
	client := restHTTPClient(t, pki, "rest-client")
	other := restHTTPClient(t, pki, "rest-other")
	octavia := restHTTPClient(t, pki, "octavia-driver")

	body := restVIPBody("web", "default", "10.82.0.10")
	code, data := doREST(t, client, http.MethodPost, base+"/api/v1/vips", body, map[string]string{"Idempotency-Key": "create-web-1"})
	if code != http.StatusCreated {
		t.Fatalf("create code = %d body=%s, want 201", code, data)
	}
	created := decodeRESTVIP(t, data)
	if created.Owner != "rest:rest-client" || created.Revision != 2 || created.Metadata.Annotations["arca.io/octavia-listener-id"] != "listener-1" {
		t.Fatalf("created VIP = %+v", created)
	}
	// Retrying the same create with the same key is idempotent.
	code, data = doREST(t, client, http.MethodPost, base+"/api/v1/vips", body, map[string]string{"Idempotency-Key": "create-web-1"})
	if code != http.StatusOK {
		t.Fatalf("idempotent create code = %d body=%s, want 200", code, data)
	}
	if retried := decodeRESTVIP(t, data); retried.Revision != created.Revision {
		t.Fatalf("idempotent retry revision = %d, want %d", retried.Revision, created.Revision)
	}
	// Reusing the key for a different resource is rejected.
	code, data = doREST(t, client, http.MethodPost, base+"/api/v1/vips", restVIPBody("web2", "default", "10.82.0.11"), map[string]string{"Idempotency-Key": "create-web-1"})
	if code != http.StatusConflict {
		t.Fatalf("idempotency key reuse code = %d body=%s, want 409", code, data)
	}
	// Same name with a different spec is a conflict, not an overwrite.
	code, _ = doREST(t, client, http.MethodPost, base+"/api/v1/vips", restVIPBody("web", "default", "10.82.0.12"), nil)
	if code != http.StatusConflict {
		t.Fatalf("duplicate name different spec code = %d, want 409", code)
	}

	// Placement rules are the same as gRPC/Operator.
	badNS := restVIPBody("badns", "other", "10.82.0.20")
	code, _ = doREST(t, client, http.MethodPost, base+"/api/v1/vips", badNS, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad namespace code = %d, want 400", code)
	}
	badRange := restVIPBody("badrange", "default", "10.90.0.20")
	code, _ = doREST(t, client, http.MethodPost, base+"/api/v1/vips", badRange, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad range code = %d, want 400", code)
	}

	// Another authenticated REST identity or Octavia cannot modify/delete it.
	updateBody := restVIPBody("web", "default", "10.82.0.10")
	updateBody["spec"].(map[string]any)["backends"] = []map[string]any{{"address": "10.80.0.12", "weight": 1}}
	for name, c := range map[string]*http.Client{"rest-other": other, "octavia-driver": octavia} {
		code, _ = doREST(t, c, http.MethodPut, base+"/api/v1/vips/default/web", updateBody, nil)
		if code != http.StatusForbidden {
			t.Fatalf("%s update cross-owner code = %d, want 403", name, code)
		}
		code, _ = doREST(t, c, http.MethodDelete, base+"/api/v1/vips/default/web", nil, nil)
		if code != http.StatusForbidden {
			t.Fatalf("%s delete cross-owner code = %d, want 403", name, code)
		}
	}
	code, _ = doREST(t, octavia, http.MethodPost, base+"/api/v1/vips", body, nil)
	if code != http.StatusForbidden {
		t.Fatalf("cross-owner create duplicate name code = %d, want 403", code)
	}
	// Operator import cannot overwrite a REST-owned VIP.
	foreignSpec := created.Spec.DeepCopy()
	_, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, []store.VirtualIP{{
		Namespace: "default", Name: "web", ClusterRef: "vm-edge", Spec: *foreignSpec,
	}}, true)
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("Operator import overwrite error = %v, want ErrConflict", err)
	}

	// Owner update succeeds with a matching resourceVersion; stale CAS is 409.
	updateBody["metadata"].(map[string]any)["resourceVersion"] = "2"
	updateBody["metadata"].(map[string]any)["annotations"] = map[string]string{"arca.io/octavia-listener-id": "listener-2"}
	code, data = doREST(t, client, http.MethodPut, base+"/api/v1/vips/default/web", updateBody, nil)
	if code != http.StatusOK {
		t.Fatalf("update code = %d body=%s, want 200", code, data)
	}
	updated := decodeRESTVIP(t, data)
	if updated.Revision != 3 || updated.Spec.Backends[0].Address != "10.80.0.12" || updated.Metadata.Annotations["arca.io/octavia-listener-id"] != "listener-2" {
		t.Fatalf("updated VIP = %+v", updated)
	}
	code, _ = doREST(t, client, http.MethodPut, base+"/api/v1/vips/default/web", updateBody, nil)
	if code != http.StatusConflict {
		t.Fatalf("stale resourceVersion update code = %d, want 409", code)
	}

	// Status query reflects fresh Agent reports and becomes non-ready when stale.
	if _, err := store.UpsertAgent(ctx, st, store.AgentRegistration{
		AgentUUID: "11111111-1111-1111-1111-111111111111", TargetRef: "vm-site", ClusterRef: "vm-edge", NodeName: "lb1", AuthIdentity: "spiffe://vm-site/lb1",
	}); err != nil {
		t.Fatalf("UpsertAgent: %v", err)
	}
	epoch, err := st.NextAgentSession(ctx, "11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatalf("NextAgentSession: %v", err)
	}
	now := time.Now().UTC()
	// A fresh report for the previous revision is not ready for the updated VIP.
	if accepted, err := st.RecordAgentReport(ctx, store.AgentReport{
		AgentUUID: "11111111-1111-1111-1111-111111111111", Revision: 2, Status: store.ApplyStatusApplied,
		LastHeartbeat: now, LastSync: now, SessionEpoch: epoch,
	}); err != nil || !accepted {
		t.Fatalf("RecordAgentReport previous revision = %v err=%v", accepted, err)
	}
	code, data = doREST(t, client, http.MethodGet, base+"/api/v1/vips/default/web/status", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("pending status code = %d body=%s, want 200", code, data)
	}
	var statusResp struct {
		Metadata restMetadata  `json:"metadata"`
		Status   restVIPStatus `json:"status"`
	}
	if err := json.Unmarshal(data, &statusResp); err != nil {
		t.Fatalf("decode pending status: %v", err)
	}
	if statusResp.Status.Ready || statusResp.Status.ObservedGeneration >= statusResp.Metadata.Generation {
		t.Fatalf("pending status = metadata=%+v status=%+v", statusResp.Metadata, statusResp.Status)
	}
	if accepted, err := st.RecordAgentReport(ctx, store.AgentReport{
		AgentUUID: "11111111-1111-1111-1111-111111111111", Revision: 3, Status: store.ApplyStatusApplied,
		LastHeartbeat: now, LastSync: now, SessionEpoch: epoch,
	}); err != nil || !accepted {
		t.Fatalf("RecordAgentReport applied = %v err=%v", accepted, err)
	}
	code, data = doREST(t, client, http.MethodGet, base+"/api/v1/vips/default/web/status", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("status code = %d body=%s, want 200", code, data)
	}
	if err := json.Unmarshal(data, &statusResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !statusResp.Status.Ready || statusResp.Status.HealthyBackends != 1 || len(statusResp.Status.Agents) != 1 || !statusResp.Status.Agents[0].Fresh || statusResp.Status.ObservedGeneration != statusResp.Metadata.Generation {
		t.Fatalf("ready status = metadata=%+v status=%+v", statusResp.Metadata, statusResp.Status)
	}
	stale := now.Add(-2 * time.Minute)
	if accepted, err := st.RecordAgentReport(ctx, store.AgentReport{
		AgentUUID: "11111111-1111-1111-1111-111111111111", Revision: 3, Status: store.ApplyStatusApplied,
		LastHeartbeat: stale, LastSync: now, SessionEpoch: epoch,
	}); err != nil || !accepted {
		t.Fatalf("RecordAgentReport stale = %v err=%v", accepted, err)
	}
	code, data = doREST(t, client, http.MethodGet, base+"/api/v1/vips/default/web/status", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("stale status code = %d body=%s", code, data)
	}
	statusResp.Status = restVIPStatus{}
	if err := json.Unmarshal(data, &statusResp); err != nil {
		t.Fatalf("decode stale status: %v", err)
	}
	if statusResp.Status.Ready {
		t.Fatalf("stale status unexpectedly ready: %+v", statusResp.Status)
	}

	// Owner delete is idempotent.
	code, data = doREST(t, client, http.MethodDelete, base+"/api/v1/vips/default/web", nil, map[string]string{"Idempotency-Key": "delete-web-1"})
	if code != http.StatusNoContent {
		t.Fatalf("delete code = %d body=%s, want 204", code, data)
	}
	code, _ = doREST(t, client, http.MethodDelete, base+"/api/v1/vips/default/web", nil, map[string]string{"Idempotency-Key": "delete-web-1"})
	if code != http.StatusNoContent {
		t.Fatalf("idempotent delete retry code = %d, want 204", code)
	}
	code, _ = doREST(t, client, http.MethodGet, base+"/api/v1/vips/default/web", nil, nil)
	if code != http.StatusNotFound {
		t.Fatalf("get after delete code = %d, want 404", code)
	}

	// Identities outside allowedIdentities are rejected.
	unlisted := restHTTPClient(t, pki, "unlisted")
	code, _ = doREST(t, unlisted, http.MethodGet, base+"/api/v1/revision", nil, nil)
	if code != http.StatusForbidden {
		t.Fatalf("unlisted identity code = %d, want 403", code)
	}
}

func TestImportSnapshotUsesSamePlacementRulesAndOwnership(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	ctx := context.Background()
	clusters := []*pb.LBClusterConfig{
		{Name: "public", TargetRef: "site", Nodes: []string{"lb1"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.80.0.0/24"}},
		{Name: "internal", TargetRef: "site", Nodes: []string{"lb2"}, AllowedNamespaces: []string{"default"}, VipRanges: []string{"10.82.0.0/24"}},
	}
	if _, err := store.ImportSnapshot(ctx, st, "kubernetes",
		store.DeploymentTarget{Name: "site", Type: store.TargetTypeVM},
		[]store.LBCluster{
			{Name: "public", TargetRef: "site", Nodes: []string{"lb1"}, AllowedNamespaces: []string{"default"}, VIPRanges: []string{"10.80.0.0/24"}},
			{Name: "internal", TargetRef: "site", Nodes: []string{"lb2"}, AllowedNamespaces: []string{"default"}, VIPRanges: []string{"10.82.0.0/24"}},
		}, nil, true); err != nil {
		t.Fatalf("seed target/clusters: %v", err)
	}
	baseReq := func(vips ...*pb.VirtualIPConfig) *pb.ImportSnapshotRequest {
		return &pb.ImportSnapshotRequest{
			Source:   "kubernetes",
			Target:   &pb.DeploymentTarget{Name: "site", Type: pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM},
			Clusters: clusters, Vips: vips, Prune: true,
		}
	}
	// Seed a REST-owned VIP for cross-owner/address conflict checks.
	if _, err := st.Commit(ctx, store.ChangeSet{VIPsPut: []store.VirtualIP{{
		Namespace: "default", Name: "rest-owned", ClusterRef: "public", Owner: "rest:rest-client",
		Spec: v1alpha1.VirtualIPSpec{ClusterRef: "public", Address: "10.80.0.50", Port: 80, Protocol: v1alpha1.ProtocolTCP, EncapType: v1alpha1.EncapTypeGRE4},
	}}}); err != nil {
		t.Fatalf("seed REST VIP: %v", err)
	}
	for name, req := range map[string]*pb.ImportSnapshotRequest{
		"namespace": baseReq(testVIP("other", "web", "public", "10.80.0.10")),
		"range":     baseReq(testVIP("default", "web", "public", "10.90.0.10")),
		"conflict":  baseReq(testVIP("default", "web", "internal", "10.80.0.50")),
		"ownership": baseReq(testVIP("default", "rest-owned", "public", "10.80.0.50")),
	} {
		_, err := mgmt.ImportSnapshot(ctx, req)
		if status.Code(err) != codes.InvalidArgument && status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s import error = %v, want InvalidArgument or FailedPrecondition", name, err)
		}
	}
	// Node overlap within the same target is rejected, while the same node name
	// on another target is allowed.
	overlap := baseReq(testVIP("default", "web", "public", "10.80.0.10"))
	overlap.Clusters = []*pb.LBClusterConfig{clusters[0], &pb.LBClusterConfig{Name: "internal", TargetRef: "site", Nodes: []string{"lb1"}}}
	if _, err := mgmt.ImportSnapshot(ctx, overlap); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("overlap import error = %v, want InvalidArgument", err)
	}
	// Valid Operator import still works and cannot overwrite REST-owned VIP.
	if _, err := mgmt.ImportSnapshot(ctx, baseReq(testVIP("default", "web", "public", "10.80.0.10"))); err != nil {
		t.Fatalf("valid import: %v", err)
	}
	rest, err := st.GetVIP(ctx, "default", "rest-owned")
	if err != nil || rest.Owner != "rest:rest-client" {
		t.Fatalf("REST VIP after Operator import = %+v err=%v", rest, err)
	}
}

func TestManagementVirtualIPOwnershipAnnotationsAndPlacement(t *testing.T) {
	pki := newTestPKI(t)
	st := memory.New()
	tc := startTestController(t, pki, st)
	mgmt := pb.NewManagementServiceClient(tc.dial(t, "operator"))
	ctx := context.Background()
	if _, err := store.ImportSnapshot(ctx, st, "kubernetes",
		store.DeploymentTarget{Name: "vm-site", Type: store.TargetTypeVM},
		[]store.LBCluster{{Name: "vm-edge", TargetRef: "vm-site", Nodes: []string{"lb1"}, AllowedNamespaces: []string{"default"}, VIPRanges: []string{"10.82.0.0/24"}}},
		nil, true); err != nil {
		t.Fatalf("seed target/cluster: %v", err)
	}
	vip := testVIP("default", "grpc-web", "vm-edge", "10.82.0.30")
	vip.Owner = "rest:octavia-driver"
	vip.Annotations = map[string]string{"arca.io/octavia-listener-id": "listener-1"}
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: vip}); err != nil {
		t.Fatalf("UpsertVirtualIP: %v", err)
	}
	stored, err := st.GetVIP(ctx, "default", "grpc-web")
	if err != nil || stored.Annotations["arca.io/octavia-listener-id"] != "listener-1" {
		t.Fatalf("stored VIP = %+v err=%v", stored, err)
	}
	// Default management owner cannot modify or delete another owner's VIP.
	crossOwner := testVIP("default", "grpc-web", "vm-edge", "10.82.0.30")
	crossOwner.Owner = ""
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: crossOwner}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-owner upsert error = %v, want PermissionDenied", err)
	}
	if _, err := mgmt.DeleteVirtualIP(ctx, &pb.DeleteVirtualIPRequest{Namespace: "default", Name: "grpc-web"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-owner delete error = %v, want PermissionDenied", err)
	}
	// Same owner can update, and placement rules apply to gRPC as well.
	updated := testVIP("default", "grpc-web", "vm-edge", "10.82.0.31")
	updated.Owner = "rest:octavia-driver"
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: updated}); err != nil {
		t.Fatalf("same-owner upsert: %v", err)
	}
	outOfRange := testVIP("default", "grpc-bad-range", "vm-edge", "10.90.0.31")
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: outOfRange}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("out-of-range upsert error = %v, want InvalidArgument", err)
	}
	badNamespace := testVIP("other", "grpc-bad-ns", "vm-edge", "10.82.0.32")
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: badNamespace}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad-namespace upsert error = %v, want InvalidArgument", err)
	}
	if _, err := mgmt.DeleteVirtualIP(ctx, &pb.DeleteVirtualIPRequest{Namespace: "default", Name: "grpc-web", Owner: "rest:octavia-driver"}); err != nil {
		t.Fatalf("same-owner delete: %v", err)
	}
	// Default management ownership still works for existing arcalbctl behavior.
	managed := testVIP("default", "managed", "vm-edge", "10.82.0.33")
	managed.Owner = ""
	if _, err := mgmt.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: managed}); err != nil {
		t.Fatalf("default-owner upsert: %v", err)
	}
	if _, err := mgmt.DeleteVirtualIP(ctx, &pb.DeleteVirtualIPRequest{Namespace: "default", Name: "managed"}); err != nil {
		t.Fatalf("default-owner delete: %v", err)
	}
}
