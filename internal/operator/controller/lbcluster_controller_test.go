package controller

import (
	"context"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newClusterTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("core AddToScheme: %v", err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("coordination AddToScheme: %v", err)
	}
	return scheme
}

func readyNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}},
	}
}

func agentPod(node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "arca-lb-agent-" + node,
			Namespace: "arca-lb-system",
			Labels:    map[string]string{"app.kubernetes.io/name": "arca-lb-agent"},
		},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func agentLease(node string, renew time.Time, capable bool) *coordinationv1.Lease {
	duration := int32(30)
	holder := node
	micro := metav1.NewMicroTime(renew)
	annotations := map[string]string{lbcluster.AnnotationAgentVersion: "0.15.0"}
	if capable {
		annotations[lbcluster.AnnotationClusterCapable] = "true"
	}
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:        lbcluster.AgentLeaseName(node),
			Namespace:   "arca-lb-system",
			Labels:      lbcluster.AgentLeaseLabels(),
			Annotations: annotations,
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &duration,
			RenewTime:            &micro,
		},
	}
}

func TestLBClusterActivationBlockedUntilAgentsRegisterCapability(t *testing.T) {
	scheme := newClusterTestScheme(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", Finalizers: []string{lbClusterFinalizerName}},
		Spec:       v1alpha1.LBClusterSpec{Nodes: []string{"lb03"}, VIPRanges: []string{"10.82.0.0/24"}},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LBCluster{}).
		WithObjects(cluster, readyNode("lb03"), agentPod("lb03")).Build()
	reconciler := &LBClusterReconciler{Client: k8sClient, Scheme: scheme, Now: func() time.Time { return now }}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var got v1alpha1.LBCluster
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status.Active {
		t.Fatal("cluster activated before Agent capability lease was present")
	}
	if got.Status.VIPCount != 0 || got.Status.ReadyNodes != 0 {
		t.Fatalf("status = %+v", got.Status)
	}

	lease := agentLease("lb03", now.Add(-5*time.Second), true)
	if err := k8sClient.Create(context.Background(), lease); err != nil {
		t.Fatalf("Create lease: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile after lease: %v", err)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Status.Active {
		t.Fatalf("cluster not active after capability lease: %+v", got.Status)
	}
	if got.Status.ReadyNodes != 1 || len(got.Status.NodeStatuses) != 1 || !got.Status.NodeStatuses[0].AgentReady {
		t.Fatalf("node status = %+v", got.Status.NodeStatuses)
	}
	if cond := metaFind(got.Status.Conditions, lbcluster.ConditionActive); cond == nil || cond.Status != metav1.ConditionTrue || cond.LastTransitionTime.IsZero() {
		t.Fatalf("Active condition = %+v", cond)
	}
}

func TestLBClusterDefaultActiveAndOverlapRejected(t *testing.T) {
	scheme := newClusterTestScheme(t)
	defaultCluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Finalizers: []string{lbClusterFinalizerName}},
		Spec:       v1alpha1.LBClusterSpec{Nodes: []string{"lb01"}},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LBCluster{}).
		WithObjects(defaultCluster, readyNode("lb01"), readyNode("lb02"),
			agentPod("lb01"), agentPod("lb02"), agentLease("lb01", time.Now(), true), agentLease("lb02", time.Now(), true)).Build()
	reconciler := &LBClusterReconciler{Client: k8sClient, Scheme: scheme}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}}); err != nil {
		t.Fatalf("Reconcile default: %v", err)
	}
	var gotDefault v1alpha1.LBCluster
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "default"}, &gotDefault); err != nil {
		t.Fatalf("Get default: %v", err)
	}
	if !gotDefault.Status.Active {
		t.Fatalf("default cluster should be active: %+v", gotDefault.Status)
	}

	other := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", Finalizers: []string{lbClusterFinalizerName}},
		Spec:       v1alpha1.LBClusterSpec{Nodes: []string{"lb01", "lb02"}},
	}
	if err := k8sClient.Create(context.Background(), other); err != nil {
		t.Fatalf("Create internal: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile internal: %v", err)
	}
	var gotInternal v1alpha1.LBCluster
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &gotInternal); err != nil {
		t.Fatalf("Get internal: %v", err)
	}
	if gotInternal.Status.Active {
		t.Fatal("overlapping cluster must not activate")
	}
	if cond := metaFind(gotInternal.Status.Conditions, lbcluster.ConditionActive); cond == nil || cond.Reason != lbcluster.ReasonNodeOverlap {
		t.Fatalf("Active condition = %+v, want NodeOverlap", cond)
	}
}

