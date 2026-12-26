package lbcluster

import (
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
)

const (
	// AgentLeaseNamePrefix prefixes the per-node Agent capability Lease.
	AgentLeaseNamePrefix = "arcalb-agent-"
	// AgentLeaseLabel is set on Agent capability Leases.
	AgentLeaseLabel = "app.kubernetes.io/name"
	// AgentLeaseLabelValue identifies Agent capability Leases.
	AgentLeaseLabelValue = "arca-lb-agent"
	// AnnotationAgentVersion records the reporting Agent version.
	AnnotationAgentVersion = "arca.io/agent-version"
	// AnnotationClusterCapable marks an Agent as cluster-scoped capable.
	AnnotationClusterCapable = "arca.io/cluster-capable"
	// AnnotationAgentID records the reporting Agent ID.
	AnnotationAgentID = "arca.io/agent-id"
	// AgentLeaseDuration is the Lease duration requested by Agents.
	AgentLeaseDuration = 30 * time.Second
	// AgentLeaseFreshness is how long a capability Lease is trusted.
	AgentLeaseFreshness = 60 * time.Second
	// AgentRegistrationInterval is how often Agents renew their Lease.
	AgentRegistrationInterval = 10 * time.Second
)

// AgentLeaseName returns the Lease name used for a node Agent.
func AgentLeaseName(node string) string {
	return AgentLeaseNamePrefix + node
}

// AgentLeaseLabels returns labels applied to Agent registration Leases.
func AgentLeaseLabels() map[string]string {
	return map[string]string{
		AgentLeaseLabel: AgentLeaseLabelValue,
	}
}

// AgentCapableVersion reports whether a version supports cluster scoping.
// The capability annotation is authoritative; this helper is for diagnostics.
func AgentCapableVersion(version string) bool {
	return version >= v1alpha1.AgentClusterCapabilityVersion
}
