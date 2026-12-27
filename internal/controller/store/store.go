// Package store defines the Controller's common storage API for deployment
// targets, LB clusters, VirtualIP configuration, Agent registrations and
// revisioned snapshots.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
)

var (
	// ErrNotFound is returned when a requested object does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned for ownership or optimistic concurrency conflicts.
	ErrConflict = errors.New("conflict")
	// ErrInvalidInput is returned for invalid storage input.
	ErrInvalidInput = errors.New("invalid input")
	// ErrHistoryLost is returned when requested change history has been pruned
	// or is missing; callers must fall back to a full snapshot.
	ErrHistoryLost = errors.New("change history lost")
)

// TargetType identifies the deployment environment of a target.
type TargetType string

const (
	TargetTypeKubernetes TargetType = "Kubernetes"
	TargetTypeBareMetal  TargetType = "BareMetal"
	TargetTypeVM         TargetType = "VM"
)

// DeploymentTarget is a Kubernetes cluster, bare-metal site or VM group.
type DeploymentTarget struct {
	Name   string     `json:"name"`
	Type   TargetType `json:"type"`
	Region string     `json:"region,omitempty"`
	Owner  string     `json:"owner,omitempty"`
}

// LBCluster is the Controller's placement configuration for one LB cluster.
type LBCluster struct {
	Name              string   `json:"name"`
	TargetRef         string   `json:"targetRef"`
	Nodes             []string `json:"nodes"`
	AllowedNamespaces []string `json:"allowedNamespaces,omitempty"`
	VIPRanges         []string `json:"vipRanges,omitempty"`
	Active            bool     `json:"active,omitempty"`
	Owner             string   `json:"owner,omitempty"`
}

// VirtualIP is a stored VirtualIP configuration and its ownership metadata.
type VirtualIP struct {
	Namespace   string                 `json:"namespace"`
	Name        string                 `json:"name"`
	ClusterRef  string                 `json:"clusterRef"`
	Owner       string                 `json:"owner,omitempty"`
	Annotations map[string]string      `json:"annotations,omitempty"`
	Spec        v1alpha1.VirtualIPSpec `json:"spec"`
}

// VIPKey identifies a namespaced VirtualIP.
type VIPKey struct {
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	ClusterRef string `json:"clusterRef,omitempty"`
}

// AgentRegistration binds an immutable Agent UUID to a target, LB cluster,
// node and authenticated mTLS identity.
type AgentRegistration struct {
	AgentUUID           string     `json:"agentUUID"`
	TargetRef           string     `json:"targetRef"`
	ClusterRef          string     `json:"clusterRef"`
	NodeName            string     `json:"nodeName"`
	AuthIdentity        string     `json:"authIdentity"`
	Version             string     `json:"version,omitempty"`
	Capabilities        []string   `json:"capabilities,omitempty"`
	CertFingerprint     string     `json:"certFingerprint,omitempty"`
	Revoked             bool       `json:"revoked,omitempty"`
	RevokedAt           *time.Time `json:"revokedAt,omitempty"`
	RevocationReason    string     `json:"revocationReason,omitempty"`
	RevokedFingerprints []string   `json:"revokedFingerprints,omitempty"`
}

// ApplyStatus reports the Agent's result for a configuration revision.
type ApplyStatus string

const (
	ApplyStatusApplied ApplyStatus = "Applied"
	ApplyStatusFailed  ApplyStatus = "Failed"
)

// AgentReport is the latest apply result and heartbeat for an Agent.
type AgentReport struct {
	AgentUUID     string      `json:"agentUUID"`
	Revision      int64       `json:"revision"`
	Status        ApplyStatus `json:"status"`
	Error         string      `json:"error,omitempty"`
	LastHeartbeat time.Time   `json:"lastHeartbeat"`
	LastSync      time.Time   `json:"lastSync,omitempty"`
	SessionEpoch  int64       `json:"sessionEpoch,omitempty"`
}

