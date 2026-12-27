package server

import (
	"context"
	"errors"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RevokeAgentRegistration retires an Agent credential. The registration is
// kept as a tombstone so the same mTLS identity cannot enroll again.
func (s *Server) RevokeAgentRegistration(ctx context.Context, req *pb.RevokeAgentRegistrationRequest) (*pb.RevokeAgentRegistrationResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetAgentUuid() == "" {
		return nil, invalidArgument("agentUuid is required")
	}
	agent, err := s.store.GetAgent(ctx, req.GetAgentUuid())
	if err != nil {
		return nil, mapStoreError(err)
	}
	if err := s.authorizeTarget(identity, agent.TargetRef); err != nil {
		return nil, err
	}
	revision, err := s.store.GetRevision(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if agent.Revoked {
		return &pb.RevokeAgentRegistrationResponse{Revision: revision, Changed: false}, nil
	}
	now := time.Now().UTC()
	agent.Revoked = true
	agent.RevokedAt = &now
	agent.RevocationReason = req.GetReason()
	result, err := store.UpsertAgent(ctx, s.store, *agent)
	if err != nil {
		return nil, mapStoreError(err)
	}
	s.logger.Info("agent registration revoked", "agent_uuid", agent.AgentUUID, "identity", agent.AuthIdentity, "target", agent.TargetRef, "reason", req.GetReason())
	return &pb.RevokeAgentRegistrationResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

// ReconcileRestore validates restored configuration and registrations, removes
// invalid non-revoked Agent registrations, and advances the revision past any
// running Agent's applied revision with a forced full snapshot.
func (s *Server) ReconcileRestore(ctx context.Context, req *pb.ReconcileRestoreRequest) (*pb.ReconcileRestoreResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireGlobalTargetAccess(identity); err != nil {
		return nil, err
	}
	previousRevision, err := s.store.GetRevision(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	targets, err := s.store.ListTargets(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	clusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	vips, err := s.store.ListVIPs(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}

	targetByName := make(map[string]store.DeploymentTarget, len(targets))
	for _, target := range targets {
		targetByName[target.Name] = target
	}
	clusterByName := make(map[string]store.LBCluster, len(clusters))
	clusterModels := make([]v1alpha1.LBCluster, 0, len(clusters))
	for _, cluster := range clusters {
		if _, ok := targetByName[cluster.TargetRef]; !ok {
			return nil, status.Errorf(codes.FailedPrecondition, "restored LBCluster %q references missing deployment target %q", cluster.Name, cluster.TargetRef)
		}
		model := storeClusterToV1Alpha1(cluster)
		if err := lbcluster.ValidateSpec(&model.Spec); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "restored LBCluster %q is invalid: %v", cluster.Name, err)
		}
		clusterByName[cluster.Name] = cluster
		clusterModels = append(clusterModels, model)
	}
	if overlaps := lbcluster.OverlappingClusters(clusterModels); len(overlaps) > 0 {
		for name, reason := range overlaps {
			return nil, status.Errorf(codes.FailedPrecondition, "restored LBCluster %q has node overlap: %s", name, reason)
		}
	}
	vipModels := make([]v1alpha1.VirtualIP, 0, len(vips))
	for _, vip := range vips {
		vipModels = append(vipModels, storeVIPToV1Alpha1(vip))
	}
	for i := range vipModels {
		vip := &vipModels[i]
		placement := lbcluster.EvaluatePlacement(vip, clusterModels, vipModels, false)
		if !placement.Valid {
			return nil, status.Errorf(codes.FailedPrecondition, "restored VirtualIP %s/%s is invalid: %s: %s", vip.Namespace, vip.Name, placement.Reason, placement.Message)
		}
	}

	agentsDelete := make([]string, 0)
	maxObserved := previousRevision
	if req.GetMinimumRevision() > maxObserved {
		maxObserved = req.GetMinimumRevision()
	}
	for _, agent := range agents {
		if report, err := s.store.GetAgentReport(ctx, agent.AgentUUID); err == nil {
			if report.Revision > maxObserved {
				maxObserved = report.Revision
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, mapStoreError(err)
		}
		if agent.Revoked {
			continue
		}
		valid := true
		cluster, ok := clusterByName[agent.ClusterRef]
		if !ok || cluster.TargetRef != agent.TargetRef || !containsString(cluster.Nodes, agent.NodeName) {
			valid = false
		}
		if !valid {
			agentsDelete = append(agentsDelete, agent.AgentUUID)
		}
	}
	newRevision := maxObserved + 1
	result, err := s.store.Commit(ctx, store.ChangeSet{
		ForceSnapshot:   true,
		MinimumRevision: newRevision,
		AgentsDelete:    agentsDelete,
	})
	if err != nil {
		return nil, mapStoreError(err)
	}
	remainingAgents := len(agents) - len(agentsDelete)
	s.logger.Info("restore reconciled",
		"previous_revision", previousRevision,
		"new_revision", result.Revision,
		"max_observed_revision", maxObserved,
		"agents_removed", len(agentsDelete),
		"force_snapshot", true,
	)
	return &pb.ReconcileRestoreResponse{
		PreviousRevision:    previousRevision,
		NewRevision:         result.Revision,
		MaxObservedRevision: maxObserved,
		Targets:             int32(len(targets)),
		Clusters:            int32(len(clusters)),
		Vips:                int32(len(vips)),
		Agents:              int32(remainingAgents),
		AgentsRemoved:       int32(len(agentsDelete)),
		ForceSnapshot:       true,
	}, nil
}
