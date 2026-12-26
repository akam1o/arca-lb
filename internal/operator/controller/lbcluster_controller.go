package controller

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/akam1o/arca-lb/internal/lbcluster"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
)

const (
	lbClusterFinalizerName = "arca.io/lbcluster-protection"

	defaultAgentRegistrationNamespace = "arca-lb-system"
	defaultLBClusterRequeueAfter      = 15 * time.Second
)

// LBClusterReconciler reconciles LBCluster resources, tracks node/Agent
// readiness and gates multi-cluster activation on upgraded Agents.
type LBClusterReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	Recorder                record.EventRecorder
	AgentNamespace          string
	AgentLeaseFreshness     time.Duration
	AgentStatusRequeueAfter time.Duration
	Now                     func() time.Time
	Controller              pb.ManagementServiceClient
	ControllerTargetName    string
}

// +kubebuilder:rbac:groups=arca.io,resources=lbclusters,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=arca.io,resources=lbclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=arca.io,resources=lbclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch

// Reconcile handles LBCluster create/update/delete.
func (r *LBClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var cluster v1alpha1.LBCluster
	if err := r.Get(ctx, req.NamespacedName, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get LBCluster: %w", err)
	}

	if !cluster.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &cluster)
	}

	if !controllerutil.ContainsFinalizer(&cluster, lbClusterFinalizerName) {
		controllerutil.AddFinalizer(&cluster, lbClusterFinalizerName)
		if err := r.Update(ctx, &cluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add LBCluster finalizer: %w", err)
		}
		return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
	}

	var clusters v1alpha1.LBClusterList
	if err := r.List(ctx, &clusters); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list LBClusters: %w", err)
	}
	var vips v1alpha1.VirtualIPList
	if err := r.List(ctx, &vips); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list VirtualIPs: %w", err)
	}

	oldConditions := append([]metav1.Condition(nil), cluster.Status.Conditions...)
	newStatus := r.buildStatus(ctx, &cluster, clusters.Items, vips.Items)
	newStatus = sanitizeLBClusterStatus(newStatus)

	if !equality.Semantic.DeepEqual(cluster.Status, newStatus) {
		cluster.Status = newStatus
		if err := r.Status().Update(ctx, &cluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update LBCluster status: %w", err)
		}
		r.emitConditionEvents(&cluster, oldConditions, newStatus.Conditions)
	}

	logger.V(1).Info("LBCluster reconciled", "name", cluster.Name, "active", newStatus.Active)
	return ctrl.Result{RequeueAfter: r.effectiveRequeueAfter()}, nil
}

