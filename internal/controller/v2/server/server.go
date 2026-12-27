// Package server implements the v0.16 Controller mTLS gRPC services:
// ManagementService for Operator import/admin operations and AgentService for
// enrollment, configuration snapshots, ACK/NACK results and heartbeats.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/v2/config"
	controllermetrics "github.com/akam1o/arca-lb/internal/controller/v2/metrics"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// Server hosts the Controller gRPC services.
type Server struct {
	pb.UnimplementedManagementServiceServer
	pb.UnimplementedAgentServiceServer

	cfg                  *config.Config
	store                store.Store
	metrics              *controllermetrics.Metrics
	logger               *slog.Logger
	grpcServer           *grpc.Server
	listener             net.Listener
	managementIdentities map[string]struct{}
	targetPolicies       map[string]map[string]struct{}
	targetPolicyEnabled  bool
	statusFreshness      time.Duration
	shutdownCh           chan struct{}
	shutdownOnce         sync.Once
}

// New creates a Controller gRPC server with mutual TLS.
func New(cfg *config.Config, st store.Store, logger *slog.Logger) (*Server, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	if st == nil {
		return nil, fmt.Errorf("store is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	tlsConfig, err := loadServerTLSConfig(cfg.GRPC)
	if err != nil {
		return nil, err
	}
	identities := make(map[string]struct{}, len(cfg.GRPC.ManagementIdentities))
	for _, identity := range cfg.GRPC.ManagementIdentities {
		if strings.TrimSpace(identity) != "" {
			identities[identity] = struct{}{}
		}
	}
	freshness := cfg.StatusFreshness
	if freshness <= 0 {
		freshness = 30 * time.Second
	}
	targetPolicies := make(map[string]map[string]struct{}, len(cfg.Authorization.TargetPolicies))
	for _, policy := range cfg.Authorization.TargetPolicies {
		identity := strings.TrimSpace(policy.Identity)
		if identity == "" {
			continue
		}
		allowed := make(map[string]struct{}, len(policy.Targets))
		for _, target := range policy.Targets {
			if target = strings.TrimSpace(target); target != "" {
				allowed[target] = struct{}{}
			}
		}
		if len(allowed) > 0 {
			targetPolicies[identity] = allowed
		}
	}
	controllerMetrics := controllermetrics.New()
	s := &Server{
		cfg:                  cfg,
		store:                controllerMetrics.WrapStore(st),
		metrics:              controllerMetrics,
		logger:               logger.With("component", "controller-v2"),
		managementIdentities: identities,
		targetPolicies:       targetPolicies,
		targetPolicyEnabled:  len(targetPolicies) > 0,
		statusFreshness:      freshness,
		shutdownCh:           make(chan struct{}),
	}
	s.grpcServer = grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConfig)))
	pb.RegisterManagementServiceServer(s.grpcServer, s)
	pb.RegisterAgentServiceServer(s.grpcServer, s)
	return s, nil
}

func loadServerTLSConfig(cfg config.GRPCConfig) (*tls.Config, error) {
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.ClientCAFile == "" {
		return nil, fmt.Errorf("grpc certFile, keyFile and clientCAFile are required")
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load server certificate: %w", err)
	}
	caData, err := os.ReadFile(cfg.ClientCAFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read client CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return nil, fmt.Errorf("failed to parse client CA file")
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// Start listens on the configured address and serves gRPC.
func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.cfg.GRPC.ListenAddress)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", s.cfg.GRPC.ListenAddress, err)
	}
	s.listener = listener
	return s.Serve(listener)
}

// Serve serves gRPC on an existing listener.
func (s *Server) Serve(listener net.Listener) error {
	s.listener = listener
	err := s.grpcServer.Serve(listener)
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}

// Stop gracefully stops the gRPC server.
func (s *Server) Stop(ctx context.Context) error {
	if s.grpcServer == nil {
		return nil
	}
	// Agent streams are long-lived; ask them to finish before GracefulStop so
	// planned Controller shutdowns complete promptly instead of waiting for the
	// shutdown deadline.
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
	done := make(chan struct{})
	go func() {
		s.grpcServer.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.grpcServer.Stop()
		<-done
		return ctx.Err()
	}
}

