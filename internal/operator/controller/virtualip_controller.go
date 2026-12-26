// Package controller implements the Kubernetes controller for VirtualIP resources.
package controller

import (
	"context"
	"fmt"
	"time"

	agentstatus "github.com/akam1o/arca-lb/internal/agent/status"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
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
	finalizerName = "arca.io/virtualip-protection"
)

// VirtualIPReconciler reconciles a VirtualIP object.
type VirtualIPReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	Recorder                record.EventRecorder
	AgentStatusTTL          time.Duration
	AgentStatusRequeueAfter time.Duration
}

// +kubebuilder:rbac:groups=arca.io,resources=virtualips,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=arca.io,resources=virtualips/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=arca.io,resources=virtualips/finalizers,verbs=update

// Reconcile handles VirtualIP create/update/delete events.
// The operator's role is to:
// 1. Ensure the finalizer is present for cleanup
// 2. Validate configuration
// 3. Update the status with backend count and conditions
//
// The actual data-plane programming is done by the Agent (watching the same CRDs).
func (r *VirtualIPReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the VirtualIP
	var vip v1alpha1.VirtualIP
	if err := r.Get(ctx, req.NamespacedName, &vip); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("VirtualIP deleted, nothing to reconcile")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get VirtualIP: %w", err)
	}

	// Handle deletion
	if !vip.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&vip, finalizerName) {
			// Perform cleanup logic if needed (agents handle their own cleanup via watch)
			logger.Info("VirtualIP being deleted, removing finalizer")

			controllerutil.RemoveFinalizer(&vip, finalizerName)
			if err := r.Update(ctx, &vip); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
			}
		}
		return ctrl.Result{}, nil
	}

	// Ensure finalizer
	if !controllerutil.ContainsFinalizer(&vip, finalizerName) {
		controllerutil.AddFinalizer(&vip, finalizerName)
		if err := r.Update(ctx, &vip); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer: %w", err)
		}
		// Requeue to continue reconciliation with the updated object.
		return ctrl.Result{RequeueAfter: time.Nanosecond}, nil
	}

	placement, allowedNodes, err := r.evaluatePlacement(ctx, &vip)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Update status
	if err := r.updateStatusForPlacement(ctx, &vip, placement, allowedNodes); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("VirtualIP reconciled",
		"address", vip.Spec.Address,
		"port", vip.Spec.Port,
		"backends", len(vip.Spec.Backends))

	result := ctrl.Result{}
	if r.shouldRequeueAgentStatusPrune(&vip) {
		result.RequeueAfter = r.effectiveAgentStatusRequeueAfter()
	}
	return result, nil
}

// SetupWithManager registers the controller with the manager.
func (r *VirtualIPReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.VirtualIP{}).
		Watches(&v1alpha1.LBCluster{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			cluster, ok := obj.(*v1alpha1.LBCluster)
			if !ok {
				return nil
			}
			var vips v1alpha1.VirtualIPList
			if err := r.List(ctx, &vips); err != nil {
				return nil
			}
			requests := make([]reconcile.Request, 0)
			for i := range vips.Items {
				if lbcluster.EffectiveName(&vips.Items[i]) == cluster.Name {
					requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
						Namespace: vips.Items[i].Namespace,
						Name:      vips.Items[i].Name,
					}})
				}
			}
			return requests
		})).
		Complete(r)
}

func (r *VirtualIPReconciler) evaluatePlacement(ctx context.Context, vip *v1alpha1.VirtualIP) (lbcluster.Placement, map[string]struct{}, error) {
	var clusters v1alpha1.LBClusterList
	if err := r.List(ctx, &clusters); err != nil {
		return lbcluster.Placement{}, nil, fmt.Errorf("failed to list LBClusters: %w", err)
	}
	var vips v1alpha1.VirtualIPList
	if err := r.List(ctx, &vips); err != nil {
		return lbcluster.Placement{}, nil, fmt.Errorf("failed to list VirtualIPs: %w", err)
	}
	placement := lbcluster.EvaluatePlacement(vip, clusters.Items, vips.Items, true)
	if placement.Cluster == v1alpha1.DefaultLBClusterName {
		var nodes corev1.NodeList
		if err := r.List(ctx, &nodes); err == nil {
			allNodes := make([]string, 0, len(nodes.Items))
			for i := range nodes.Items {
				allNodes = append(allNodes, nodes.Items[i].Name)
			}
			return placement, lbcluster.ClusterNodes(clusters.Items, placement.Cluster, allNodes), nil
		}
	}
	cluster := lbcluster.FindCluster(clusters.Items, placement.Cluster)
	if cluster == nil {
		return placement, nil, nil
	}
	return placement, lbcluster.ClusterNodes(clusters.Items, placement.Cluster, nil), nil
}

