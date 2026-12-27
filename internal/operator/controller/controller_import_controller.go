package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ControllerImportReconciler imports Kubernetes VirtualIP and LBCluster CRDs
// idempotently into the v0.16 Controller. Missing LBCluster.spec.targetRef is
// mapped to the Operator's configured Kubernetes DeploymentTarget.
type ControllerImportReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	Recorder     record.EventRecorder
	Controller   pb.ManagementServiceClient
	Source       string
	TargetName   string
	TargetType   store.TargetType
	TargetRegion string
	RequeueAfter time.Duration
}

// SetupWithManager registers the import controller with the manager.
func (r *ControllerImportReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.LBCluster{}).
		Watches(&v1alpha1.VirtualIP{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "sync"}}}
		})).
		Complete(r)
}

// Reconcile builds and submits a complete source-owned import snapshot.
func (r *ControllerImportReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if r.Controller == nil {
		return ctrl.Result{}, nil
	}
	logger := log.FromContext(ctx)

	var clusters v1alpha1.LBClusterList
	if err := r.List(ctx, &clusters); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list LBClusters: %w", err)
	}
	var vips v1alpha1.VirtualIPList
	if err := r.List(ctx, &vips); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list VirtualIPs: %w", err)
	}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list Nodes: %w", err)
	}
	nodeNames := make([]string, 0, len(nodes.Items))
	for i := range nodes.Items {
		nodeNames = append(nodeNames, nodes.Items[i].Name)
	}

	req, err := r.buildImportRequest(clusters.Items, vips.Items, nodeNames)
	if err != nil {
		return ctrl.Result{}, err
	}
	if _, err := r.Controller.ImportSnapshot(ctx, req); err != nil {
		logger.Error(err, "failed to import CRDs into Controller")
		return ctrl.Result{}, err
	}
	logger.V(1).Info("imported CRDs into Controller", "clusters", len(req.Clusters), "vips", len(req.Vips), "target", req.Target.GetName())
	return ctrl.Result{RequeueAfter: r.effectiveRequeueAfter()}, nil
}

func (r *ControllerImportReconciler) effectiveRequeueAfter() time.Duration {
	if r.RequeueAfter > 0 {
		return r.RequeueAfter
	}
	return 30 * time.Second
}

func (r *ControllerImportReconciler) source() string {
	if r.Source != "" {
		return r.Source
	}
	return "kubernetes"
}

func (r *ControllerImportReconciler) targetName() string {
	if r.TargetName != "" {
		return r.TargetName
	}
	return "kubernetes"
}

func (r *ControllerImportReconciler) targetType() store.TargetType {
	if r.TargetType != "" {
		return r.TargetType
	}
	return store.TargetTypeKubernetes
}

func (r *ControllerImportReconciler) buildImportRequest(clusters []v1alpha1.LBCluster, vips []v1alpha1.VirtualIP, allNodes []string) (*pb.ImportSnapshotRequest, error) {
	source := r.source()
	targetName := r.targetName()
	req := &pb.ImportSnapshotRequest{
		Source: source,
		Target: &pb.DeploymentTarget{
			Name:   targetName,
			Type:   targetTypeToProto(r.targetType()),
			Region: r.TargetRegion,
			Owner:  source,
		},
		Prune: true,
	}

	sortedClusters := append([]v1alpha1.LBCluster(nil), clusters...)
	sort.Slice(sortedClusters, func(i, j int) bool { return sortedClusters[i].Name < sortedClusters[j].Name })
	for i := range sortedClusters {
		cluster := &sortedClusters[i]
		targetRef := cluster.Spec.TargetRef
		if targetRef == "" {
			targetRef = targetName
		}
		req.Clusters = append(req.Clusters, &pb.LBClusterConfig{
			Name:              cluster.Name,
			TargetRef:         targetRef,
			Nodes:             append([]string(nil), cluster.Spec.Nodes...),
			AllowedNamespaces: append([]string(nil), cluster.Spec.AllowedNamespaces...),
			VipRanges:         append([]string(nil), cluster.Spec.VIPRanges...),
			Active:            cluster.Status.Active,
			Owner:             source,
		})
	}

	hasDefaultCluster := false
	claimedNodes := make(map[string]struct{})
	for _, cluster := range req.Clusters {
		if cluster.Name == v1alpha1.DefaultLBClusterName {
			hasDefaultCluster = true
		}
		for _, node := range cluster.Nodes {
			claimedNodes[node] = struct{}{}
		}
	}
	if !hasDefaultCluster {
		unclaimed := make([]string, 0)
		for _, node := range allNodes {
			if _, claimed := claimedNodes[node]; !claimed {
				unclaimed = append(unclaimed, node)
			}
		}
		sort.Strings(unclaimed)
		hasDefaultVIP := false
		for i := range vips {
			if lbcluster.EffectiveName(&vips[i]) == v1alpha1.DefaultLBClusterName {
				hasDefaultVIP = true
				break
			}
		}
		if len(unclaimed) > 0 || hasDefaultVIP {
			if len(unclaimed) == 0 {
				return nil, fmt.Errorf("cannot map default VirtualIPs: no unclaimed nodes for the default LBCluster")
			}
			req.Clusters = append(req.Clusters, &pb.LBClusterConfig{
				Name: v1alpha1.DefaultLBClusterName, TargetRef: targetName, Nodes: unclaimed, Owner: source,
			})
		}
	}
	sort.Slice(req.Clusters, func(i, j int) bool { return req.Clusters[i].Name < req.Clusters[j].Name })

	sortedVIPs := append([]v1alpha1.VirtualIP(nil), vips...)
	sort.Slice(sortedVIPs, func(i, j int) bool {
		if sortedVIPs[i].Namespace != sortedVIPs[j].Namespace {
			return sortedVIPs[i].Namespace < sortedVIPs[j].Namespace
		}
		return sortedVIPs[i].Name < sortedVIPs[j].Name
	})
	for i := range sortedVIPs {
		vip := &sortedVIPs[i]
		clusterRef := vip.Spec.ClusterRef
		if clusterRef == "" {
			clusterRef = v1alpha1.DefaultLBClusterName
		}
		req.Vips = append(req.Vips, virtualIPToProto(vip, clusterRef, source))
	}
	return req, nil
}