// GRPCServer exposes the underlying gRPC server for in-process tests.
func (s *Server) GRPCServer() *grpc.Server { return s.grpcServer }

// MetricsHandler exposes the Controller Prometheus handler for the metrics
// listener and in-process tests.
func (s *Server) MetricsHandler() http.Handler {
	if s == nil || s.metrics == nil {
		return http.NotFoundHandler()
	}
	return s.metrics.Handler()
}

// --- ManagementService ---

func (s *Server) UpsertDeploymentTarget(ctx context.Context, req *pb.UpsertDeploymentTargetRequest) (*pb.UpsertDeploymentTargetResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	target, err := targetFromProto(req.GetTarget())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	if err := s.authorizeTarget(identity, target.Name); err != nil {
		return nil, err
	}
	result, err := store.UpsertTarget(ctx, s.store, target)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.UpsertDeploymentTargetResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) UpsertAgentRegistration(ctx context.Context, req *pb.UpsertAgentRegistrationRequest) (*pb.UpsertAgentRegistrationResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	agent, err := agentFromProto(req.GetAgent())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	if err := s.authorizeTarget(identity, agent.TargetRef); err != nil {
		return nil, err
	}
	if existing, err := s.store.GetAgent(ctx, agent.AgentUUID); err == nil {
		if err := s.authorizeTarget(identity, existing.TargetRef); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, mapStoreError(err)
	}
	if err := s.validateRegistrationPlacement(ctx, &agent); err != nil {
		return nil, err
	}
	result, err := store.UpsertAgent(ctx, s.store, agent)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.UpsertAgentRegistrationResponse{Agent: agentToProto(agent), Revision: result.Revision, Changed: result.Changed}, nil
}

func (s *Server) ImportSnapshot(ctx context.Context, req *pb.ImportSnapshotRequest) (*pb.ImportSnapshotResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetSource() == "" {
		return nil, invalidArgument("source is required")
	}
	target, err := targetFromProto(req.GetTarget())
	if err != nil {
		return nil, invalidArgument("%v", err)
	}
	if err := s.authorizeTarget(identity, target.Name); err != nil {
		return nil, err
	}
	clusters := make([]store.LBCluster, 0, len(req.GetClusters()))
	clusterNames := make(map[string]struct{}, len(req.GetClusters()))
	for _, raw := range req.GetClusters() {
		cluster, err := clusterFromProto(raw)
		if err != nil {
			return nil, invalidArgument("%v", err)
		}
		if cluster.TargetRef == "" {
			cluster.TargetRef = target.Name
		}
		if err := s.authorizeTarget(identity, cluster.TargetRef); err != nil {
			return nil, err
		}
		if cluster.TargetRef != target.Name {
			if _, err := s.store.GetTarget(ctx, cluster.TargetRef); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil, invalidArgument("cluster %q references unknown target %q", cluster.Name, cluster.TargetRef)
				}
				return nil, mapStoreError(err)
			}
		}
		if _, dup := clusterNames[cluster.Name]; dup {
			return nil, invalidArgument("cluster %q is duplicated", cluster.Name)
		}
		clusterNames[cluster.Name] = struct{}{}
		clusters = append(clusters, cluster)
	}
	vips := make([]store.VirtualIP, 0, len(req.GetVips()))
	seenVIPs := make(map[store.VIPKey]struct{}, len(req.GetVips()))
	for _, raw := range req.GetVips() {
		vip, err := vipFromProto(raw)
		if err != nil {
			return nil, invalidArgument("%v", err)
		}
		if _, ok := clusterNames[vip.ClusterRef]; !ok {
			return nil, invalidArgument("VirtualIP %s/%s references unknown cluster %q", vip.Namespace, vip.Name, vip.ClusterRef)
		}
		key := store.VIPKey{Namespace: vip.Namespace, Name: vip.Name}
		if _, dup := seenVIPs[key]; dup {
			return nil, invalidArgument("VirtualIP %s/%s is duplicated", vip.Namespace, vip.Name)
		}
		seenVIPs[key] = struct{}{}
		vips = append(vips, vip)
	}
	if err := s.validateImportedSnapshotPlacement(ctx, req.GetSource(), target, clusters, vips, req.GetPrune()); err != nil {
		return nil, err
	}
	result, err := store.ImportSnapshot(ctx, s.store, req.GetSource(), target, clusters, vips, req.GetPrune())
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.ImportSnapshotResponse{
		Revision: result.Revision,
		Changed:  result.Changed,
		Clusters: int32(result.Clusters),
		Vips:     int32(result.VIPs),
	}, nil
}

