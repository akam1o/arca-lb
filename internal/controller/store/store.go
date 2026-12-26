// Package store defines the Controller's common storage API for deployment
// targets, LB clusters, VirtualIP configuration, Agent registrations and
// revisioned snapshots.
package store

import (
	"context"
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
	Namespace  string                 `json:"namespace"`
	Name       string                 `json:"name"`
	ClusterRef string                 `json:"clusterRef"`
	Owner      string                 `json:"owner,omitempty"`
	Spec       v1alpha1.VirtualIPSpec `json:"spec"`
}

// VIPKey identifies a namespaced VirtualIP.
type VIPKey struct {
	Namespace string
	Name      string
}

// AgentRegistration binds an immutable Agent UUID to a target, LB cluster,
// node and authenticated mTLS identity.
type AgentRegistration struct {
	AgentUUID    string   `json:"agentUUID"`
	TargetRef    string   `json:"targetRef"`
	ClusterRef   string   `json:"clusterRef"`
	NodeName     string   `json:"nodeName"`
	AuthIdentity string   `json:"authIdentity"`
	Version      string   `json:"version,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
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
}

// ChangeSet is an atomic batch of storage mutations.
type ChangeSet struct {
	TargetsPut     []DeploymentTarget
	TargetsDelete  []string
	ClustersPut    []LBCluster
	ClustersDelete []string
	VIPsPut        []VirtualIP
	VIPsDelete     []VIPKey
	AgentsPut      []AgentRegistration
	AgentsDelete   []string
	ReportsPut     []AgentReport
}

// CommitResult reports the revision after a commit and whether anything changed.
type CommitResult struct {
	Revision int64
	Changed  bool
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

	Commit(ctx context.Context, changes ChangeSet) (CommitResult, error)
	Watch(ctx context.Context) (<-chan ChangeEvent, error)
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

// PutAgentReport stores the latest report for one Agent.
func PutAgentReport(ctx context.Context, s Store, report AgentReport) (CommitResult, error) {
	if report.AgentUUID == "" {
		return CommitResult{}, fmt.Errorf("%w: agent UUID is required", ErrInvalidInput)
	}
	return s.Commit(ctx, ChangeSet{ReportsPut: []AgentReport{report}})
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

	desiredClusters := make(map[string]LBCluster, len(clusters))
	for _, cluster := range clusters {
		if cluster.Owner != "" && cluster.Owner != source {
			return ImportResult{}, fmt.Errorf("%w: cluster %q is owned by %q", ErrConflict, cluster.Name, cluster.Owner)
		}
		cluster.Owner = source
		desiredClusters[cluster.Name] = cluster
		changes.ClustersPut = append(changes.ClustersPut, cluster)
	}
	if prune {
		for _, existing := range existingClusters {
			if existing.Owner != source {
				continue
			}
			if _, ok := desiredClusters[existing.Name]; !ok {
				changes.ClustersDelete = append(changes.ClustersDelete, existing.Name)
			}
		}
	}

	desiredVIPs := make(map[VIPKey]VirtualIP, len(vips))
	for _, vip := range vips {
		if vip.Owner != "" && vip.Owner != source {
			return ImportResult{}, fmt.Errorf("%w: VirtualIP %s/%s is owned by %q", ErrConflict, vip.Namespace, vip.Name, vip.Owner)
		}
		vip.Owner = source
		key := VIPKey{Namespace: vip.Namespace, Name: vip.Name}
		desiredVIPs[key] = vip
		changes.VIPsPut = append(changes.VIPsPut, vip)
	}
	if prune {
		for _, existing := range existingVIPs {
			if existing.Owner != source {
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

// CloneVirtualIPSpec returns a deep copy of a VirtualIP spec.
func CloneVirtualIPSpec(spec v1alpha1.VirtualIPSpec) v1alpha1.VirtualIPSpec {
	return *spec.DeepCopy()
}

// CloneVirtualIP returns a deep copy of a stored VirtualIP.
func CloneVirtualIP(vip VirtualIP) VirtualIP {
	vip.Spec = CloneVirtualIPSpec(vip.Spec)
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
	return agent
}

// EffectiveClusterRef maps an empty clusterRef to the default cluster.
func EffectiveClusterRef(ref string) string {
	if ref == "" {
		return v1alpha1.DefaultLBClusterName
	}
	return ref
}
