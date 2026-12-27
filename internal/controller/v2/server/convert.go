package server

import (
	"fmt"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
)

func targetToProto(target store.DeploymentTarget) *pb.DeploymentTarget {
	return &pb.DeploymentTarget{
		Name:   target.Name,
		Type:   targetTypeToProto(target.Type),
		Region: target.Region,
		Owner:  target.Owner,
	}
}

func targetTypeToProto(targetType store.TargetType) pb.DeploymentTargetType {
	switch targetType {
	case store.TargetTypeKubernetes:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES
	case store.TargetTypeBareMetal:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL
	case store.TargetTypeVM:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM
	default:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_UNSPECIFIED
	}
}

func targetTypeFromProto(targetType pb.DeploymentTargetType) (store.TargetType, error) {
	switch targetType {
	case pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES:
		return store.TargetTypeKubernetes, nil
	case pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL:
		return store.TargetTypeBareMetal, nil
	case pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM:
		return store.TargetTypeVM, nil
	default:
		return "", fmt.Errorf("unsupported deployment target type %v", targetType)
	}
}

func targetFromProto(target *pb.DeploymentTarget) (store.DeploymentTarget, error) {
	if target == nil {
		return store.DeploymentTarget{}, fmt.Errorf("target is required")
	}
	targetType, err := targetTypeFromProto(target.Type)
	if err != nil {
		return store.DeploymentTarget{}, err
	}
	if target.Name == "" {
		return store.DeploymentTarget{}, fmt.Errorf("target.name is required")
	}
	return store.DeploymentTarget{Name: target.Name, Type: targetType, Region: target.Region, Owner: target.Owner}, nil
}

func clusterToProto(cluster store.LBCluster) *pb.LBClusterConfig {
	return &pb.LBClusterConfig{
		Name:              cluster.Name,
		TargetRef:         cluster.TargetRef,
		Nodes:             append([]string(nil), cluster.Nodes...),
		AllowedNamespaces: append([]string(nil), cluster.AllowedNamespaces...),
		VipRanges:         append([]string(nil), cluster.VIPRanges...),
		Active:            cluster.Active,
		Owner:             cluster.Owner,
	}
}

func clusterFromProto(cluster *pb.LBClusterConfig) (store.LBCluster, error) {
	if cluster == nil {
		return store.LBCluster{}, fmt.Errorf("cluster is required")
	}
	if cluster.Name == "" {
		return store.LBCluster{}, fmt.Errorf("cluster.name is required")
	}
	spec := v1alpha1.LBClusterSpec{
		Nodes:             append([]string(nil), cluster.Nodes...),
		AllowedNamespaces: append([]string(nil), cluster.AllowedNamespaces...),
		VIPRanges:         append([]string(nil), cluster.VipRanges...),
	}
	if err := lbcluster.ValidateSpec(&spec); err != nil {
		return store.LBCluster{}, fmt.Errorf("cluster %q: %w", cluster.Name, err)
	}
	return store.LBCluster{
		Name:              cluster.Name,
		TargetRef:         cluster.TargetRef,
		Nodes:             append([]string(nil), cluster.Nodes...),
		AllowedNamespaces: append([]string(nil), cluster.AllowedNamespaces...),
		VIPRanges:         append([]string(nil), cluster.VipRanges...),
		Active:            cluster.Active,
		Owner:             cluster.Owner,
	}, nil
}