func (s *Server) GetAgentReport(ctx context.Context, req *pb.GetAgentReportRequest) (*pb.GetAgentReportResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetAgentUuid() == "" {
		return nil, invalidArgument("agentUuid is required")
	}
	if s.targetPolicyEnabled {
		agent, agentErr := s.store.GetAgent(ctx, req.GetAgentUuid())
		if agentErr == nil {
			if err := s.authorizeTarget(identity, agent.TargetRef); err != nil {
				return nil, err
			}
		} else if !errors.Is(agentErr, store.ErrNotFound) {
			return nil, mapStoreError(agentErr)
		}
	}
	report, err := s.store.GetAgentReport(ctx, req.GetAgentUuid())
	if errors.Is(err, store.ErrNotFound) {
		return &pb.GetAgentReportResponse{Found: false}, nil
	}
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.GetAgentReportResponse{Report: s.reportToProto(*report), Found: true}, nil
}

func (s *Server) GetSnapshot(ctx context.Context, req *pb.GetSnapshotRequest) (*pb.GetSnapshotResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	clusterRef := store.EffectiveClusterRef(req.GetClusterRef())
	if req.GetClusterRef() == "" {
		return nil, invalidArgument("clusterRef is required")
	}
	if cluster, err := s.store.GetCluster(ctx, clusterRef); err == nil {
		if err := s.authorizeTarget(identity, cluster.TargetRef); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, mapStoreError(err)
	}
	data, err := loadClusterSnapshot(ctx, s.store, clusterRef)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return &pb.GetSnapshotResponse{Snapshot: snapshotDataToProto(data, "", "")}, nil
}

