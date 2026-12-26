package controller

import (
	"context"
	"testing"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type recordingManagementClient struct {
	pb.ManagementServiceClient
	requests []*pb.ImportSnapshotRequest
}

func (c *recordingManagementClient) ImportSnapshot(_ context.Context, in *pb.ImportSnapshotRequest, _ ...grpc.CallOption) (*pb.ImportSnapshotResponse, error) {
	c.requests = append(c.requests, in)
	return &pb.ImportSnapshotResponse{Revision: int64(len(c.requests)), Changed: true}, nil
}

func TestControllerImportReconcilerMapsMissingTargetAndPreservesOwnership(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme: %v", err)
	}
	defaultCluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1alpha1.LBClusterSpec{
			Nodes:             []string{"lb1", "lb2"},
			AllowedNamespaces: []string{"default"},
			VIPRanges:         []string{"10.80.0.0/24"},
		},
		Status: v1alpha1.LBClusterStatus{Active: true},
	}
	explicitCluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "internal"},
		Spec: v1alpha1.LBClusterSpec{
			TargetRef: "k8s-explicit",
			Nodes:     []string{"lb3", "lb4"},
		},
	}
	vipDefault := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "legacy"},
		Spec: v1alpha1.VirtualIPSpec{
			Address:   "10.80.0.100",
			Port:      80,
			Protocol:  v1alpha1.ProtocolTCP,
			EncapType: v1alpha1.EncapTypeGRE4,
			Backends:  []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
	}
	vipInternal := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "internal-web"},
		Spec: v1alpha1.VirtualIPSpec{
			ClusterRef: "internal",
			Address:    "10.82.0.100",
			Port:       80,
			Protocol:   v1alpha1.ProtocolTCP,
			EncapType:  v1alpha1.EncapTypeGRE4,
			Backends:   []v1alpha1.BackendSpec{{Address: "10.0.0.2", Weight: 1}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(defaultCluster, explicitCluster, vipDefault, vipInternal).Build()
	recorder := &recordingManagementClient{}
	reconciler := &ControllerImportReconciler{
		Client:       k8sClient,
		Scheme:       scheme,
		Controller:   recorder,
		Source:       "kubernetes",
		TargetName:   "k8s-orig",
		TargetType:   store.TargetTypeKubernetes,
		TargetRegion: "tokyo",
		RequeueAfter: 0,
	}
	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "sync"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile result = %+v, want periodic requeue", result)
	}
	if len(recorder.requests) != 1 {
		t.Fatalf("ImportSnapshot calls = %d, want 1", len(recorder.requests))
	}
	req := recorder.requests[0]
	if req.GetSource() != "kubernetes" || !req.GetPrune() {
		t.Fatalf("import source/prune = %q/%v", req.GetSource(), req.GetPrune())
	}
	if req.Target.GetName() != "k8s-orig" || req.Target.GetRegion() != "tokyo" || req.Target.GetType() != pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES {
		t.Fatalf("import target = %+v", req.Target)
	}
	clusters := map[string]*pb.LBClusterConfig{}
	for _, cluster := range req.Clusters {
		clusters[cluster.Name] = cluster
	}
	if clusters["default"].TargetRef != "k8s-orig" || !clusters["default"].Active || clusters["default"].Owner != "kubernetes" {
		t.Fatalf("default cluster import = %+v", clusters["default"])
	}
	if clusters["internal"].TargetRef != "k8s-explicit" || clusters["internal"].Owner != "kubernetes" {
		t.Fatalf("internal cluster import = %+v", clusters["internal"])
	}
	vips := map[string]*pb.VirtualIPConfig{}
	for _, vip := range req.Vips {
		vips[vip.Name] = vip
	}
	if vips["legacy"].ClusterRef != "default" || vips["legacy"].Owner != "kubernetes" {
		t.Fatalf("legacy VIP import = %+v", vips["legacy"])
	}
	if vips["internal-web"].ClusterRef != "internal" || vips["internal-web"].Owner != "kubernetes" || vips["internal-web"].Address != "10.82.0.100" {
		t.Fatalf("internal VIP import = %+v", vips["internal-web"])
	}

	// Repeated reconcile sends the same idempotent snapshot request.
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if len(recorder.requests) != 2 {
		t.Fatalf("ImportSnapshot calls after second reconcile = %d, want 2", len(recorder.requests))
	}
}

func TestParseTargetType(t *testing.T) {
	for input, want := range map[string]store.TargetType{
		"":           store.TargetTypeKubernetes,
		"kubernetes": store.TargetTypeKubernetes,
		"baremetal":  store.TargetTypeBareMetal,
		"bare-metal": store.TargetTypeBareMetal,
		"vm":         store.TargetTypeVM,
	} {
		got, err := ParseTargetType(input)
		if err != nil || got != want {
			t.Fatalf("ParseTargetType(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := ParseTargetType("invalid"); err == nil {
		t.Fatal("ParseTargetType(invalid) succeeded")
	}
}

func TestControllerImportReconcilerSynthesizesImplicitDefaultCluster(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 AddToScheme: %v", err)
	}
	vip := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "legacy"},
		Spec: v1alpha1.VirtualIPSpec{
			Address: "10.80.0.100", Port: 80, Protocol: v1alpha1.ProtocolTCP,
			EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		vip,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}},
	).Build()
	recorder := &recordingManagementClient{}
	reconciler := &ControllerImportReconciler{
		Client: k8sClient, Scheme: scheme, Controller: recorder,
		Source: "kubernetes", TargetName: "k8s-orig", TargetType: store.TargetTypeKubernetes,
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	req := recorder.requests[0]
	if len(req.Clusters) != 1 || req.Clusters[0].Name != "default" {
		t.Fatalf("clusters = %+v, want synthesized default cluster", req.Clusters)
	}
	if got := req.Clusters[0].Nodes; len(got) != 2 || got[0] != "node-a" || got[1] != "node-b" {
		t.Fatalf("default nodes = %#v, want sorted unclaimed nodes", got)
	}
	if req.Vips[0].ClusterRef != "default" {
		t.Fatalf("legacy VIP clusterRef = %q, want default", req.Vips[0].ClusterRef)
	}
}