func vipToProto(vip store.VirtualIP) *pb.VirtualIPConfig {
	out := &pb.VirtualIPConfig{
		Namespace:   vip.Namespace,
		Name:        vip.Name,
		ClusterRef:  store.EffectiveClusterRef(vip.ClusterRef),
		Owner:       vip.Owner,
		Address:     vip.Spec.Address,
		Port:        int32(vip.Spec.Port),
		Protocol:    string(vip.Spec.Protocol),
		EncapType:   string(vip.Spec.EncapType),
		Annotations: cloneStringMap(vip.Annotations),
	}
	if vip.Spec.DSCP != nil {
		dscp := uint32(*vip.Spec.DSCP)
		out.Dscp = &dscp
	}
	for _, be := range vip.Spec.Backends {
		out.Backends = append(out.Backends, &pb.BackendConfig{
			Address:        be.Address,
			MonitorAddress: be.MonitorAddress,
			Weight:         int32(be.Weight),
		})
	}
	if hc := vip.Spec.HealthCheck; hc != nil {
		out.HealthCheck = &pb.HealthCheckConfig{
			Type:            string(hc.Type),
			IntervalSeconds: int32(hc.IntervalSeconds),
			TimeoutSeconds:  int32(hc.TimeoutSeconds),
			RiseCount:       int32(hc.RiseCount),
			FallCount:       int32(hc.FallCount),
		}
		if hc.HTTP != nil {
			out.HealthCheck.Http = &pb.HTTPHealthCheckConfig{
				Port:          int32(hc.HTTP.Port),
				Path:          hc.HTTP.Path,
				Method:        hc.HTTP.Method,
				Host:          hc.HTTP.Host,
				Headers:       hc.HTTP.Headers,
				ExpectedCodes: int32Slice(hc.HTTP.ExpectedCodes),
				SkipTlsVerify: hc.HTTP.SkipTLSVerify,
			}
		}
		if hc.TCP != nil {
			out.HealthCheck.Tcp = &pb.TCPHealthCheckConfig{
				Port:             int32(hc.TCP.Port),
				Send:             hc.TCP.Send,
				ExpectedResponse: hc.TCP.ExpectedResponse,
			}
		}
	}
	return out
}

