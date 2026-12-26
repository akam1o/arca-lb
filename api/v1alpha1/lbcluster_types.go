package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DefaultLBClusterName is the cluster that owns VirtualIPs without an
	// explicit spec.clusterRef. Legacy VirtualIPs are mapped to this cluster.
	DefaultLBClusterName = "default"

	// AgentClusterCapabilityVersion is the minimum Agent version that scopes
	// VirtualIP processing to LBCluster membership. Multi-cluster activation is
	// blocked until every Agent reports this capability.
	AgentClusterCapabilityVersion = "0.15.0"
)

// LBClusterSpec defines node membership and placement policy for an LB cluster.
// Uniqueness and CIDR syntax are validated by the operator, webhook and Agent
// so the CRD schema stays within Kubernetes CEL cost budgets.
type LBClusterSpec struct {
	// TargetRef selects the DeploymentTarget for this LB cluster. When omitted,
	// the Operator maps the cluster to its configured Kubernetes target.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.targetRef is immutable"
	TargetRef string `json:"targetRef,omitempty"`

	// Nodes lists the Kubernetes node names that belong to this LB cluster.
	// Each node may belong to at most one LBCluster.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	Nodes []string `json:"nodes"`

	// AllowedNamespaces restricts VirtualIPs that may select this cluster.
	// Empty allows any namespace.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=256
	AllowedNamespaces []string `json:"allowedNamespaces,omitempty"`

	// VIPRanges restricts VirtualIP addresses that may select this cluster.
	// Each entry is an IPv4 or IPv6 CIDR prefix. Empty allows any address.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=256
	VIPRanges []string `json:"vipRanges,omitempty"`
}

// LBClusterNodeStatus reports readiness and Agent registration for one node.
type LBClusterNodeStatus struct {
	// Node is the Kubernetes node name.
	Node string `json:"node"`
	// Ready indicates the Kubernetes Node is Ready.
	Ready bool `json:"ready"`
	// AgentReady indicates a current cluster-capable Agent lease exists for the node.
	AgentReady bool `json:"agentReady"`
	// AgentVersion is the version reported by the node Agent.
	// +optional
	AgentVersion string `json:"agentVersion,omitempty"`
	// LastSeen is the most recent Agent registration time.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
}

// LBClusterStatus defines the observed state of an LBCluster.
type LBClusterStatus struct {
	// ObservedGeneration is the most recent generation observed by the operator.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Active indicates that the cluster is eligible to receive VirtualIPs.
	// Non-default clusters remain inactive until all Agents report cluster capability.
	// +optional
	Active bool `json:"active,omitempty"`

	// TotalNodes is the number of configured member nodes.
	// +optional
	TotalNodes int `json:"totalNodes,omitempty"`

	// ReadyNodes is the number of member nodes that are Ready and have a
	// current cluster-capable Agent registration.
	// +optional
	ReadyNodes int `json:"readyNodes,omitempty"`

	// VIPCount is the number of VirtualIPs placed in this cluster.
	// +optional
	VIPCount int `json:"vipCount,omitempty"`

	// FailedVIPCount is the number of placed VirtualIPs with placement or
	// readiness failures.
	// +optional
	FailedVIPCount int `json:"failedVIPCount,omitempty"`

	// NodeStatuses reports per-node readiness and Agent registration.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	// +listType=map
	// +listMapKey=node
	NodeStatuses []LBClusterNodeStatus `json:"nodeStatuses,omitempty"`

	// Conditions represent the latest available observations.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=lbc
// +kubebuilder:printcolumn:name="Active",type=boolean,JSONPath=`.status.active`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyNodes`
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.totalNodes`
// +kubebuilder:printcolumn:name="VIPs",type=integer,JSONPath=`.status.vipCount`
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failedVIPCount`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// LBCluster is a group of forwarding nodes with an isolated placement policy.
type LBCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   LBClusterSpec   `json:"spec"`
	Status LBClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// LBClusterList contains a list of LBCluster resources.
type LBClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LBCluster `json:"items"`
}
