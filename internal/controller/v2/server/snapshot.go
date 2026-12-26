package server

import (
	"context"
	"fmt"
	"sort"

	"github.com/akam1o/arca-lb/internal/controller/store"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
)

type snapshotData struct {
	Revision int64
	Target   store.DeploymentTarget
	Cluster  store.LBCluster
	VIPs     []store.VirtualIP
}

func loadClusterSnapshot(ctx context.Context, st store.Store, clusterRef string) (*snapshotData, error) {
	if clusterRef == "" {
		return nil, fmt.Errorf("clusterRef is required")
	}
	cluster, err := st.GetCluster(ctx, clusterRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read LBCluster %q: %w", clusterRef, err)
	}
	target, err := st.GetTarget(ctx, cluster.TargetRef)
	if err != nil {
		return nil, fmt.Errorf("failed to read deployment target %q: %w", cluster.TargetRef, err)
	}
	for attempt := 0; attempt < 3; attempt++ {
		revBefore, err := st.GetRevision(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to read revision: %w", err)
		}
		allVIPs, err := st.ListVIPs(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list VirtualIPs: %w", err)
		}
		revAfter, err := st.GetRevision(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to read revision: %w", err)
		}
		if revBefore != revAfter {
			continue
		}
		vips := make([]store.VirtualIP, 0)
		for _, vip := range allVIPs {
			if store.EffectiveClusterRef(vip.ClusterRef) == clusterRef {
				vips = append(vips, vip)
			}
		}
		sort.Slice(vips, func(i, j int) bool {
			if vips[i].Namespace != vips[j].Namespace {
				return vips[i].Namespace < vips[j].Namespace
			}
			return vips[i].Name < vips[j].Name
		})
		return &snapshotData{Revision: revAfter, Target: *target, Cluster: *cluster, VIPs: vips}, nil
	}
	return nil, fmt.Errorf("configuration revision changed while reading snapshot")
}

func snapshotDataToProto(data *snapshotData, agentUUID, nodeName string) *pb.ConfigSnapshot {
	out := &pb.ConfigSnapshot{
		Revision:  data.Revision,
		Target:    targetToProto(data.Target),
		Cluster:   clusterToProto(data.Cluster),
		AgentUuid: agentUUID,
		NodeName:  nodeName,
	}
	for _, vip := range data.VIPs {
		out.Vips = append(out.Vips, vipToProto(vip))
	}
	return out
}

func loadAgentSnapshot(ctx context.Context, st store.Store, reg *store.AgentRegistration) (*snapshotData, error) {
	if reg == nil {
		return nil, fmt.Errorf("agent registration is required")
	}
	data, err := loadClusterSnapshot(ctx, st, reg.ClusterRef)
	if err != nil {
		return nil, err
	}
	if data.Cluster.TargetRef != reg.TargetRef {
		return nil, fmt.Errorf("agent target %q does not match cluster target %q", reg.TargetRef, data.Cluster.TargetRef)
	}
	if !containsString(data.Cluster.Nodes, reg.NodeName) {
		return nil, fmt.Errorf("agent node %q is not a member of cluster %q", reg.NodeName, data.Cluster.Name)
	}
	return data, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
