// Package lbcluster implements LBCluster placement, membership and activation
// policy shared by the operator, admission webhook and agent.
package lbcluster

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// ConditionActive reports whether a cluster is eligible to receive VirtualIPs.
	ConditionActive = "Active"
	// ConditionAllAgentsUpgraded reports whether every Agent reports the
	// cluster-capability version required before multi-cluster activation.
	ConditionAllAgentsUpgraded = "AllAgentsUpgraded"
	// ConditionNodesReady reports whether member nodes are Ready and registered.
	ConditionNodesReady = "NodesReady"

	ReasonActive               = "Active"
	ReasonDefaultCluster       = "DefaultCluster"
	ReasonAgentsNotUpgraded    = "AgentsNotUpgraded"
	ReasonNodeOverlap          = "NodeOverlap"
	ReasonInvalidSpec          = "InvalidSpec"
	ReasonNoNodes              = "NoNodes"
	ReasonNodesReady           = "NodesReady"
	ReasonNodesNotReady        = "NodesNotReady"
	ReasonUnknownCluster       = "UnknownCluster"
	ReasonNamespaceNotAllowed  = "NamespaceNotAllowed"
	ReasonAddressOutOfRange    = "AddressOutOfRange"
	ReasonAddressConflict      = "AddressConflict"
	ReasonClusterInactive      = "ClusterInactive"
	ReasonClusterSpecInvalid   = "ClusterSpecInvalid"
	ReasonPlacementValid       = "PlacementValid"
	ReasonDeleting             = "ClusterDeleting"
	ReasonNodeMembershipChange = "NodeMembershipChange"
)

// EffectiveName returns the LBCluster name a VirtualIP belongs to. Legacy VIPs
// without spec.clusterRef belong to the default cluster.
func EffectiveName(vip *v1alpha1.VirtualIP) string {
	if vip == nil || vip.Spec.ClusterRef == "" {
		return v1alpha1.DefaultLBClusterName
	}
	return vip.Spec.ClusterRef
}

// ValidateSpec validates LBCluster spec fields that are not fully covered by
// CRD schema validation.
func ValidateSpec(spec *v1alpha1.LBClusterSpec) error {
	if spec == nil {
		return fmt.Errorf("spec is nil")
	}
	if len(spec.Nodes) == 0 {
		return fmt.Errorf("spec.nodes must contain at least one node")
	}
	seenNodes := make(map[string]struct{}, len(spec.Nodes))
	for i, node := range spec.Nodes {
		if strings.TrimSpace(node) == "" {
			return fmt.Errorf("spec.nodes[%d] must not be empty", i)
		}
		if errs := validation.IsDNS1123Subdomain(node); len(errs) > 0 {
			return fmt.Errorf("spec.nodes[%d] %q is not a valid node name: %s", i, node, strings.Join(errs, "; "))
		}
		if _, ok := seenNodes[node]; ok {
			return fmt.Errorf("spec.nodes[%d] %q is duplicated", i, node)
		}
		seenNodes[node] = struct{}{}
	}
	seenNamespaces := make(map[string]struct{}, len(spec.AllowedNamespaces))
	for i, namespace := range spec.AllowedNamespaces {
		if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
			return fmt.Errorf("spec.allowedNamespaces[%d] %q is not a valid namespace: %s", i, namespace, strings.Join(errs, "; "))
		}
		if _, ok := seenNamespaces[namespace]; ok {
			return fmt.Errorf("spec.allowedNamespaces[%d] %q is duplicated", i, namespace)
		}
		seenNamespaces[namespace] = struct{}{}
	}
	seenRanges := make(map[string]struct{}, len(spec.VIPRanges))
	for i, raw := range spec.VIPRanges {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return fmt.Errorf("spec.vipRanges[%d] %q is not a valid CIDR prefix", i, raw)
		}
		canonical := prefix.Masked().String()
		if _, ok := seenRanges[canonical]; ok {
			return fmt.Errorf("spec.vipRanges[%d] %q is duplicated", i, raw)
		}
		seenRanges[canonical] = struct{}{}
	}
	return nil
}