func (s *Server) ListAgentRegistrations(ctx context.Context, _ *pb.ListAgentRegistrationsRequest) (*pb.ListAgentRegistrationsResponse, error) {
	identity, err := s.requireManagement(ctx)
	if err != nil {
		return nil, err
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	resp := &pb.ListAgentRegistrationsResponse{Agents: make([]*pb.AgentRegistration, 0, len(agents))}
	for _, agent := range agents {
		if !s.targetAllowed(identity, agent.TargetRef) {
			continue
		}
		resp.Agents = append(resp.Agents, agentToProto(agent))
	}
	return resp, nil
}

func stringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// --- AgentService ---

func (s *Server) Enroll(ctx context.Context, req *pb.EnrollAgentRequest) (*pb.EnrollAgentResponse, error) {
	identity, err := requirePeer(ctx)
	if err != nil {
		return nil, err
	}
	fingerprint, err := peerFingerprint(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetTargetRef() == "" || req.GetNodeName() == "" {
		return nil, invalidArgument("targetRef and nodeName are required")
	}
	if req.GetAgentUuid() != "" {
		if _, err := uuid.Parse(req.GetAgentUuid()); err != nil {
			return nil, invalidArgument("agentUuid must be a valid UUID: %v", err)
		}
	}
	candidate := store.AgentRegistration{
		AgentUUID:       req.GetAgentUuid(),
		TargetRef:       req.GetTargetRef(),
		ClusterRef:      req.GetClusterRef(),
		NodeName:        req.GetNodeName(),
		AuthIdentity:    identity,
		Version:         req.GetVersion(),
		Capabilities:    append([]string(nil), req.GetCapabilities()...),
		CertFingerprint: fingerprint,
	}
	if err := s.resolveRegistrationClusterRef(ctx, &candidate); err != nil {
		return nil, err
	}
	if err := s.validateRegistrationPlacement(ctx, &candidate); err != nil {
		return nil, err
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	var identityAgent *store.AgentRegistration
	for i := range agents {
		existing := &agents[i]
		if existing.AuthIdentity != identity {
			continue
		}
		if identityAgent != nil {
			return nil, permissionDenied("mTLS identity has multiple Agent registrations; ask an administrator to clean them up")
		}
		identityAgent = existing
	}
	agentUUID := candidate.AgentUUID
	rotated := false
	if identityAgent != nil {
		if identityAgent.Revoked {
			return nil, permissionDenied("agent registration for identity %q is revoked", identity)
		}
		if containsString(identityAgent.RevokedFingerprints, fingerprint) {
			return nil, permissionDenied("certificate for identity %q is revoked", identity)
		}
		if identityAgent.TargetRef != candidate.TargetRef || identityAgent.ClusterRef != candidate.ClusterRef || identityAgent.NodeName != candidate.NodeName {
			return nil, permissionDenied("mTLS identity is already registered with a different placement")
		}
		if agentUUID != "" && agentUUID != identityAgent.AgentUUID {
			return nil, permissionDenied("mTLS identity is already registered as agent %s", identityAgent.AgentUUID)
		}
		agentUUID = identityAgent.AgentUUID
		candidate.AgentUUID = agentUUID
		candidate.RevokedFingerprints = append([]string(nil), identityAgent.RevokedFingerprints...)
		if identityAgent.CertFingerprint != "" && identityAgent.CertFingerprint != fingerprint {
			if !containsString(candidate.RevokedFingerprints, identityAgent.CertFingerprint) {
				candidate.RevokedFingerprints = append(candidate.RevokedFingerprints, identityAgent.CertFingerprint)
			}
			rotated = true
		}
	}
	if agentUUID == "" {
		agentUUID = uuid.NewString()
		candidate.AgentUUID = agentUUID
	}
	existing, err := s.store.GetAgent(ctx, agentUUID)
	if err == nil {
		if existing.AuthIdentity != identity {
			return nil, permissionDenied("agent %s is bound to a different mTLS identity", agentUUID)
		}
		if existing.Revoked {
			return nil, permissionDenied("agent %s registration is revoked", agentUUID)
		}
		if containsString(existing.RevokedFingerprints, fingerprint) {
			return nil, permissionDenied("certificate for agent %s is revoked", agentUUID)
		}
		if !rotated && existing.CertFingerprint != "" && existing.CertFingerprint != fingerprint {
			return nil, permissionDenied("certificate for agent %s is revoked or rotated", agentUUID)
		}
		if existing.TargetRef != candidate.TargetRef || existing.ClusterRef != candidate.ClusterRef || existing.NodeName != candidate.NodeName {
			return nil, permissionDenied("agent %s registration does not match the enrollment placement", agentUUID)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, mapStoreError(err)
	}
	result, err := store.UpsertAgent(ctx, s.store, candidate)
	if err != nil {
		return nil, mapStoreError(err)
	}
	if rotated {
		s.logger.Info("agent certificate rotated", "agent_uuid", agentUUID, "identity", identity, "fingerprint", fingerprint)
	}
	s.logger.Info("agent enrolled", "agent_uuid", agentUUID, "target", candidate.TargetRef, "cluster", candidate.ClusterRef, "node", candidate.NodeName, "identity", identity)
	return &pb.EnrollAgentResponse{AgentUuid: agentUUID, AuthIdentity: identity, Revision: result.Revision, ClusterRef: candidate.ClusterRef}, nil
}

func (s *Server) resolveRegistrationClusterRef(ctx context.Context, agent *store.AgentRegistration) error {
	if agent.ClusterRef != "" {
		return nil
	}
	clusters, err := s.store.ListClusters(ctx)
	if err != nil {
		return mapStoreError(err)
	}
	matches := make([]string, 0, 1)
	for _, cluster := range clusters {
		if cluster.TargetRef == agent.TargetRef && containsString(cluster.Nodes, agent.NodeName) {
			matches = append(matches, cluster.Name)
		}
	}
	switch len(matches) {
	case 0:
		return permissionDenied("node %q is not a member of any LBCluster on target %q", agent.NodeName, agent.TargetRef)
	case 1:
		agent.ClusterRef = matches[0]
		return nil
	default:
		return permissionDenied("node %q belongs to multiple LBClusters on target %q: %s", agent.NodeName, agent.TargetRef, strings.Join(matches, ", "))
	}
}

func (s *Server) validateRegistrationPlacement(ctx context.Context, agent *store.AgentRegistration) error {
	target, err := s.store.GetTarget(ctx, agent.TargetRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return permissionDenied("deployment target %q does not exist", agent.TargetRef)
		}
		return mapStoreError(err)
	}
	_ = target
	cluster, err := s.store.GetCluster(ctx, agent.ClusterRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return permissionDenied("LB cluster %q does not exist", agent.ClusterRef)
		}
		return mapStoreError(err)
	}
	if cluster.TargetRef != agent.TargetRef {
		return permissionDenied("LB cluster %q belongs to target %q, not %q", cluster.Name, cluster.TargetRef, agent.TargetRef)
	}
	if !containsString(cluster.Nodes, agent.NodeName) {
		return permissionDenied("node %q is not a member of LB cluster %q", agent.NodeName, cluster.Name)
	}
	return nil
}

func (s *Server) Stream(stream pb.AgentService_StreamServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return invalidArgument("first Agent stream message must be hello")
	}
	identity, err := requirePeer(ctx)
	if err != nil {
		return err
	}
	fingerprint, err := peerFingerprint(ctx)
	if err != nil {
		return err
	}
	if hello.GetAgentUuid() == "" {
		return invalidArgument("hello.agentUuid is required")
	}
	reg, err := s.store.GetAgent(ctx, hello.GetAgentUuid())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return permissionDenied("agent %s is not enrolled", hello.GetAgentUuid())
		}
		return mapStoreError(err)
	}
	if reg.AuthIdentity != identity {
		return permissionDenied("agent identity mismatch for %s", reg.AgentUUID)
	}
	if reg.Revoked {
		return permissionDenied("agent %s registration is revoked", reg.AgentUUID)
	}
	if reg.CertFingerprint != "" && reg.CertFingerprint != fingerprint {
		return permissionDenied("certificate for agent %s is revoked or rotated", reg.AgentUUID)
	}
	if err := s.validateRegistrationPlacement(ctx, reg); err != nil {
		return err
	}
	if hello.GetVersion() != "" && hello.GetVersion() != reg.Version || !stringSlicesEqual(hello.GetCapabilities(), reg.Capabilities) {
		reg.Version = hello.GetVersion()
		reg.Capabilities = append([]string(nil), hello.GetCapabilities()...)
		if _, err := store.UpsertAgent(ctx, s.store, *reg); err != nil {
			s.logger.Warn("failed to update agent capability report", "agent_uuid", reg.AgentUUID, "error", err)
		}
	}

	sessionEpoch, err := s.store.NextAgentSession(ctx, reg.AgentUUID)
	if err != nil {
		return mapStoreError(err)
	}
	currentRevision, err := s.store.GetRevision(ctx)
	if err != nil {
		return unavailable(fmt.Errorf("failed to read configuration revision: %w", err))
	}
	if hello.GetLastAppliedRevision() > currentRevision {
		message := fmt.Sprintf("restore reconciliation required: running revision %d ahead of Controller revision %d", hello.GetLastAppliedRevision(), currentRevision)
		report := store.AgentReport{
			AgentUUID:     reg.AgentUUID,
			Revision:      hello.GetLastAppliedRevision(),
			Status:        store.ApplyStatusFailed,
			Error:         message,
			LastHeartbeat: time.Now().UTC(),
			SessionEpoch:  sessionEpoch,
		}
		if existing, reportErr := s.store.GetAgentReport(ctx, reg.AgentUUID); reportErr == nil {
			report.LastSync = existing.LastSync
		}
		if accepted, reportErr := s.store.RecordAgentReport(ctx, report); reportErr != nil {
			return mapStoreError(reportErr)
		} else if accepted {
			labels := agentLabels(reg)
			s.metrics.RecordAgentReport(labels, report)
			s.metrics.RecordAgentNACK(labels)
		}
		if err := stream.Send(controllerError("restore_reconciliation_required", message, true)); err != nil {
			return err
		}
		return nil
	}

	// Subscribe before reading the initial snapshot so a commit racing with the
	// initial read is not missed.
	changes, err := s.store.Watch(ctx)
	if err != nil {
		return unavailable(fmt.Errorf("failed to watch configuration: %w", err))
	}

	lastSentRevision, initialSentAt, err := s.sendInitialConfiguration(ctx, stream, reg, hello.GetLastAppliedRevision())
	if err != nil {
		return err
	}
	sentAt := make(map[int64]time.Time)
	if lastSentRevision > 0 && !initialSentAt.IsZero() {
		sentAt[lastSentRevision] = initialSentAt
	}

	inCh := make(chan *pb.AgentMessage, 8)
	recvErrCh := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErrCh <- err
				return
			}
			select {
			case inCh <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.shutdownCh:
			return nil
		case err := <-recvErrCh:
			if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled {
				return nil
			}
			return err
		case event, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			if err := s.validateAgentCredential(ctx, reg.AgentUUID, fingerprint); err != nil {
				return err
			}
			if event.Err != nil {
				s.metrics.RecordStorageError("watch")
				if errors.Is(event.Err, store.ErrHistoryLost) {
					data, err := loadAgentSnapshot(ctx, s.store, reg)
					if err != nil {
						if err := stream.Send(controllerError("snapshot_read_failed", err.Error(), true)); err != nil {
							return err
						}
						continue
					}
					sentAt[data.Revision] = time.Now()
					if err := stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_Snapshot{Snapshot: snapshotDataToProto(data, reg.AgentUUID, reg.NodeName)}}); err != nil {
						return err
					}
					lastSentRevision = data.Revision
					continue
				}
				if err := stream.Send(controllerError("watch_failed", event.Err.Error(), true)); err != nil {
					return err
				}
				continue
			}
			s.metrics.SetStorageUp(true)
			if event.Revision <= lastSentRevision {
				continue
			}
			targetRevision := event.Revision
			delta, fallback, deltaErr := buildDelta(ctx, s.store, reg.ClusterRef, lastSentRevision, targetRevision)
			if deltaErr == nil && !fallback {
				if len(delta.GetUpsertVips()) == 0 && len(delta.GetDeleteVips()) == 0 {
					// The revision changed only resources outside this Agent's
					// cluster. Advance without delivering a cross-cluster message.
					lastSentRevision = targetRevision
					continue
				}
				sentAt[targetRevision] = time.Now()
				if err := stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_Delta{Delta: delta}}); err != nil {
					return err
				}
				lastSentRevision = targetRevision
				continue
			}
			if deltaErr != nil && !errors.Is(deltaErr, store.ErrHistoryLost) && !fallback {
				if err := stream.Send(controllerError("snapshot_read_failed", deltaErr.Error(), true)); err != nil {
					return err
				}
				continue
			}
			data, err := loadAgentSnapshot(ctx, s.store, reg)
			if err != nil {
				// Never convert a failed read into an empty snapshot/deletion.
				if err := stream.Send(controllerError("snapshot_read_failed", err.Error(), true)); err != nil {
					return err
				}
				continue
			}
			sentAt[data.Revision] = time.Now()
			if err := stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_Snapshot{Snapshot: snapshotDataToProto(data, reg.AgentUUID, reg.NodeName)}}); err != nil {
				return err
			}
			lastSentRevision = data.Revision
		case msg := <-inCh:
			if msg == nil {
				continue
			}
			if err := s.validateAgentCredential(ctx, reg.AgentUUID, fingerprint); err != nil {
				return err
			}
			switch payload := msg.Payload.(type) {
			case *pb.AgentMessage_ApplyResult:
				if err := s.handleApplyResult(ctx, stream, reg, sessionEpoch, lastSentRevision, sentAt, payload.ApplyResult); err != nil {
					return err
				}
			case *pb.AgentMessage_Heartbeat:
				if err := s.handleHeartbeat(ctx, stream, reg, sessionEpoch, payload.Heartbeat); err != nil {
					return err
				}
			case *pb.AgentMessage_Hello:
				if err := stream.Send(controllerError("unexpected_hello", "hello was already processed", false)); err != nil {
					return err
				}
			default:
				if err := stream.Send(controllerError("invalid_message", "unsupported Agent message", false)); err != nil {
					return err
				}
			}
		}
	}
}