func targetTypeToProto(targetType store.TargetType) pb.DeploymentTargetType {
	switch targetType {
	case store.TargetTypeBareMetal:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL
	case store.TargetTypeVM:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM
	default:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES
	}
}

// ParseTargetType converts the Operator flag value to a storage target type.
func ParseTargetType(value string) (store.TargetType, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "kubernetes":
		return store.TargetTypeKubernetes, nil
	case "baremetal", "bare-metal", "bare_metal":
		return store.TargetTypeBareMetal, nil
	case "vm":
		return store.TargetTypeVM, nil
	default:
		return "", fmt.Errorf("unsupported controller target type %q (supported: kubernetes, baremetal, vm)", value)
	}
}

func virtualIPToProto(vip *v1alpha1.VirtualIP, clusterRef, owner string) *pb.VirtualIPConfig {
	out := &pb.VirtualIPConfig{
		Namespace:  vip.Namespace,
		Name:       vip.Name,
		ClusterRef: clusterRef,
		Owner:      owner,
		Address:    vip.Spec.Address,
		Port:       int32(vip.Spec.Port),
		Protocol:   string(vip.Spec.Protocol),
		EncapType:  string(vip.Spec.EncapType),
	}
	if len(vip.Annotations) > 0 {
		out.Annotations = make(map[string]string, len(vip.Annotations))
		for key, value := range vip.Annotations {
			out.Annotations[key] = value
		}
	}
	if vip.Spec.DSCP != nil {
		dscp := uint32(*vip.Spec.DSCP)
		out.Dscp = &dscp
	}
	for _, be := range vip.Spec.Backends {
		out.Backends = append(out.Backends, &pb.BackendConfig{
			Address:        be.Address,
			MonitorAddress: be.MonitorAddress,
			Weight:         int32(be.Weight),
		})
	}
	if hc := vip.Spec.HealthCheck; hc != nil {
		out.HealthCheck = &pb.HealthCheckConfig{
			Type:            string(hc.Type),
			IntervalSeconds: int32(hc.IntervalSeconds),
			TimeoutSeconds:  int32(hc.TimeoutSeconds),
			RiseCount:       int32(hc.RiseCount),
			FallCount:       int32(hc.FallCount),
		}
		if hc.HTTP != nil {
			out.HealthCheck.Http = &pb.HTTPHealthCheckConfig{
				Port:          int32(hc.HTTP.Port),
				Path:          hc.HTTP.Path,
				Method:        hc.HTTP.Method,
				Host:          hc.HTTP.Host,
				Headers:       hc.HTTP.Headers,
				ExpectedCodes: int32Slice(hc.HTTP.ExpectedCodes),
				SkipTlsVerify: hc.HTTP.SkipTLSVerify,
			}
		}
		if hc.TCP != nil {
			out.HealthCheck.Tcp = &pb.TCPHealthCheckConfig{
				Port:             int32(hc.TCP.Port),
				Send:             hc.TCP.Send,
				ExpectedResponse: hc.TCP.ExpectedResponse,
			}
		}
	}
	return out
}

func int32Slice(values []int) []int32 {
	out := make([]int32, 0, len(values))
	for _, value := range values {
		out = append(out, int32(value))
	}
	return out
}
