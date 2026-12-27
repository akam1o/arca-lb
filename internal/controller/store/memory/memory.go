// Package memory provides an in-memory Store implementation for tests.
package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
)

// Store is a thread-safe in-memory storage backend.
type Store struct {
	mu            sync.RWMutex
	revision      int64
	targets       map[string]store.DeploymentTarget
	clusters      map[string]store.LBCluster
	vips          map[store.VIPKey]store.VirtualIP
	agents        map[string]store.AgentRegistration
	reports       map[string]store.AgentReport
	changes       map[int64]store.ChangeRecord
	idempotency   map[string]idempotencyRecord
	agentSessions map[string]int64
	watchers      map[chan store.ChangeEvent]struct{}
}

type idempotencyRecord struct {
	fingerprint string
	revision    int64
	changed     bool
}

// New creates an empty in-memory store.
func New() *Store {
	return &Store{
		targets:       make(map[string]store.DeploymentTarget),
		clusters:      make(map[string]store.LBCluster),
		vips:          make(map[store.VIPKey]store.VirtualIP),
		agents:        make(map[string]store.AgentRegistration),
		reports:       make(map[string]store.AgentReport),
		changes:       make(map[int64]store.ChangeRecord),
		idempotency:   make(map[string]idempotencyRecord),
		agentSessions: make(map[string]int64),
		watchers:      make(map[chan store.ChangeEvent]struct{}),
	}
}

func (s *Store) Close() error { return nil }

func (s *Store) GetRevision(_ context.Context) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision, nil
}

func (s *Store) GetTarget(_ context.Context, name string) (*store.DeploymentTarget, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	target, ok := s.targets[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	copy := target
	return &copy, nil
}

func (s *Store) ListTargets(_ context.Context) ([]store.DeploymentTarget, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]store.DeploymentTarget, 0, len(s.targets))
	for _, target := range s.targets {
		out = append(out, target)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) GetCluster(_ context.Context, name string) (*store.LBCluster, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cluster, ok := s.clusters[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	copy := store.CloneLBCluster(cluster)
	return &copy, nil
}

func (s *Store) ListClusters(_ context.Context) ([]store.LBCluster, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]store.LBCluster, 0, len(s.clusters))
	for _, cluster := range s.clusters {
		out = append(out, store.CloneLBCluster(cluster))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) GetVIP(_ context.Context, namespace, name string) (*store.VirtualIP, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vip, ok := s.vips[store.VIPKey{Namespace: namespace, Name: name}]
	if !ok {
		return nil, store.ErrNotFound
	}
	copy := store.CloneVirtualIP(vip)
	return &copy, nil
}

func (s *Store) ListVIPs(_ context.Context) ([]store.VirtualIP, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]store.VirtualIP, 0, len(s.vips))
	for _, vip := range s.vips {
		out = append(out, store.CloneVirtualIP(vip))
	}
	sortVIPs(out)
	return out, nil
}

func (s *Store) GetAgent(_ context.Context, agentUUID string) (*store.AgentRegistration, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	agent, ok := s.agents[agentUUID]
	if !ok {
		return nil, store.ErrNotFound
	}
	copy := store.CloneAgent(agent)
	return &copy, nil
}

func (s *Store) ListAgents(_ context.Context) ([]store.AgentRegistration, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]store.AgentRegistration, 0, len(s.agents))
	for _, agent := range s.agents {
		out = append(out, store.CloneAgent(agent))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentUUID < out[j].AgentUUID })
	return out, nil
}

func (s *Store) GetAgentReport(_ context.Context, agentUUID string) (*store.AgentReport, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	report, ok := s.reports[agentUUID]
	if !ok {
		return nil, store.ErrNotFound
	}
	copy := report
	return &copy, nil
}