func (s *Server) validateAgentCredential(ctx context.Context, agentUUID, fingerprint string) error {
	reg, err := s.store.GetAgent(ctx, agentUUID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return permissionDenied("agent %s is not enrolled", agentUUID)
		}
		return mapStoreError(err)
	}
	if reg.Revoked {
		return permissionDenied("agent %s registration is revoked", agentUUID)
	}
	if reg.CertFingerprint != "" && reg.CertFingerprint != fingerprint {
		return permissionDenied("certificate for agent %s is revoked or rotated", agentUUID)
	}
	return nil
}

func (s *Server) sendInitialConfiguration(ctx context.Context, stream pb.AgentService_StreamServer, reg *store.AgentRegistration, lastAppliedRevision int64) (int64, time.Time, error) {
	currentRevision, err := s.store.GetRevision(ctx)
	if err != nil {
		_ = stream.Send(controllerError("snapshot_read_failed", err.Error(), true))
		return 0, time.Time{}, unavailable(fmt.Errorf("failed to read configuration revision: %w", err))
	}
	if lastAppliedRevision > currentRevision {
		message := fmt.Sprintf("restore reconciliation required: running revision %d ahead of Controller revision %d", lastAppliedRevision, currentRevision)
		_ = stream.Send(controllerError("restore_reconciliation_required", message, true))
		return 0, time.Time{}, status.Error(codes.FailedPrecondition, message)
	}
	if lastAppliedRevision > 0 && lastAppliedRevision <= currentRevision {
		delta, fallback, err := buildDelta(ctx, s.store, reg.ClusterRef, lastAppliedRevision, currentRevision)
		if err == nil && !fallback {
			sentAt := time.Now()
			if err := stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_Delta{Delta: delta}}); err != nil {
				return 0, time.Time{}, err
			}
			return currentRevision, sentAt, nil
		}
		if err != nil && !errors.Is(err, store.ErrHistoryLost) && !fallback {
			_ = stream.Send(controllerError("snapshot_read_failed", err.Error(), true))
			return 0, time.Time{}, unavailable(fmt.Errorf("failed to build configuration delta: %w", err))
		}
	}
	data, err := loadAgentSnapshot(ctx, s.store, reg)
	if err != nil {
		_ = stream.Send(controllerError("snapshot_read_failed", err.Error(), true))
		return 0, time.Time{}, unavailable(fmt.Errorf("failed to read configuration snapshot: %w", err))
	}
	sentAt := time.Now()
	if err := stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_Snapshot{Snapshot: snapshotDataToProto(data, reg.AgentUUID, reg.NodeName)}}); err != nil {
		return 0, time.Time{}, err
	}
	return data.Revision, sentAt, nil
}