func TestLBClusterDeleteBlockedWhileInUse(t *testing.T) {
	scheme := newClusterTestScheme(t)
	now := metav1.Now()
	cluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", Finalizers: []string{lbClusterFinalizerName}, DeletionTimestamp: &now},
		Spec:       v1alpha1.LBClusterSpec{Nodes: []string{"lb03"}},
	}
	vip := newTestVirtualIP("default", "web")
	vip.Spec.ClusterRef = "internal"
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LBCluster{}, &v1alpha1.VirtualIP{}).
		WithObjects(cluster, vip).Build()
	reconciler := &LBClusterReconciler{Client: k8sClient, Scheme: scheme}

	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var got v1alpha1.LBCluster
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &got); err != nil {
		t.Fatalf("Get cluster: %v", err)
	}
	if len(got.Finalizers) == 0 {
		t.Fatal("in-use LBCluster lost its finalizer")
	}

	if err := k8sClient.Delete(context.Background(), vip); err != nil {
		t.Fatalf("Delete VIP: %v", err)
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile after VIP delete: %v", err)
	}
	err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &got)
	if err == nil && len(got.Finalizers) > 0 {
		t.Fatal("unused LBCluster finalizer was not removed")
	}
}

func metaFind(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

type staticAgentListClient struct {
	pb.ManagementServiceClient
	agents []*pb.AgentRegistration
}

func (c *staticAgentListClient) ListAgentRegistrations(_ context.Context, _ *pb.ListAgentRegistrationsRequest, _ ...grpc.CallOption) (*pb.ListAgentRegistrationsResponse, error) {
	return &pb.ListAgentRegistrationsResponse{Agents: c.agents}, nil
}

func TestLBClusterUsesControllerAgentRegistrationDuringMigration(t *testing.T) {
	scheme := newClusterTestScheme(t)
	cluster := &v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", Finalizers: []string{lbClusterFinalizerName}},
		Spec:       v1alpha1.LBClusterSpec{TargetRef: "k8s-a", Nodes: []string{"lb03"}},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LBCluster{}).
		WithObjects(cluster, readyNode("lb03"), agentPod("lb03")).Build()
	controllerClient := &staticAgentListClient{agents: []*pb.AgentRegistration{{
		AgentUuid: "11111111-1111-1111-1111-111111111111", TargetRef: "k8s-a", ClusterRef: "internal",
		NodeName: "lb03", AuthIdentity: "spiffe://arca/agent/lb03", Version: "0.18.0",
		Capabilities: []string{"controller-source", "stateless"},
	}}}
	reconciler := &LBClusterReconciler{
		Client: k8sClient, Scheme: scheme, Controller: controllerClient, ControllerTargetName: "k8s-a",
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var got v1alpha1.LBCluster
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Status.Active || got.Status.ReadyNodes != 1 || !got.Status.NodeStatuses[0].AgentReady || got.Status.NodeStatuses[0].AgentVersion != "0.18.0" {
		t.Fatalf("status with Controller-registered Agent = %+v, want active/ready", got.Status)
	}

	// Same node name on another target must not satisfy this cluster.
	controllerClient.agents[0].TargetRef = "other-target"
	controllerClient.agents[0].ClusterRef = "other-cluster"
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "internal"}}); err != nil {
		t.Fatalf("Reconcile other target: %v", err)
	}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "internal"}, &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status.ReadyNodes != 0 || got.Status.NodeStatuses[0].AgentReady {
		t.Fatalf("status with Agent on another target = %+v, want not ready", got.Status)
	}
}