// OverlappingClusters returns cluster names involved in duplicate node
// membership. A node may belong to at most one LBCluster per DeploymentTarget;
// different targets may reuse the same node names (for example lb01 in two
// independent Kubernetes clusters).
func OverlappingClusters(clusters []v1alpha1.LBCluster) map[string]string {
	type nodeKey struct {
		target string
		node   string
	}
	nodes := make(map[nodeKey][]string)
	for i := range clusters {
		cluster := &clusters[i]
		for _, node := range cluster.Spec.Nodes {
			key := nodeKey{target: cluster.Spec.TargetRef, node: node}
			nodes[key] = append(nodes[key], cluster.Name)
		}
	}
	conflicts := make(map[string]map[string]struct{})
	for key, owners := range nodes {
		if len(owners) < 2 {
			continue
		}
		sorted := append([]string(nil), owners...)
		sort.Strings(sorted)
		for _, owner := range sorted {
			if conflicts[owner] == nil {
				conflicts[owner] = make(map[string]struct{})
			}
			for _, peer := range sorted {
				if peer != owner {
					conflicts[owner][peer] = struct{}{}
				}
			}
			_ = key
		}
	}
	out := make(map[string]string, len(conflicts))
	for cluster, peers := range conflicts {
		names := make([]string, 0, len(peers))
		for peer := range peers {
			names = append(names, peer)
		}
		sort.Strings(names)
		out[cluster] = fmt.Sprintf("node membership overlaps with cluster(s) %s", strings.Join(names, ", "))
	}
	return out
}

// FindCluster returns the named LBCluster, if present.
func FindCluster(clusters []v1alpha1.LBCluster, name string) *v1alpha1.LBCluster {
	for i := range clusters {
		if clusters[i].Name == name {
			return &clusters[i]
		}
	}
	return nil
}

// NodeCluster returns the LBCluster that owns node. If a node belongs to more
// than one explicit LBCluster, ok is false. When no explicit default LBCluster
// exists, nodes not claimed by another cluster belong to the implicit default
// cluster. When an explicit default LBCluster exists, unlisted nodes belong to
// no cluster.
func NodeCluster(clusters []v1alpha1.LBCluster, node string) (string, bool) {
	owners := make([]string, 0, 1)
	explicitDefault := false
	for i := range clusters {
		cluster := &clusters[i]
		if cluster.Name == v1alpha1.DefaultLBClusterName {
			explicitDefault = true
		}
		for _, member := range cluster.Spec.Nodes {
			if member == node {
				owners = append(owners, cluster.Name)
				break
			}
		}
	}
	if len(owners) > 1 {
		return "", false
	}
	if len(owners) == 1 {
		return owners[0], true
	}
	if explicitDefault {
		return "", false
	}
	return v1alpha1.DefaultLBClusterName, true
}

// ClusterNodes returns the node set allowed to own VIPs for clusterName.
// allNodes is used to compute the implicit default cluster membership.
func ClusterNodes(clusters []v1alpha1.LBCluster, clusterName string, allNodes []string) map[string]struct{} {
	if cluster := FindCluster(clusters, clusterName); cluster != nil {
		out := make(map[string]struct{}, len(cluster.Spec.Nodes))
		for _, node := range cluster.Spec.Nodes {
			out[node] = struct{}{}
		}
		return out
	}
	if clusterName != v1alpha1.DefaultLBClusterName {
		return map[string]struct{}{}
	}
	claimed := make(map[string]struct{})
	for i := range clusters {
		for _, node := range clusters[i].Spec.Nodes {
			claimed[node] = struct{}{}
		}
	}
	out := make(map[string]struct{})
	for _, node := range allNodes {
		if _, ok := claimed[node]; !ok {
			out[node] = struct{}{}
		}
	}
	return out
}

