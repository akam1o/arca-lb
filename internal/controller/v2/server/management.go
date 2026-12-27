package server

import (
	"context"
	"errors"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (s *Server) UpsertLBCluster(ctx context.Context, req *pb.UpsertLBClusterRequest) (*pb.UpsertLBClusterResponse, error) {
	if _, err := s.requireManagement(ctx); err != nil {
		return nil, err
	}
	cluster, err := clusterFromProto(req.GetCluster())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	if cluster.TargetRef == "" {
		return nil, invalidArgument("cluster.targetRef is required")
	}
	if _, err := s.store.GetTarget(ctx, cluster.TargetRef); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, invalidArgument("deployment target %q does not exist", cluster.TargetRef)
		}
		return nil, mapStoreError(err)
	}
	if cluster.Owner == "" {
		cluster.Owner = "management"
	}
	existing, err := s.store.ListClusters(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	combined := make([]v1alpha1.LBCluster, 0, len(existing)+1)
	for _, item := range existing {
		if item.Name == cluster.Name {
			continue
		}
		combined = append(combined, storeClusterToV1Alpha1(item))
	}
	combined = append(combined, storeClusterToV1Alpha1(cluster))
	if reason := lbcluster.OverlappingClusters(combined)[cluster.Name]; reason != "" {
		return nil, status.Errorf(codes.InvalidArgument, "%s: %s", lbcluster.ReasonNodeOverlap, reason)
	}
	result, err := store.UpsertCluster(ctx, s.store, cluster)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.UpsertLBClusterResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) DeleteLBCluster(ctx context.Context, req *pb.DeleteLBClusterRequest) (*pb.DeleteLBClusterResponse, error) {
	if _, err := s.requireManagement(ctx); err != nil {
		return nil, err
	}
	if req.GetName() == "" {
		return nil, invalidArgument("name is required")
	}
	vips, err := s.store.ListVIPs(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	for _, vip := range vips {
		if store.EffectiveClusterRef(vip.ClusterRef) == req.GetName() {
			return nil, status.Errorf(codes.FailedPrecondition, "LBCluster %q is in use by VirtualIP %s/%s", req.GetName(), vip.Namespace, vip.Name)
		}
	}
	result, err := s.store.Commit(ctx, store.ChangeSet{ClustersDelete: []string{req.GetName()}})
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.DeleteLBClusterResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) ListLBClusters(ctx context.Context, _ *pb.ListLBClustersRequest) (*pb.ListLBClustersResponse, error) {
	if _, err := s.requireManagement(ctx); err != nil {
		return nil, err
	}
	clusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	resp := &pb.ListLBClustersResponse{Clusters: make([]*pb.LBClusterConfig, 0, len(clusters))}
	for _, cluster := range clusters {
		resp.Clusters = append(resp.Clusters, clusterToProto(cluster))
	}
	return resp, nil
}

func (s *Server) UpsertVirtualIP(ctx context.Context, req *pb.UpsertVirtualIPRequest) (*pb.UpsertVirtualIPResponse, error) {
	if _, err := s.requireManagement(ctx); err != nil {
		return nil, err
	}
	vip, err := vipFromProto(req.GetVip())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	if vip.Owner == "" {
		vip.Owner = "management"
	}
	clusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	vips, err := s.store.ListVIPs(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	for _, existing := range vips {
		if existing.Namespace == vip.Namespace && existing.Name == vip.Name &&
			store.EffectiveClusterRef(existing.ClusterRef) != store.EffectiveClusterRef(vip.ClusterRef) {
			return nil, status.Errorf(codes.InvalidArgument, "vip.clusterRef is immutable: cannot reassign VirtualIP from %q to %q",
				store.EffectiveClusterRef(existing.ClusterRef), store.EffectiveClusterRef(vip.ClusterRef))
		}
	}
	clusterModels := make([]v1alpha1.LBCluster, 0, len(clusters))
	for _, cluster := range clusters {
		clusterModels = append(clusterModels, storeClusterToV1Alpha1(cluster))
	}
	vipModels := make([]v1alpha1.VirtualIP, 0, len(vips))
	for _, existing := range vips {
		vipModels = append(vipModels, storeVIPToV1Alpha1(existing))
	}
	vipModel := storeVIPToV1Alpha1(vip)
	placement := lbcluster.EvaluatePlacement(&vipModel, clusterModels, vipModels, false)
	if !placement.Valid {
		return nil, status.Errorf(codes.InvalidArgument, "%s: %s", placement.Reason, placement.Message)
	}
	result, err := store.UpsertVIP(ctx, s.store, vip)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.UpsertVirtualIPResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) DeleteVirtualIP(ctx context.Context, req *pb.DeleteVirtualIPRequest) (*pb.DeleteVirtualIPResponse, error) {
	if _, err := s.requireManagement(ctx); err != nil {
		return nil, err
	}
	if req.GetNamespace() == "" || req.GetName() == "" {
		return nil, invalidArgument("namespace and name are required")
	}
	result, err := s.store.Commit(ctx, store.ChangeSet{VIPsDelete: []store.VIPKey{{Namespace: req.GetNamespace(), Name: req.GetName()}}})
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.DeleteVirtualIPResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) ListVirtualIPs(ctx context.Context, req *pb.ListVirtualIPsRequest) (*pb.ListVirtualIPsResponse, error) {
	if _, err := s.requireManagement(ctx); err != nil {
		return nil, err
	}
	vips, err := s.store.ListVIPs(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	resp := &pb.ListVirtualIPsResponse{Vips: make([]*pb.VirtualIPConfig, 0, len(vips))}
	for _, vip := range vips {
		if req.GetClusterRef() != "" && store.EffectiveClusterRef(vip.ClusterRef) != req.GetClusterRef() {
			continue
		}
		resp.Vips = append(resp.Vips, vipToProto(vip))
	}
	return resp, nil
}

func storeClusterToV1Alpha1(cluster store.LBCluster) v1alpha1.LBCluster {
	return v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name},
		Spec: v1alpha1.LBClusterSpec{
			TargetRef:         cluster.TargetRef,
			Nodes:             append([]string(nil), cluster.Nodes...),
			AllowedNamespaces: append([]string(nil), cluster.AllowedNamespaces...),
			VIPRanges:         append([]string(nil), cluster.VIPRanges...),
		},
		Status: v1alpha1.LBClusterStatus{Active: cluster.Active},
	}
}

func storeVIPToV1Alpha1(vip store.VirtualIP) v1alpha1.VirtualIP {
	return v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: vip.Namespace, Name: vip.Name},
		Spec:       store.CloneVirtualIPSpec(vip.Spec),
	}
}