// ChangeSet is an atomic batch of storage mutations. ExpectedRevision enables
// compare-and-swap (nil means unconditional), and IdempotencyKey makes retries
// of the same request return the original committed revision without applying
// the changes again.
type ChangeSet struct {
	ExpectedRevision *int64 `json:"-"`
	IdempotencyKey   string `json:"-"`
	// ForceSnapshot marks a restore/reconciliation revision fence. Agents
	// must receive a full snapshot even if history is contiguous.
	ForceSnapshot bool `json:"forceSnapshot,omitempty"`
	// MinimumRevision allows restore reconciliation to advance the revision
	// beyond a running Agent's last applied revision in one atomic commit.
	MinimumRevision int64 `json:"minimumRevision,omitempty"`

	TargetsPut     []DeploymentTarget  `json:"targetsPut,omitempty"`
	TargetsDelete  []string            `json:"targetsDelete,omitempty"`
	ClustersPut    []LBCluster         `json:"clustersPut,omitempty"`
	ClustersDelete []string            `json:"clustersDelete,omitempty"`
	VIPsPut        []VirtualIP         `json:"vipsPut,omitempty"`
	VIPsDelete     []VIPKey            `json:"vipsDelete,omitempty"`
	AgentsPut      []AgentRegistration `json:"agentsPut,omitempty"`
	AgentsDelete   []string            `json:"agentsDelete,omitempty"`
	ReportsPut     []AgentReport       `json:"reportsPut,omitempty"`
}

// CommitResult reports the revision after a commit and whether anything changed.
type CommitResult struct {
	Revision   int64
	Changed    bool
	Idempotent bool
}

// ChangeRecord is one revision-ordered configuration change history entry.
type ChangeRecord struct {
	Revision  int64     `json:"revision"`
	Changes   ChangeSet `json:"changes"`
	CreatedAt time.Time `json:"createdAt"`
}

// Migrator is implemented by backends that need schema migrations.
type Migrator interface {
	Migrate(ctx context.Context) error
}

// ChangeEvent notifies subscribers that a new revision has been committed.
type ChangeEvent struct {
	Revision int64
	Err      error
}

// Store is the common storage API implemented by etcd and test backends.
type Store interface {
	Close() error
	GetRevision(ctx context.Context) (int64, error)

	GetTarget(ctx context.Context, name string) (*DeploymentTarget, error)
	ListTargets(ctx context.Context) ([]DeploymentTarget, error)

	GetCluster(ctx context.Context, name string) (*LBCluster, error)
	ListClusters(ctx context.Context) ([]LBCluster, error)

	GetVIP(ctx context.Context, namespace, name string) (*VirtualIP, error)
	ListVIPs(ctx context.Context) ([]VirtualIP, error)

	GetAgent(ctx context.Context, agentUUID string) (*AgentRegistration, error)
	ListAgents(ctx context.Context) ([]AgentRegistration, error)
	GetAgentReport(ctx context.Context, agentUUID string) (*AgentReport, error)
	// NextAgentSession allocates a monotonically increasing session epoch for an
	// Agent stream across all Controller replicas.
	NextAgentSession(ctx context.Context, agentUUID string) (int64, error)
	// RecordAgentReport stores a report only if it is not stale: a newer session
	// epoch wins, and within one session the revision must not move backwards.
	RecordAgentReport(ctx context.Context, report AgentReport) (bool, error)

	Commit(ctx context.Context, changes ChangeSet) (CommitResult, error)
	Watch(ctx context.Context) (<-chan ChangeEvent, error)
	// ListChanges returns configuration changes with revision > afterRevision
	// in ascending revision order, up to limit records (limit <= 0 uses 100).
	// If the requested range is no longer present in history, ErrHistoryLost is
	// returned so the caller can request a full snapshot.
	ListChanges(ctx context.Context, afterRevision int64, limit int) ([]ChangeRecord, error)
	// PruneChanges removes change history entries at or before upToRevision.
	PruneChanges(ctx context.Context, upToRevision int64) error
}

// UpsertTarget stores one deployment target atomically.
func UpsertTarget(ctx context.Context, s Store, target DeploymentTarget) (CommitResult, error) {
	if target.Name == "" {
		return CommitResult{}, fmt.Errorf("%w: target name is required", ErrInvalidInput)
	}
	return s.Commit(ctx, ChangeSet{TargetsPut: []DeploymentTarget{target}})
}

// UpsertCluster stores one LB cluster atomically.
func UpsertCluster(ctx context.Context, s Store, cluster LBCluster) (CommitResult, error) {
	if cluster.Name == "" {
		return CommitResult{}, fmt.Errorf("%w: cluster name is required", ErrInvalidInput)
	}
	return s.Commit(ctx, ChangeSet{ClustersPut: []LBCluster{cluster}})
}

// UpsertVIP stores one VirtualIP atomically.
func UpsertVIP(ctx context.Context, s Store, vip VirtualIP) (CommitResult, error) {
	if vip.Namespace == "" || vip.Name == "" {
		return CommitResult{}, fmt.Errorf("%w: VIP namespace and name are required", ErrInvalidInput)
	}
	return s.Commit(ctx, ChangeSet{VIPsPut: []VirtualIP{vip}})
}