func (r *LBClusterReconciler) reconcileDelete(ctx context.Context, cluster *v1alpha1.LBCluster) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cluster, lbClusterFinalizerName) {
		return ctrl.Result{}, nil
	}
	var vips v1alpha1.VirtualIPList
	if err := r.List(ctx, &vips); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list VirtualIPs: %w", err)
	}
	var inUse []string
	for i := range vips.Items {
		if lbcluster.EffectiveName(&vips.Items[i]) == cluster.Name {
			inUse = append(inUse, vips.Items[i].Namespace+"/"+vips.Items[i].Name)
		}
	}
	if len(inUse) > 0 {
		if r.Recorder != nil {
			r.Recorder.Eventf(cluster, corev1.EventTypeWarning, "ClusterInUse",
				"LBCluster %q still owns %d VirtualIP(s): %v", cluster.Name, len(inUse), inUse)
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	controllerutil.RemoveFinalizer(cluster, lbClusterFinalizerName)
	if err := r.Update(ctx, cluster); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove LBCluster finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *LBClusterReconciler) buildStatus(ctx context.Context, cluster *v1alpha1.LBCluster, clusters []v1alpha1.LBCluster, vips []v1alpha1.VirtualIP) v1alpha1.LBClusterStatus {
	now := r.currentTime()
	status := v1alpha1.LBClusterStatus{
		ObservedGeneration: cluster.Generation,
		TotalNodes:         len(cluster.Spec.Nodes),
	}

	activeCond := metav1.Condition{
		Type:               lbcluster.ConditionActive,
		ObservedGeneration: cluster.Generation,
	}
	agentsCond := metav1.Condition{
		Type:               lbcluster.ConditionAllAgentsUpgraded,
		ObservedGeneration: cluster.Generation,
	}
	nodesCond := metav1.Condition{
		Type:               lbcluster.ConditionNodesReady,
		ObservedGeneration: cluster.Generation,
	}

	validSpec := true
	if err := lbcluster.ValidateSpec(&cluster.Spec); err != nil {
		validSpec = false
		activeCond.Status = metav1.ConditionFalse
		activeCond.Reason = lbcluster.ReasonInvalidSpec
		activeCond.Message = err.Error()
	}

	overlaps := lbcluster.OverlappingClusters(clusters)
	overlapReason := overlaps[cluster.Name]

	nodeReady := r.nodeReadiness(ctx, cluster)
	registrations := r.agentRegistrations(ctx, now)
	controllerAgents := r.controllerAgentRegistrations(ctx)
	allUpgraded := r.allAgentPodsUpgraded(ctx, registrations, controllerAgents, now)

	if allUpgraded {
		agentsCond.Status = metav1.ConditionTrue
		agentsCond.Reason = "AllAgentsUpgraded"
		agentsCond.Message = "All Agents report cluster-scoping capability"
	} else {
		agentsCond.Status = metav1.ConditionFalse
		agentsCond.Reason = lbcluster.ReasonAgentsNotUpgraded
		agentsCond.Message = "One or more Agents have not reported cluster-scoping capability"
	}

	status.NodeStatuses = make([]v1alpha1.LBClusterNodeStatus, 0, len(cluster.Spec.Nodes))
	effectiveTarget := cluster.Spec.TargetRef
	if effectiveTarget == "" {
		effectiveTarget = r.ControllerTargetName
	}
	for _, node := range cluster.Spec.Nodes {
		reg := registrations[node]
		var controllerReg *pb.AgentRegistration
		for _, candidate := range controllerAgents {
			if candidate.GetTargetRef() == effectiveTarget && candidate.GetClusterRef() == cluster.Name && candidate.GetNodeName() == node {
				controllerReg = candidate
				break
			}
		}
		controllerReady := controllerReg != nil
		entry := v1alpha1.LBClusterNodeStatus{
			Node:       node,
			Ready:      nodeReady[node],
			AgentReady: reg.readyAt(now, r.effectiveFreshness()) || controllerReady,
		}
		if reg.lease != nil {
			entry.AgentVersion = reg.lease.Annotations[lbcluster.AnnotationAgentVersion]
			if reg.lease.Spec.RenewTime != nil {
				t := metav1.NewTime(reg.lease.Spec.RenewTime.Time)
				entry.LastSeen = &t
			}
		} else if controllerReady {
			entry.AgentVersion = controllerReg.GetVersion()
		}
		if entry.Ready && entry.AgentReady {
			status.ReadyNodes++
		}
		status.NodeStatuses = append(status.NodeStatuses, entry)
	}

	if validSpec && overlapReason == "" && (cluster.Name == v1alpha1.DefaultLBClusterName || allUpgraded) {
		activeCond.Status = metav1.ConditionTrue
		activeCond.Reason = lbcluster.ReasonActive
		activeCond.Message = fmt.Sprintf("LBCluster %q is active", cluster.Name)
		if cluster.Name == v1alpha1.DefaultLBClusterName {
			activeCond.Reason = lbcluster.ReasonDefaultCluster
			activeCond.Message = "Default LBCluster is active for legacy and explicit VirtualIPs"
		}
		status.Active = true
	} else {
		activeCond.Status = metav1.ConditionFalse
		status.Active = false
		switch {
		case !validSpec:
		case overlapReason != "":
			activeCond.Reason = lbcluster.ReasonNodeOverlap
			activeCond.Message = overlapReason
		default:
			activeCond.Reason = lbcluster.ReasonAgentsNotUpgraded
			activeCond.Message = "Multi-cluster activation is blocked until all Agents are upgraded"
		}
	}

	if len(cluster.Spec.Nodes) == 0 {
		nodesCond.Status = metav1.ConditionFalse
		nodesCond.Reason = lbcluster.ReasonNoNodes
		nodesCond.Message = "LBCluster has no member nodes"
	} else if status.ReadyNodes == len(cluster.Spec.Nodes) {
		nodesCond.Status = metav1.ConditionTrue
		nodesCond.Reason = lbcluster.ReasonNodesReady
		nodesCond.Message = fmt.Sprintf("%d/%d member nodes are ready", status.ReadyNodes, len(cluster.Spec.Nodes))
	} else {
		nodesCond.Status = metav1.ConditionFalse
		nodesCond.Reason = lbcluster.ReasonNodesNotReady
		nodesCond.Message = fmt.Sprintf("%d/%d member nodes are ready", status.ReadyNodes, len(cluster.Spec.Nodes))
	}

	status.Conditions = append([]metav1.Condition(nil), cluster.Status.Conditions...)
	meta.SetStatusCondition(&status.Conditions, activeCond)
	meta.SetStatusCondition(&status.Conditions, agentsCond)
	meta.SetStatusCondition(&status.Conditions, nodesCond)

	for i := range vips {
		vip := &vips[i]
		if lbcluster.EffectiveName(vip) != cluster.Name {
			continue
		}
		status.VIPCount++
		placement := lbcluster.EvaluatePlacement(vip, clusters, vips, false)
		ready := meta.FindStatusCondition(vip.Status.Conditions, "Ready")
		if !placement.Valid || (ready != nil && ready.Status == metav1.ConditionFalse) {
			status.FailedVIPCount++
		}
	}

	return status
}

type agentRegistration struct {
	lease *coordinationv1.Lease
}

func (r *LBClusterReconciler) agentRegistrations(ctx context.Context, _ time.Time) map[string]agentRegistration {
	namespace := r.AgentNamespace
	if namespace == "" {
		namespace = os.Getenv("POD_NAMESPACE")
	}
	if namespace == "" {
		namespace = defaultAgentRegistrationNamespace
	}
	out := make(map[string]agentRegistration)
	var leases coordinationv1.LeaseList
	if err := r.List(ctx, &leases, client.InNamespace(namespace)); err != nil {
		return out
	}
	for i := range leases.Items {
		lease := &leases.Items[i]
		if lease.Labels[lbcluster.AgentLeaseLabel] != lbcluster.AgentLeaseLabelValue {
			continue
		}
		node := lease.Spec.HolderIdentity
		if node == nil || *node == "" {
			continue
		}
		out[*node] = agentRegistration{lease: lease}
	}
	return out
}

func (r *LBClusterReconciler) allAgentPodsUpgraded(ctx context.Context, registrations map[string]agentRegistration, controllerAgents []*pb.AgentRegistration, now time.Time) bool {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.MatchingLabels{"app.kubernetes.io/name": lbcluster.AgentLeaseLabelValue}); err != nil {
		return false
	}
	agentNodes := make(map[string]struct{})
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		agentNodes[pod.Spec.NodeName] = struct{}{}
	}
	if len(agentNodes) == 0 {
		return false
	}
	for node := range agentNodes {
		if registrations[node].readyAt(now, r.effectiveFreshness()) {
			continue
		}
		capable := false
		for _, agent := range controllerAgents {
			if agent.GetNodeName() == node && hasCapability(agent.GetCapabilities(), "controller-source") {
				capable = true
				break
			}
		}
		if !capable {
			return false
		}
	}
	return true
}