func (s *Server) handleApplyResult(ctx context.Context, stream pb.AgentService_StreamServer, reg *store.AgentRegistration, sessionEpoch, lastSentRevision int64, sentAt map[int64]time.Time, result *pb.ApplyResult) error {
	if result == nil || result.Revision <= 0 || result.Revision > lastSentRevision {
		rev := int64(0)
		if result != nil {
			rev = result.Revision
		}
		return stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_ApplyAck{ApplyAck: &pb.ApplyAck{
			Revision: rev, Accepted: false, Message: "unknown or unsent revision",
		}}})
	}
	var applyStatus store.ApplyStatus
	switch result.Status {
	case pb.ApplyStatus_APPLY_STATUS_APPLIED:
		applyStatus = store.ApplyStatusApplied
	case pb.ApplyStatus_APPLY_STATUS_FAILED:
		applyStatus = store.ApplyStatusFailed
	default:
		return stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_ApplyAck{ApplyAck: &pb.ApplyAck{
			Revision: result.Revision, Accepted: false, Message: "status must be APPLIED or FAILED",
		}}})
	}
	now := time.Now().UTC()
	report := store.AgentReport{
		AgentUUID:     reg.AgentUUID,
		Revision:      result.Revision,
		Status:        applyStatus,
		Error:         result.Error,
		LastHeartbeat: now,
		SessionEpoch:  sessionEpoch,
	}
	if applyStatus == store.ApplyStatusApplied {
		report.LastSync = now
	} else if existing, err := s.store.GetAgentReport(ctx, reg.AgentUUID); err == nil && existing.SessionEpoch <= sessionEpoch {
		// A failed revision does not advance the last successful sync time.
		report.LastSync = existing.LastSync
	}
	accepted, err := s.store.RecordAgentReport(ctx, report)
	if err != nil {
		return stream.Send(controllerError("report_store_failed", err.Error(), true))
	}
	if !accepted {
		return stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_ApplyAck{ApplyAck: &pb.ApplyAck{
			Revision: result.Revision, Accepted: false, Message: "stale session or revision",
		}}})
	}
	s.metrics.RecordApplyResult(applyStatus)
	labels := agentLabels(reg)
	if started, ok := sentAt[result.Revision]; ok {
		s.metrics.ObserveDelivery(labels, time.Since(started), applyStatus)
		delete(sentAt, result.Revision)
	} else if applyStatus == store.ApplyStatusFailed {
		s.metrics.RecordAgentNACK(labels)
	}
	s.metrics.RecordAgentReport(labels, report)
	return stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_ApplyAck{ApplyAck: &pb.ApplyAck{
		Revision: result.Revision, Accepted: true, Message: "recorded",
	}}})
}