// UpsertAgent stores one Agent registration atomically.
func UpsertAgent(ctx context.Context, s Store, agent AgentRegistration) (CommitResult, error) {
	if agent.AgentUUID == "" || agent.AuthIdentity == "" {
		return CommitResult{}, fmt.Errorf("%w: agent UUID and auth identity are required", ErrInvalidInput)
	}
	return s.Commit(ctx, ChangeSet{AgentsPut: []AgentRegistration{agent}})
}

// PutAgentReport stores the latest report for one Agent, rejecting stale
// sessions/revisions.
func PutAgentReport(ctx context.Context, s Store, report AgentReport) (CommitResult, error) {
	if report.AgentUUID == "" {
		return CommitResult{}, fmt.Errorf("%w: agent UUID is required", ErrInvalidInput)
	}
	accepted, err := s.RecordAgentReport(ctx, report)
	if err != nil {
		return CommitResult{}, err
	}
	if !accepted {
		return CommitResult{}, fmt.Errorf("%w: stale agent report", ErrConflict)
	}
	rev, err := s.GetRevision(ctx)
	if err != nil {
		return CommitResult{}, err
	}
	return CommitResult{Revision: rev, Changed: true}, nil
}

// ImportResult summarizes an idempotent import.
type ImportResult struct {
	Revision int64
	Changed  bool
	Clusters int
	VIPs     int
}

// ImportSnapshot imports a complete source-owned configuration snapshot while
// preserving resources owned by other sources. Only changed objects are
// committed, so repeated imports do not advance the revision.
func ImportSnapshot(ctx context.Context, s Store, source string, target DeploymentTarget, clusters []LBCluster, vips []VirtualIP, prune bool) (ImportResult, error) {
	if source == "" {
		return ImportResult{}, fmt.Errorf("%w: import source is required", ErrInvalidInput)
	}
	if target.Name == "" {
		return ImportResult{}, fmt.Errorf("%w: target name is required", ErrInvalidInput)
	}

	existingTargets, err := s.ListTargets(ctx)
	if err != nil {
		return ImportResult{}, err
	}
	existingClusters, err := s.ListClusters(ctx)
	if err != nil {
		return ImportResult{}, err
	}
	existingVIPs, err := s.ListVIPs(ctx)
	if err != nil {
		return ImportResult{}, err
	}

	changes := ChangeSet{}
	if existing, ok := findTarget(existingTargets, target.Name); ok && existing.Owner != "" && existing.Owner != source {
		return ImportResult{}, fmt.Errorf("%w: target %q is owned by %q", ErrConflict, target.Name, existing.Owner)
	}
	target.Owner = source
	changes.TargetsPut = append(changes.TargetsPut, target)

	existingClustersByName := make(map[string]LBCluster, len(existingClusters))
	for _, cluster := range existingClusters {
		existingClustersByName[cluster.Name] = cluster
	}
	desiredClusters := make(map[string]LBCluster, len(clusters))
	for _, cluster := range clusters {
		if cluster.Owner != "" && cluster.Owner != source {
			return ImportResult{}, fmt.Errorf("%w: cluster %q is owned by %q", ErrConflict, cluster.Name, cluster.Owner)
		}
		if existing, ok := existingClustersByName[cluster.Name]; ok && existing.Owner != "" && existing.Owner != source {
			return ImportResult{}, fmt.Errorf("%w: cluster %q is owned by %q", ErrConflict, cluster.Name, existing.Owner)
		}
		cluster.Owner = source
		desiredClusters[cluster.Name] = cluster
		changes.ClustersPut = append(changes.ClustersPut, cluster)
	}
	targetClusterNames := make(map[string]struct{})
	for name := range desiredClusters {
		targetClusterNames[name] = struct{}{}
	}
	if prune {
		for _, existing := range existingClusters {
			if existing.Owner != source {
				continue
			}
			if existing.TargetRef == target.Name {
				targetClusterNames[existing.Name] = struct{}{}
			}
			if existing.TargetRef == target.Name {
				if _, ok := desiredClusters[existing.Name]; !ok {
					changes.ClustersDelete = append(changes.ClustersDelete, existing.Name)
				}
			}
		}
	}

	existingVIPsByKey := make(map[VIPKey]VirtualIP, len(existingVIPs))
	for _, vip := range existingVIPs {
		existingVIPsByKey[VIPKey{Namespace: vip.Namespace, Name: vip.Name}] = vip
	}
	desiredVIPs := make(map[VIPKey]VirtualIP, len(vips))
	for _, vip := range vips {
		if vip.Owner != "" && vip.Owner != source {
			return ImportResult{}, fmt.Errorf("%w: VirtualIP %s/%s is owned by %q", ErrConflict, vip.Namespace, vip.Name, vip.Owner)
		}
		key := VIPKey{Namespace: vip.Namespace, Name: vip.Name}
		if existing, ok := existingVIPsByKey[key]; ok && existing.Owner != "" && existing.Owner != source {
			return ImportResult{}, fmt.Errorf("%w: VirtualIP %s/%s is owned by %q", ErrConflict, vip.Namespace, vip.Name, existing.Owner)
		}
		vip.Owner = source
		desiredVIPs[key] = vip
		changes.VIPsPut = append(changes.VIPsPut, vip)
	}
	if prune {
		for _, existing := range existingVIPs {
			if existing.Owner != source {
				continue
			}
			if _, ok := targetClusterNames[existing.ClusterRef]; !ok {
				continue
			}
			key := VIPKey{Namespace: existing.Namespace, Name: existing.Name}
			if _, ok := desiredVIPs[key]; !ok {
				changes.VIPsDelete = append(changes.VIPsDelete, key)
			}
		}
	}

	sort.Slice(changes.TargetsPut, func(i, j int) bool { return changes.TargetsPut[i].Name < changes.TargetsPut[j].Name })
	sort.Slice(changes.ClustersPut, func(i, j int) bool { return changes.ClustersPut[i].Name < changes.ClustersPut[j].Name })
	sort.Strings(changes.ClustersDelete)
	sort.Slice(changes.VIPsPut, func(i, j int) bool {
		if changes.VIPsPut[i].Namespace != changes.VIPsPut[j].Namespace {
			return changes.VIPsPut[i].Namespace < changes.VIPsPut[j].Namespace
		}
		return changes.VIPsPut[i].Name < changes.VIPsPut[j].Name
	})
	sort.Slice(changes.VIPsDelete, func(i, j int) bool {
		if changes.VIPsDelete[i].Namespace != changes.VIPsDelete[j].Namespace {
			return changes.VIPsDelete[i].Namespace < changes.VIPsDelete[j].Namespace
		}
		return changes.VIPsDelete[i].Name < changes.VIPsDelete[j].Name
	})

	result, err := s.Commit(ctx, changes)
	if err != nil {
		return ImportResult{}, err
	}
	return ImportResult{Revision: result.Revision, Changed: result.Changed, Clusters: len(clusters), VIPs: len(vips)}, nil
}