func (s *Store) NextAgentSession(_ context.Context, agentUUID string) (int64, error) {
	if agentUUID == "" {
		return 0, fmt.Errorf("%w: agent UUID is required", store.ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agentSessions[agentUUID]++
	return s.agentSessions[agentUUID], nil
}

func (s *Store) RecordAgentReport(_ context.Context, report store.AgentReport) (bool, error) {
	if report.AgentUUID == "" {
		return false, fmt.Errorf("%w: agent UUID is required", store.ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.reports[report.AgentUUID]
	if ok {
		if report.SessionEpoch < existing.SessionEpoch {
			return false, nil
		}
		if report.SessionEpoch == existing.SessionEpoch && report.Revision < existing.Revision {
			return false, nil
		}
	}
	s.reports[report.AgentUUID] = report
	return true, nil
}

func (s *Store) Commit(ctx context.Context, changes store.ChangeSet) (store.CommitResult, error) {
	if err := ctx.Err(); err != nil {
		return store.CommitResult{}, err
	}
	if err := store.ValidateChangeSet(changes); err != nil {
		return store.CommitResult{}, err
	}
	fingerprint := store.ChangesFingerprint(changes)
	keyHash := ""
	if changes.IdempotencyKey != "" {
		keyHash = store.IdempotencyKeyHash(changes.IdempotencyKey)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if keyHash != "" {
		if record, ok := s.idempotency[keyHash]; ok {
			if record.fingerprint != fingerprint {
				return store.CommitResult{}, fmt.Errorf("%w: idempotency key reused with different changes", store.ErrConflict)
			}
			return store.CommitResult{Revision: record.revision, Changed: false, Idempotent: true}, nil
		}
	}
	if changes.ExpectedRevision != nil && *changes.ExpectedRevision != s.revision {
		return store.CommitResult{}, fmt.Errorf("%w: expected revision %d, current %d", store.ErrConflict, *changes.ExpectedRevision, s.revision)
	}

	changed := changes.ForceSnapshot
	configChanged := changes.ForceSnapshot
	appliedConfig := store.ChangeSet{ForceSnapshot: changes.ForceSnapshot}
	for _, target := range changes.TargetsPut {
		existing, ok := s.targets[target.Name]
		if !ok || !reflect.DeepEqual(existing, target) {
			s.targets[target.Name] = target
			changed = true
			configChanged = true
			appliedConfig.TargetsPut = append(appliedConfig.TargetsPut, target)
		}
	}
	for _, name := range changes.TargetsDelete {
		if _, ok := s.targets[name]; ok {
			delete(s.targets, name)
			changed = true
			configChanged = true
			appliedConfig.TargetsDelete = append(appliedConfig.TargetsDelete, name)
		}
	}
	for _, cluster := range changes.ClustersPut {
		existing, ok := s.clusters[cluster.Name]
		if !ok || !reflect.DeepEqual(existing, cluster) {
			s.clusters[cluster.Name] = store.CloneLBCluster(cluster)
			changed = true
			configChanged = true
			appliedConfig.ClustersPut = append(appliedConfig.ClustersPut, store.CloneLBCluster(cluster))
		}
	}
	for _, name := range changes.ClustersDelete {
		if _, ok := s.clusters[name]; ok {
			delete(s.clusters, name)
			changed = true
			configChanged = true
			appliedConfig.ClustersDelete = append(appliedConfig.ClustersDelete, name)
		}
	}
	for _, vip := range changes.VIPsPut {
		key := store.VIPKey{Namespace: vip.Namespace, Name: vip.Name}
		existing, ok := s.vips[key]
		if !ok || !jsonEqual(existing, vip) {
			s.vips[key] = store.CloneVirtualIP(vip)
			changed = true
			configChanged = true
			appliedConfig.VIPsPut = append(appliedConfig.VIPsPut, store.CloneVirtualIP(vip))
		}
	}
	for _, key := range changes.VIPsDelete {
		if existing, ok := s.vips[key]; ok {
			delete(s.vips, key)
			changed = true
			configChanged = true
			appliedConfig.VIPsDelete = append(appliedConfig.VIPsDelete, store.VIPKey{
				Namespace: key.Namespace, Name: key.Name, ClusterRef: existing.ClusterRef,
			})
		}
	}
	for _, agent := range changes.AgentsPut {
		existing, ok := s.agents[agent.AgentUUID]
		if !ok || !reflect.DeepEqual(existing, agent) {
			s.agents[agent.AgentUUID] = store.CloneAgent(agent)
			changed = true
		}
	}
	for _, agentUUID := range changes.AgentsDelete {
		if _, ok := s.agents[agentUUID]; ok {
			delete(s.agents, agentUUID)
			changed = true
		}
	}
	for _, report := range changes.ReportsPut {
		existing, ok := s.reports[report.AgentUUID]
		if !ok || !reflect.DeepEqual(existing, report) {
			s.reports[report.AgentUUID] = report
			changed = true
		}
	}
	if configChanged {
		newRevision := s.revision + 1
		if changes.MinimumRevision > newRevision {
			newRevision = changes.MinimumRevision
		}
		s.revision = newRevision
		s.changes[s.revision] = store.ChangeRecord{Revision: s.revision, Changes: appliedConfig, CreatedAt: time.Now().UTC()}
		for ch := range s.watchers {
			select {
			case ch <- store.ChangeEvent{Revision: s.revision}:
			default:
			}
		}
	}
	if keyHash != "" {
		s.idempotency[keyHash] = idempotencyRecord{fingerprint: fingerprint, revision: s.revision, changed: changed}
	}
	return store.CommitResult{Revision: s.revision, Changed: changed}, nil
}

func (s *Store) ListChanges(_ context.Context, afterRevision int64, limit int) ([]store.ChangeRecord, error) {
	if afterRevision < 0 {
		return nil, fmt.Errorf("%w: afterRevision must be non-negative", store.ErrInvalidInput)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if afterRevision > s.revision {
		return nil, fmt.Errorf("%w: afterRevision %d is ahead of current revision %d", store.ErrInvalidInput, afterRevision, s.revision)
	}
	if afterRevision == s.revision {
		return []store.ChangeRecord{}, nil
	}
	out := make([]store.ChangeRecord, 0)
	for rev := afterRevision + 1; rev <= s.revision && len(out) < limit; rev++ {
		record, ok := s.changes[rev]
		if !ok {
			return nil, fmt.Errorf("%w: revision %d is missing", store.ErrHistoryLost, rev)
		}
		out = append(out, record)
	}
	return out, nil
}

func (s *Store) PruneChanges(_ context.Context, upToRevision int64) error {
	if upToRevision < 0 {
		return fmt.Errorf("%w: upToRevision must be non-negative", store.ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for rev := range s.changes {
		if rev <= upToRevision {
			delete(s.changes, rev)
		}
	}
	return nil
}

func (s *Store) Watch(ctx context.Context) (<-chan store.ChangeEvent, error) {
	ch := make(chan store.ChangeEvent, 1024)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()
	go func() {
		<-ctx.Done()
		s.mu.Lock()
		delete(s.watchers, ch)
		close(ch)
		s.mu.Unlock()
	}()
	return ch, nil
}

func jsonEqual(a, b any) bool {
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(left) == string(right)
}

func sortVIPs(vips []store.VirtualIP) {
	sort.Slice(vips, func(i, j int) bool {
		if vips[i].Namespace != vips[j].Namespace {
			return vips[i].Namespace < vips[j].Namespace
		}
		return vips[i].Name < vips[j].Name
	})
}