func (s *Server) handleHeartbeat(ctx context.Context, stream pb.AgentService_StreamServer, reg *store.AgentRegistration, sessionEpoch int64, heartbeat *pb.AgentHeartbeat) error {
	currentRevision, err := s.store.GetRevision(ctx)
	if err != nil {
		return stream.Send(controllerError("revision_read_failed", err.Error(), true))
	}
	report := store.AgentReport{AgentUUID: reg.AgentUUID, Revision: heartbeat.GetAppliedRevision(), LastHeartbeat: time.Now().UTC(), SessionEpoch: sessionEpoch}
	if existing, err := s.store.GetAgentReport(ctx, reg.AgentUUID); err == nil {
		if existing.SessionEpoch > sessionEpoch {
			return stream.Send(controllerError("stale_session", "a newer Agent session is active", false))
		}
		report = *existing
		report.LastHeartbeat = time.Now().UTC()
		report.SessionEpoch = sessionEpoch
	} else if !errors.Is(err, store.ErrNotFound) {
		return stream.Send(controllerError("report_read_failed", err.Error(), true))
	}
	accepted, err := s.store.RecordAgentReport(ctx, report)
	if err != nil {
		return stream.Send(controllerError("report_store_failed", err.Error(), true))
	}
	if !accepted {
		return stream.Send(controllerError("stale_session", "a newer Agent session is active", false))
	}
	s.metrics.RecordAgentReport(agentLabels(reg), report)
	return stream.Send(&pb.ControllerMessage{Payload: &pb.ControllerMessage_HeartbeatAck{HeartbeatAck: &pb.HeartbeatAck{
		Revision:       currentRevision,
		ResyncRequired: currentRevision != heartbeat.GetAppliedRevision(),
	}}})
}

func agentLabels(reg *store.AgentRegistration) controllermetrics.AgentLabels {
	if reg == nil {
		return controllermetrics.AgentLabels{}
	}
	return controllermetrics.AgentLabels{
		AgentUUID:  reg.AgentUUID,
		NodeName:   reg.NodeName,
		TargetRef:  reg.TargetRef,
		ClusterRef: reg.ClusterRef,
	}
}

func controllerError(code, message string, retryable bool) *pb.ControllerMessage {
	return &pb.ControllerMessage{Payload: &pb.ControllerMessage_Error{Error: &pb.ControllerError{
		Code: code, Message: message, Retryable: retryable,
	}}}
}

func mapStoreError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}