func (r *LBClusterReconciler) controllerAgentRegistrations(ctx context.Context) []*pb.AgentRegistration {
	if r.Controller == nil {
		return nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := r.Controller.ListAgentRegistrations(reqCtx, &pb.ListAgentRegistrationsRequest{})
	if err != nil {
		return nil
	}
	out := make([]*pb.AgentRegistration, 0, len(resp.GetAgents()))
	for _, agent := range resp.GetAgents() {
		if agent == nil || agent.GetNodeName() == "" || !hasCapability(agent.GetCapabilities(), "controller-source") {
			continue
		}
		out = append(out, agent)
	}
	return out
}

func hasCapability(capabilities []string, want string) bool {
	for _, capability := range capabilities {
		if capability == want {
			return true
		}
	}
	return false
}

func (r agentRegistration) readyAt(now time.Time, freshness time.Duration) bool {
	if r.lease == nil || r.lease.Annotations[lbcluster.AnnotationClusterCapable] != "true" || r.lease.Spec.RenewTime == nil {
		return false
	}
	if freshness <= 0 {
		freshness = lbcluster.AgentLeaseFreshness
	}
	return now.Sub(r.lease.Spec.RenewTime.Time) <= freshness
}

func (r *LBClusterReconciler) nodeReadiness(ctx context.Context, cluster *v1alpha1.LBCluster) map[string]bool {
	out := make(map[string]bool, len(cluster.Spec.Nodes))
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return out
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		ready := false
		if cond := findNodeCondition(node, corev1.NodeReady); cond != nil && cond.Status == corev1.ConditionTrue {
			ready = true
		}
		out[node.Name] = ready
	}
	return out
}