// ClusterActive reports whether cluster may receive VirtualIPs. The implicit
// default cluster and an explicit default cluster are always active for legacy
// compatibility; other clusters require status Active.
func ClusterActive(cluster *v1alpha1.LBCluster) bool {
	if cluster == nil {
		return true
	}
	if cluster.Name == v1alpha1.DefaultLBClusterName {
		return true
	}
	if cluster.Status.Active {
		return true
	}
	cond := meta.FindStatusCondition(cluster.Status.Conditions, ConditionActive)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

// Placement describes whether a VirtualIP may be placed in its selected cluster.
type Placement struct {
	Cluster string
	Valid   bool
	Reason  string
	Message string
}

// EvaluatePlacement validates cluster reference, namespace, VIP range, node
// overlap and cross-cluster address conflicts. requireActive rejects VIPs whose
// non-default cluster is not yet activated.
func EvaluatePlacement(vip *v1alpha1.VirtualIP, clusters []v1alpha1.LBCluster, allVIPs []v1alpha1.VirtualIP, requireActive bool) Placement {
	clusterName := EffectiveName(vip)
	placement := Placement{Cluster: clusterName, Valid: true, Reason: ReasonPlacementValid, Message: "placement is valid"}

	cluster := FindCluster(clusters, clusterName)
	if cluster == nil && clusterName != v1alpha1.DefaultLBClusterName {
		placement.Valid = false
		placement.Reason = ReasonUnknownCluster
		placement.Message = fmt.Sprintf("LBCluster %q does not exist", clusterName)
		return placement
	}
	if cluster != nil {
		if err := ValidateSpec(&cluster.Spec); err != nil {
			placement.Valid = false
			placement.Reason = ReasonClusterSpecInvalid
			placement.Message = fmt.Sprintf("LBCluster %q is invalid: %v", clusterName, err)
			return placement
		}
		if reason, overlap := OverlappingClusters(clusters)[clusterName]; overlap {
			placement.Valid = false
			placement.Reason = ReasonNodeOverlap
			placement.Message = fmt.Sprintf("LBCluster %q is invalid: %s", clusterName, reason)
			return placement
		}
		if len(cluster.Spec.AllowedNamespaces) > 0 && !containsString(cluster.Spec.AllowedNamespaces, vip.Namespace) {
			placement.Valid = false
			placement.Reason = ReasonNamespaceNotAllowed
			placement.Message = fmt.Sprintf("namespace %q is not allowed by LBCluster %q", vip.Namespace, clusterName)
			return placement
		}
		if len(cluster.Spec.VIPRanges) > 0 && !addressInRanges(vip.Spec.Address, cluster.Spec.VIPRanges) {
			placement.Valid = false
			placement.Reason = ReasonAddressOutOfRange
			placement.Message = fmt.Sprintf("address %q is outside the VIP ranges of LBCluster %q", vip.Spec.Address, clusterName)
			return placement
		}
		if requireActive && clusterName != v1alpha1.DefaultLBClusterName && !ClusterActive(cluster) {
			placement.Valid = false
			placement.Reason = ReasonClusterInactive
			placement.Message = fmt.Sprintf("LBCluster %q is not active yet", clusterName)
			return placement
		}
	}

	for i := range allVIPs {
		other := &allVIPs[i]
		if other == nil || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if other.Namespace == vip.Namespace && other.Name == vip.Name {
			continue
		}
		if other.Spec.Address != vip.Spec.Address {
			continue
		}
		otherCluster := EffectiveName(other)
		if otherCluster != clusterName {
			placement.Valid = false
			placement.Reason = ReasonAddressConflict
			placement.Message = fmt.Sprintf("address %q is already used by %s/%s in LBCluster %q", vip.Spec.Address, other.Namespace, other.Name, otherCluster)
			return placement
		}
	}

	return placement
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func addressInRanges(address string, ranges []string) bool {
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	for _, raw := range ranges {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			continue
		}
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