func vipFromProto(vip *pb.VirtualIPConfig) (store.VirtualIP, error) {
	if vip == nil {
		return store.VirtualIP{}, fmt.Errorf("vip is required")
	}
	if vip.Namespace == "" || vip.Name == "" {
		return store.VirtualIP{}, fmt.Errorf("vip namespace and name are required")
	}
	clusterRef := vip.ClusterRef
	if clusterRef == "" {
		clusterRef = v1alpha1.DefaultLBClusterName
	}
	spec := v1alpha1.VirtualIPSpec{
		ClusterRef: clusterRef,
		Address:    vip.Address,
		Port:       int(vip.Port),
		Protocol:   v1alpha1.Protocol(vip.Protocol),
		EncapType:  v1alpha1.EncapType(vip.EncapType),
	}
	if vip.Dscp != nil {
		dscp := uint8(*vip.Dscp)
		spec.DSCP = &dscp
	}
	for _, be := range vip.Backends {
		spec.Backends = append(spec.Backends, v1alpha1.BackendSpec{
			Address:        be.Address,
			MonitorAddress: be.MonitorAddress,
			Weight:         int(be.Weight),
		})
	}
	if hc := vip.HealthCheck; hc != nil {
		spec.HealthCheck = &v1alpha1.HealthCheckSpec{
			Type:            v1alpha1.HCType(hc.Type),
			IntervalSeconds: int(hc.IntervalSeconds),
			TimeoutSeconds:  int(hc.TimeoutSeconds),
			RiseCount:       int(hc.RiseCount),
			FallCount:       int(hc.FallCount),
		}
		if hc.Http != nil {
			spec.HealthCheck.HTTP = &v1alpha1.HTTPHealthCheck{
				Port:          int(hc.Http.Port),
				Path:          hc.Http.Path,
				Method:        hc.Http.Method,
				Host:          hc.Http.Host,
				Headers:       hc.Http.Headers,
				ExpectedCodes: intSlice(hc.Http.ExpectedCodes),
				SkipTLSVerify: hc.Http.SkipTlsVerify,
			}
		}
		if hc.Tcp != nil {
			spec.HealthCheck.TCP = &v1alpha1.TCPHealthCheck{
				Port:             int(hc.Tcp.Port),
				Send:             hc.Tcp.Send,
				ExpectedResponse: hc.Tcp.ExpectedResponse,
			}
		}
	}
	if err := vipvalidation.ValidateSpec(&spec); err != nil {
		return store.VirtualIP{}, fmt.Errorf("vip %s/%s: %w", vip.Namespace, vip.Name, err)
	}
	return store.VirtualIP{
		Namespace:   vip.Namespace,
		Name:        vip.Name,
		ClusterRef:  clusterRef,
		Owner:       vip.Owner,
		Annotations: cloneStringMap(vip.Annotations),
		Spec:        spec,
	}, nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func agentToProto(agent store.AgentRegistration) *pb.AgentRegistration {
	out := &pb.AgentRegistration{
		AgentUuid:           agent.AgentUUID,
		TargetRef:           agent.TargetRef,
		ClusterRef:          agent.ClusterRef,
		NodeName:            agent.NodeName,
		AuthIdentity:        agent.AuthIdentity,
		Version:             agent.Version,
		Capabilities:        append([]string(nil), agent.Capabilities...),
		CertFingerprint:     agent.CertFingerprint,
		Revoked:             agent.Revoked,
		RevocationReason:    agent.RevocationReason,
		RevokedFingerprints: append([]string(nil), agent.RevokedFingerprints...),
	}
	if agent.RevokedAt != nil && !agent.RevokedAt.IsZero() {
		out.RevokedAtUnixNano = agent.RevokedAt.UnixNano()
	}
	return out
}

func agentFromProto(agent *pb.AgentRegistration) (store.AgentRegistration, error) {
	if agent == nil {
		return store.AgentRegistration{}, fmt.Errorf("agent is required")
	}
	if agent.AgentUuid == "" || agent.TargetRef == "" || agent.ClusterRef == "" || agent.NodeName == "" || agent.AuthIdentity == "" {
		return store.AgentRegistration{}, fmt.Errorf("agent uuid, targetRef, clusterRef, nodeName and authIdentity are required")
	}
	out := store.AgentRegistration{
		AgentUUID:           agent.AgentUuid,
		TargetRef:           agent.TargetRef,
		ClusterRef:          agent.ClusterRef,
		NodeName:            agent.NodeName,
		AuthIdentity:        agent.AuthIdentity,
		Version:             agent.Version,
		Capabilities:        append([]string(nil), agent.Capabilities...),
		CertFingerprint:     agent.CertFingerprint,
		Revoked:             agent.Revoked,
		RevocationReason:    agent.RevocationReason,
		RevokedFingerprints: append([]string(nil), agent.RevokedFingerprints...),
	}
	if agent.RevokedAtUnixNano > 0 {
		t := time.Unix(0, agent.RevokedAtUnixNano).UTC()
		out.RevokedAt = &t
	}
	return out, nil
}

func (s *Server) reportToProto(report store.AgentReport) *pb.AgentReport {
	status := pb.ApplyStatus_APPLY_STATUS_UNSPECIFIED
	switch report.Status {
	case store.ApplyStatusApplied:
		status = pb.ApplyStatus_APPLY_STATUS_APPLIED
	case store.ApplyStatusFailed:
		status = pb.ApplyStatus_APPLY_STATUS_FAILED
	}
	now := time.Now().UTC()
	ageSeconds := int64(0)
	fresh := false
	if !report.LastHeartbeat.IsZero() {
		age := now.Sub(report.LastHeartbeat)
		if age < 0 {
			age = 0
		}
		ageSeconds = int64(age / time.Second)
		fresh = age <= s.statusFreshness
	}
	lastSyncNano := int64(0)
	if !report.LastSync.IsZero() {
		lastSyncNano = report.LastSync.UnixNano()
	}
	return &pb.AgentReport{
		AgentUuid:             report.AgentUUID,
		Revision:              report.Revision,
		Status:                status,
		Error:                 report.Error,
		LastHeartbeatUnixNano: report.LastHeartbeat.UnixNano(),
		LastSyncUnixNano:      lastSyncNano,
		Fresh:                 fresh,
		StatusAgeSeconds:      ageSeconds,
	}
}

func int32Slice(values []int) []int32 {
	out := make([]int32, 0, len(values))
	for _, value := range values {
		out = append(out, int32(value))
	}
	return out
}

func intSlice(values []int32) []int {
	out := make([]int, 0, len(values))
	for _, value := range values {
		out = append(out, int(value))
	}
	return out
}
