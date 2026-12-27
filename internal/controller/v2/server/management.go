package server

import (
	"context"
	"errors"
	"strings"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (s *Server) UpsertLBCluster(ctx context.Context, req *pb.UpsertLBClusterRequest) (*pb.UpsertLBClusterResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	cluster, err := clusterFromProto(req.GetCluster())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	if cluster.TargetRef == "" {
		return nil, invalidArgument("cluster.targetRef is required")
	}
	if err := s.authorizeTarget(identity, cluster.TargetRef); err != nil {
		return nil, err
	}
	if existingCluster, err := s.store.GetCluster(ctx, cluster.Name); err == nil {
		if err := s.authorizeTarget(identity, existingCluster.TargetRef); err != nil {
			return nil, err
		}
		if existingCluster.TargetRef != cluster.TargetRef {
			return nil, invalidArgument("cluster.targetRef is immutable: cannot reassign LBCluster from %q to %q", existingCluster.TargetRef, cluster.TargetRef)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, mapStoreError(err)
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
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetName() == "" {
		return nil, invalidArgument("name is required")
	}
	if cluster, err := s.store.GetCluster(ctx, req.GetName()); err == nil {
		if err := s.authorizeTarget(identity, cluster.TargetRef); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, mapStoreError(err)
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
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	clusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	resp := &pb.ListLBClustersResponse{Clusters: make([]*pb.LBClusterConfig, 0, len(clusters))}
	for _, cluster := range clusters {
		if !s.targetAllowed(identity, cluster.TargetRef) {
			continue
		}
		resp.Clusters = append(resp.Clusters, clusterToProto(cluster))
	}
	return resp, nil
}

func (s *Server) UpsertVirtualIP(ctx context.Context, req *pb.UpsertVirtualIPRequest) (*pb.UpsertVirtualIPResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	vip, err := vipFromProto(req.GetVip())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	result, err := s.upsertVirtualIPOwned(ctx, identity, vip, nil, "")
	if err != nil {
		return nil, err
	}
	return &pb.UpsertVirtualIPResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) DeleteVirtualIP(ctx context.Context, req *pb.DeleteVirtualIPRequest) (*pb.DeleteVirtualIPResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetNamespace() == "" || req.GetName() == "" {
		return nil, invalidArgument("namespace and name are required")
	}
	result, err := s.deleteVirtualIPOwned(ctx, identity, req.GetNamespace(), req.GetName(), req.GetOwner(), nil, "")
	if err != nil {
		return nil, err
	}
	return &pb.DeleteVirtualIPResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

// upsertVirtualIPOwned validates placement, ownership and immutable placement
// fields before committing a VirtualIP. Owner defaults to "management" for the
// gRPC management API; REST callers pass the owner derived from mTLS identity.
func (s *Server) upsertVirtualIPOwned(ctx context.Context, identity string, vip store.VirtualIP, expectedRevision *int64, idempotencyKey string) (store.CommitResult, error) {
	if vip.Owner == "" {
		vip.Owner = "management"
	}
	if vip.Annotations != nil {
		vip.Annotations = cloneStringMap(vip.Annotations)
	}
	maxAttempts := 1
	if expectedRevision == nil {
		maxAttempts = 8
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		existing, err := s.store.GetVIP(ctx, vip.Namespace, vip.Name)
		if err == nil {
			if existing.Owner != "" && existing.Owner != vip.Owner {
				return store.CommitResult{}, status.Errorf(codes.PermissionDenied, "VirtualIP %s/%s is owned by %q, not %q",
					vip.Namespace, vip.Name, existing.Owner, vip.Owner)
			}
			if store.EffectiveClusterRef(existing.ClusterRef) != store.EffectiveClusterRef(vip.ClusterRef) {
				return store.CommitResult{}, status.Errorf(codes.InvalidArgument, "vip.clusterRef is immutable: cannot reassign VirtualIP from %q to %q",
					store.EffectiveClusterRef(existing.ClusterRef), store.EffectiveClusterRef(vip.ClusterRef))
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return store.CommitResult{}, mapStoreError(err)
		}
		clusters, err := s.store.ListClusters(ctx)
		if err != nil {
			return store.CommitResult{}, mapStoreError(err)
		}
		for _, cluster := range clusters {
			if cluster.Name == store.EffectiveClusterRef(vip.ClusterRef) {
				if err := s.authorizeTarget(identity, cluster.TargetRef); err != nil {
					return store.CommitResult{}, err
				}
				break
			}
		}
		vips, err := s.store.ListVIPs(ctx)
		if err != nil {
			return store.CommitResult{}, mapStoreError(err)
		}
		clusterModels := make([]v1alpha1.LBCluster, 0, len(clusters))
		for _, cluster := range clusters {
			clusterModels = append(clusterModels, storeClusterToV1Alpha1(cluster))
		}
		vipModels := make([]v1alpha1.VirtualIP, 0, len(vips))
		for _, item := range vips {
			vipModels = append(vipModels, storeVIPToV1Alpha1(item))
		}
		vipModel := storeVIPToV1Alpha1(vip)
		placement := lbcluster.EvaluatePlacement(&vipModel, clusterModels, vipModels, false)
		if !placement.Valid {
			return store.CommitResult{}, status.Errorf(codes.InvalidArgument, "%s: %s", placement.Reason, placement.Message)
		}
		expected := expectedRevision
		if expected == nil {
			revision, err := s.store.GetRevision(ctx)
			if err != nil {
				return store.CommitResult{}, mapStoreError(err)
			}
			expected = &revision
		}
		result, err := s.store.Commit(ctx, store.ChangeSet{
			VIPsPut:          []store.VirtualIP{vip},
			ExpectedRevision: expected,
			IdempotencyKey:   idempotencyKey,
		})
		if err != nil {
			if expectedRevision == nil && isRevisionConflict(err) {
				continue
			}
			return store.CommitResult{}, mapStoreError(err)
		}
		return result, nil
	}
	return store.CommitResult{}, status.Error(codes.FailedPrecondition, "conflict: concurrent VirtualIP update")
}

// deleteVirtualIPOwned rejects cross-owner deletion before committing.
func (s *Server) deleteVirtualIPOwned(ctx context.Context, identity, namespace, name, owner string, expectedRevision *int64, idempotencyKey string) (store.CommitResult, error) {
	if owner == "" {
		owner = "management"
	}
	maxAttempts := 1
	if expectedRevision == nil {
		maxAttempts = 8
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		existing, err := s.store.GetVIP(ctx, namespace, name)
		if err == nil {
			if existing.Owner != "" && existing.Owner != owner {
				return store.CommitResult{}, status.Errorf(codes.PermissionDenied, "VirtualIP %s/%s is owned by %q, not %q",
					namespace, name, existing.Owner, owner)
			}
			if cluster, clusterErr := s.store.GetCluster(ctx, store.EffectiveClusterRef(existing.ClusterRef)); clusterErr == nil {
				if err := s.authorizeTarget(identity, cluster.TargetRef); err != nil {
					return store.CommitResult{}, err
				}
			} else if !errors.Is(clusterErr, store.ErrNotFound) {
				return store.CommitResult{}, mapStoreError(clusterErr)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return store.CommitResult{}, mapStoreError(err)
		}
		expected := expectedRevision
		if expected == nil {
			revision, err := s.store.GetRevision(ctx)
			if err != nil {
				return store.CommitResult{}, mapStoreError(err)
			}
			expected = &revision
		}
		result, err := s.store.Commit(ctx, store.ChangeSet{
			VIPsDelete:       []store.VIPKey{{Namespace: namespace, Name: name}},
			ExpectedRevision: expected,
			IdempotencyKey:   idempotencyKey,
		})
		if err != nil {
			if expectedRevision == nil && isRevisionConflict(err) {
				continue
			}
			return store.CommitResult{}, mapStoreError(err)
		}
		return result, nil
	}
	return store.CommitResult{}, status.Error(codes.FailedPrecondition, "conflict: concurrent VirtualIP deletion")
}

// isRevisionConflict reports whether err is a compare-and-swap revision
// conflict (as opposed to an idempotency-key reuse conflict).
func isRevisionConflict(err error) bool {
	return errors.Is(err, store.ErrConflict) && strings.Contains(err.Error(), "expected revision")
}

func (s *Server) validateImportedSnapshotPlacement(ctx context.Context, source string, target store.DeploymentTarget, clusters []store.LBCluster, vips []store.VirtualIP, prune bool) error {
	existingClusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return mapStoreError(err)
	}
	existingVIPs, err := s.store.ListVIPs(ctx)
	if err != nil {
		return mapStoreError(err)
	}
	incomingClusters := make(map[string]struct{}, len(clusters))
	for _, cluster := range clusters {
		incomingClusters[cluster.Name] = struct{}{}
	}
	combinedClusters := make([]v1alpha1.LBCluster, 0, len(existingClusters)+len(clusters))
	for _, cluster := range existingClusters {
		if _, replaced := incomingClusters[cluster.Name]; replaced {
			continue
		}
		combinedClusters = append(combinedClusters, storeClusterToV1Alpha1(cluster))
	}
	for _, cluster := range clusters {
		combinedClusters = append(combinedClusters, storeClusterToV1Alpha1(cluster))
	}
	overlaps := lbcluster.OverlappingClusters(combinedClusters)
	for _, cluster := range clusters {
		if reason := overlaps[cluster.Name]; reason != "" {
			return status.Errorf(codes.InvalidArgument, "%s: %s", lbcluster.ReasonNodeOverlap, reason)
		}
	}

	targetClusterNames := make(map[string]struct{}, len(clusters))
	for _, cluster := range clusters {
		targetClusterNames[cluster.Name] = struct{}{}
	}
	if prune {
		for _, existing := range existingClusters {
			if existing.Owner == source && existing.TargetRef == target.Name {
				targetClusterNames[existing.Name] = struct{}{}
			}
		}
	}
	desiredKeys := make(map[store.VIPKey]struct{}, len(vips))
	for _, vip := range vips {
		desiredKeys[store.VIPKey{Namespace: vip.Namespace, Name: vip.Name}] = struct{}{}
	}
	vipModels := make([]v1alpha1.VirtualIP, 0, len(existingVIPs)+len(vips))
	for _, existing := range existingVIPs {
		key := store.VIPKey{Namespace: existing.Namespace, Name: existing.Name}
		if _, replaced := desiredKeys[key]; replaced {
			continue
		}
		if prune && existing.Owner == source {
			if _, pruned := targetClusterNames[store.EffectiveClusterRef(existing.ClusterRef)]; pruned {
				continue
			}
		}
		vipModels = append(vipModels, storeVIPToV1Alpha1(existing))
	}
	for _, vip := range vips {
		vipModels = append(vipModels, storeVIPToV1Alpha1(vip))
	}
	for _, vip := range vips {
		model := storeVIPToV1Alpha1(vip)
		placement := lbcluster.EvaluatePlacement(&model, combinedClusters, vipModels, false)
		if !placement.Valid {
			return status.Errorf(codes.InvalidArgument, "%s: %s", placement.Reason, placement.Message)
		}
	}
	return nil
}

func (s *Server) ListVirtualIPs(ctx context.Context, req *pb.ListVirtualIPsRequest) (*pb.ListVirtualIPsResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	vips, err := s.store.ListVIPs(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	clusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	clusterTargets := make(map[string]string, len(clusters))
	for _, cluster := range clusters {
		clusterTargets[cluster.Name] = cluster.TargetRef
	}
	resp := &pb.ListVirtualIPsResponse{Vips: make([]*pb.VirtualIPConfig, 0, len(vips))}
	for _, vip := range vips {
		clusterRef := store.EffectiveClusterRef(vip.ClusterRef)
		if req.GetClusterRef() != "" && clusterRef != req.GetClusterRef() {
			continue
		}
		if s.targetPolicyEnabled {
			targetRef, ok := clusterTargets[clusterRef]
			if !ok || !s.targetAllowed(identity, targetRef) {
				continue
			}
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
	spec := store.CloneVirtualIPSpec(vip.Spec)
	if spec.ClusterRef == "" {
		spec.ClusterRef = store.EffectiveClusterRef(vip.ClusterRef)
	}
	return v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: vip.Namespace, Name: vip.Name, Annotations: cloneStringMap(vip.Annotations)},
		Spec:       spec,
	}
}