func findTarget(targets []DeploymentTarget, name string) (DeploymentTarget, bool) {
	for _, target := range targets {
		if target.Name == name {
			return target, true
		}
	}
	return DeploymentTarget{}, false
}

// ValidateChangeSet validates all mutations before any backend applies them so
// a failed batch never leaves partial configuration.
func ValidateChangeSet(changes ChangeSet) error {
	if changes.ExpectedRevision != nil && *changes.ExpectedRevision < 0 {
		return fmt.Errorf("%w: expected revision must be non-negative", ErrInvalidInput)
	}
	if changes.MinimumRevision < 0 {
		return fmt.Errorf("%w: minimum revision must be non-negative", ErrInvalidInput)
	}
	seen := make(map[string]struct{})
	checkUnique := func(key string) error {
		if _, ok := seen[key]; ok {
			return fmt.Errorf("%w: duplicate mutation for %s", ErrInvalidInput, key)
		}
		seen[key] = struct{}{}
		return nil
	}
	for _, target := range changes.TargetsPut {
		if target.Name == "" {
			return fmt.Errorf("%w: target name is required", ErrInvalidInput)
		}
		if err := checkUnique("target:" + target.Name); err != nil {
			return err
		}
	}
	for _, name := range changes.TargetsDelete {
		if name == "" {
			return fmt.Errorf("%w: target delete name is required", ErrInvalidInput)
		}
		if err := checkUnique("target:" + name); err != nil {
			return err
		}
	}
	for _, cluster := range changes.ClustersPut {
		if cluster.Name == "" {
			return fmt.Errorf("%w: cluster name is required", ErrInvalidInput)
		}
		if err := checkUnique("cluster:" + cluster.Name); err != nil {
			return err
		}
	}
	for _, name := range changes.ClustersDelete {
		if name == "" {
			return fmt.Errorf("%w: cluster delete name is required", ErrInvalidInput)
		}
		if err := checkUnique("cluster:" + name); err != nil {
			return err
		}
	}
	for _, vip := range changes.VIPsPut {
		if vip.Namespace == "" || vip.Name == "" {
			return fmt.Errorf("%w: VIP namespace and name are required", ErrInvalidInput)
		}
		if err := checkUnique("vip:" + vip.Namespace + "/" + vip.Name); err != nil {
			return err
		}
	}
	for _, key := range changes.VIPsDelete {
		if key.Namespace == "" || key.Name == "" {
			return fmt.Errorf("%w: VIP delete namespace and name are required", ErrInvalidInput)
		}
		if err := checkUnique("vip:" + key.Namespace + "/" + key.Name); err != nil {
			return err
		}
	}
	for _, agent := range changes.AgentsPut {
		if agent.AgentUUID == "" || agent.AuthIdentity == "" {
			return fmt.Errorf("%w: agent UUID and auth identity are required", ErrInvalidInput)
		}
		if err := checkUnique("agent:" + agent.AgentUUID); err != nil {
			return err
		}
	}
	for _, agentUUID := range changes.AgentsDelete {
		if agentUUID == "" {
			return fmt.Errorf("%w: agent delete UUID is required", ErrInvalidInput)
		}
		if err := checkUnique("agent:" + agentUUID); err != nil {
			return err
		}
	}
	for _, report := range changes.ReportsPut {
		if report.AgentUUID == "" {
			return fmt.Errorf("%w: agent UUID is required", ErrInvalidInput)
		}
		if err := checkUnique("report:" + report.AgentUUID); err != nil {
			return err
		}
	}
	return nil
}