func findNodeCondition(node *corev1.Node, conditionType corev1.NodeConditionType) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type == conditionType {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

func sanitizeLBClusterStatus(status v1alpha1.LBClusterStatus) v1alpha1.LBClusterStatus {
	if len(status.NodeStatuses) > 256 {
		status.NodeStatuses = status.NodeStatuses[:256]
	}
	return status
}

func (r *LBClusterReconciler) currentTime() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *LBClusterReconciler) effectiveFreshness() time.Duration {
	if r.AgentLeaseFreshness > 0 {
		return r.AgentLeaseFreshness
	}
	return lbcluster.AgentLeaseFreshness
}

func (r *LBClusterReconciler) effectiveRequeueAfter() time.Duration {
	if r.AgentStatusRequeueAfter > 0 {
		return r.AgentStatusRequeueAfter
	}
	return defaultLBClusterRequeueAfter
}

func (r *LBClusterReconciler) emitConditionEvents(cluster *v1alpha1.LBCluster, oldConditions, newConditions []metav1.Condition) {
	if r.Recorder == nil || cluster == nil {
		return
	}
	oldByType := make(map[string]metav1.Condition, len(oldConditions))
	for _, condition := range oldConditions {
		oldByType[condition.Type] = condition
	}
	for _, next := range newConditions {
		prev, existed := oldByType[next.Type]
		if existed && prev.Status == next.Status && prev.Reason == next.Reason && prev.Message == next.Message {
			continue
		}
		eventType := corev1.EventTypeNormal
		if next.Status != metav1.ConditionTrue {
			eventType = corev1.EventTypeWarning
		}
		r.Recorder.Eventf(cluster, eventType, next.Type+"Changed", "%s=%s (%s): %s", next.Type, next.Status, next.Reason, next.Message)
	}
}

// SetupWithManager registers the LBCluster controller with the manager.
func (r *LBClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.LBCluster{}).
		Watches(&v1alpha1.VirtualIP{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			vip, ok := obj.(*v1alpha1.VirtualIP)
			if !ok {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: lbcluster.EffectiveName(vip)}}}
		})).
		Complete(r)
}