func (r *VirtualIPReconciler) updateStatus(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	return r.updateStatusForPlacement(ctx, vip, lbcluster.Placement{Cluster: lbcluster.EffectiveName(vip), Valid: true}, nil)
}

func (r *VirtualIPReconciler) updateStatusForPlacement(ctx context.Context, vip *v1alpha1.VirtualIP, placement lbcluster.Placement, allowedNodes map[string]struct{}) error {
	oldConditions := append([]metav1.Condition(nil), vip.Status.Conditions...)
	newStatus := v1alpha1.VirtualIPStatus{
		// Backend health is observed by the agent. Do not advance this generation
		// from the operator while carrying forward agent-owned health fields.
		ObservedGeneration: vip.Status.ObservedGeneration,
		TotalBackends:      len(vip.Spec.Backends),
		HealthyBackends:    vip.Status.HealthyBackends, // Preserved from agent updates
		Backends:           vip.Status.Backends,        // Preserved from agent updates
		AgentStatuses:      vip.Status.AgentStatuses,   // Preserved from agent updates
	}

	newStatus.Conditions = vip.Status.Conditions
	if newStatus.ObservedGeneration == vip.Generation {
		aggregate := vip.DeepCopy()
		aggregate.Status = newStatus
		agentstatus.RefreshAggregateStatusForNodes(
			aggregate,
			vip.Generation,
			time.Now(),
			r.effectiveAgentStatusTTL(),
			allowedNodes,
		)
		newStatus = aggregate.Status
	} else if allowedNodes != nil {
		filtered := make([]v1alpha1.AgentStatus, 0, len(newStatus.AgentStatuses))
		for _, status := range newStatus.AgentStatuses {
			if _, ok := allowedNodes[status.AgentID]; ok {
				filtered = append(filtered, status)
			}
		}
		newStatus.AgentStatuses = filtered
	}

	newStatus = agentstatus.SanitizeVirtualIPStatus(newStatus)

	// Set Ready condition based on configuration validity and placement.
	readyCond := metav1.Condition{
		Type:               "Ready",
		ObservedGeneration: vip.Generation,
	}

	if err := validateSpec(&vip.Spec); err != nil {
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = "InvalidSpec"
		readyCond.Message = err.Error()
	} else if !placement.Valid {
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = placement.Reason
		readyCond.Message = placement.Message
	} else if newStatus.TotalBackends == 0 {
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = "NoBackends"
		readyCond.Message = "No backends configured"
	} else {
		readyCond.Status = metav1.ConditionTrue
		readyCond.Reason = "Configured"
		readyCond.Message = fmt.Sprintf("%d backends configured", newStatus.TotalBackends)
	}

	meta.SetStatusCondition(&newStatus.Conditions, readyCond)

	if !equality.Semantic.DeepEqual(vip.Status, newStatus) {
		vip.Status = newStatus
		if err := r.Status().Update(ctx, vip); err != nil {
			return fmt.Errorf("failed to update status: %w", err)
		}
		r.emitConditionEvents(vip, oldConditions, newStatus.Conditions)
	}

	return nil
}

func (r *VirtualIPReconciler) emitConditionEvents(vip *v1alpha1.VirtualIP, oldConditions, newConditions []metav1.Condition) {
	if r.Recorder == nil || vip == nil {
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
		eventType := "Normal"
		if next.Status != metav1.ConditionTrue {
			eventType = "Warning"
		}
		reason := next.Type + "Changed"
		message := fmt.Sprintf("%s=%s (%s): %s", next.Type, next.Status, next.Reason, next.Message)
		r.Recorder.Event(vip, eventType, reason, message)
	}
}

func (r *VirtualIPReconciler) effectiveAgentStatusTTL() time.Duration {
	if r.AgentStatusTTL > 0 {
		return r.AgentStatusTTL
	}
	return agentstatus.DefaultAgentStatusTTL
}

func (r *VirtualIPReconciler) effectiveAgentStatusRequeueAfter() time.Duration {
	if r.AgentStatusRequeueAfter > 0 {
		return r.AgentStatusRequeueAfter
	}
	ttl := r.effectiveAgentStatusTTL()
	if ttl <= 2*time.Second {
		return ttl
	}
	return ttl / 2
}

func (r *VirtualIPReconciler) shouldRequeueAgentStatusPrune(vip *v1alpha1.VirtualIP) bool {
	if vip == nil {
		return false
	}
	return vip.Status.ObservedGeneration == vip.Generation && len(vip.Status.AgentStatuses) > 0
}

func validateSpec(spec *v1alpha1.VirtualIPSpec) error {
	return vipvalidation.ValidateSpec(spec)
}