// ChangesFingerprint returns a deterministic hash of the requested mutations
// (excluding compare-and-swap and idempotency metadata) for idempotency checks.
func ChangesFingerprint(changes ChangeSet) string {
	changes.ExpectedRevision = nil
	changes.IdempotencyKey = ""
	data, _ := json.Marshal(changes)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// IdempotencyKeyHash returns the fixed-length key used by storage backends.
func IdempotencyKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// ChangesSince paginates through all changes after fromRevision. If any part of
// the requested range is missing, ErrHistoryLost is returned so the caller can
// rebuild from a full snapshot.
func ChangesSince(ctx context.Context, s Store, fromRevision int64, pageSize int) ([]ChangeRecord, error) {
	if pageSize <= 0 {
		pageSize = 100
	}
	out := make([]ChangeRecord, 0)
	after := fromRevision
	for {
		page, err := s.ListChanges(ctx, after, pageSize)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return out, nil
		}
		out = append(out, page...)
		after = page[len(page)-1].Revision
	}
}

// CloneVirtualIPSpec returns a deep copy of a VirtualIP spec.
func CloneVirtualIPSpec(spec v1alpha1.VirtualIPSpec) v1alpha1.VirtualIPSpec {
	return *spec.DeepCopy()
}

// CloneVirtualIP returns a deep copy of a stored VirtualIP.
func CloneVirtualIP(vip VirtualIP) VirtualIP {
	vip.Spec = CloneVirtualIPSpec(vip.Spec)
	if vip.Annotations != nil {
		annotations := make(map[string]string, len(vip.Annotations))
		for key, value := range vip.Annotations {
			annotations[key] = value
		}
		vip.Annotations = annotations
	}
	return vip
}

// CloneLBCluster returns a deep copy of a stored LB cluster.
func CloneLBCluster(cluster LBCluster) LBCluster {
	cluster.Nodes = append([]string(nil), cluster.Nodes...)
	cluster.AllowedNamespaces = append([]string(nil), cluster.AllowedNamespaces...)
	cluster.VIPRanges = append([]string(nil), cluster.VIPRanges...)
	return cluster
}

// CloneAgent returns a deep copy of an Agent registration.
func CloneAgent(agent AgentRegistration) AgentRegistration {
	agent.Capabilities = append([]string(nil), agent.Capabilities...)
	agent.RevokedFingerprints = append([]string(nil), agent.RevokedFingerprints...)
	if agent.RevokedAt != nil {
		t := *agent.RevokedAt
		agent.RevokedAt = &t
	}
	return agent
}

// EffectiveClusterRef maps an empty clusterRef to the default cluster.
func EffectiveClusterRef(ref string) string {
	if ref == "" {
		return v1alpha1.DefaultLBClusterName
	}
	return ref
}
