package server

import (
	"context"
	"errors"
	"sort"

	"github.com/akam1o/arca-lb/internal/controller/store"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
)

// buildDelta builds a cluster-scoped delta between baseRevision and
// targetRevision from committed change history. fallback is true when history
// is missing or a cluster/target policy changed, requiring a full snapshot.
func buildDelta(ctx context.Context, st store.Store, clusterRef string, baseRevision, targetRevision int64) (*pb.ConfigDelta, bool, error) {
	if baseRevision > targetRevision {
		return nil, true, nil
	}
	delta := &pb.ConfigDelta{BaseRevision: baseRevision, Revision: targetRevision}
	if baseRevision == targetRevision {
		return delta, false, nil
	}
	records, err := store.ChangesSince(ctx, st, baseRevision, 100)
	if err != nil {
		if errors.Is(err, store.ErrHistoryLost) {
			return nil, true, nil
		}
		return nil, false, err
	}
	expected := baseRevision + 1
	upserts := make(map[store.VIPKey]*pb.VirtualIPConfig)
	deletes := make(map[store.VIPKey]bool)
	for i := range records {
		record := &records[i]
		if record.Revision > targetRevision {
			break
		}
		if record.Revision != expected {
			return nil, true, nil
		}
		expected++
		changes := record.Changes
		if changes.ForceSnapshot {
			return nil, true, nil
		}
		if len(changes.TargetsPut) > 0 || len(changes.TargetsDelete) > 0 ||
			len(changes.ClustersPut) > 0 || len(changes.ClustersDelete) > 0 {
			return nil, true, nil
		}
		for _, vip := range changes.VIPsPut {
			if store.EffectiveClusterRef(vip.ClusterRef) != clusterRef {
				continue
			}
			key := store.VIPKey{Namespace: vip.Namespace, Name: vip.Name}
			upserts[key] = vipToProto(vip)
			delete(deletes, key)
		}
		for _, key := range changes.VIPsDelete {
			if key.ClusterRef == "" {
				// Old history without cluster ownership cannot be filtered safely.
				return nil, true, nil
			}
			if key.ClusterRef != clusterRef {
				continue
			}
			plainKey := store.VIPKey{Namespace: key.Namespace, Name: key.Name}
			delete(upserts, plainKey)
			deletes[plainKey] = true
		}
	}
	if expected != targetRevision+1 {
		return nil, true, nil
	}
	upsertKeys := make([]store.VIPKey, 0, len(upserts))
	for key := range upserts {
		upsertKeys = append(upsertKeys, key)
	}
	sort.Slice(upsertKeys, func(i, j int) bool {
		if upsertKeys[i].Namespace != upsertKeys[j].Namespace {
			return upsertKeys[i].Namespace < upsertKeys[j].Namespace
		}
		return upsertKeys[i].Name < upsertKeys[j].Name
	})
	for _, key := range upsertKeys {
		delta.UpsertVips = append(delta.UpsertVips, upserts[key])
	}
	deleteKeys := make([]store.VIPKey, 0, len(deletes))
	for key := range deletes {
		deleteKeys = append(deleteKeys, key)
	}
	sort.Slice(deleteKeys, func(i, j int) bool {
		if deleteKeys[i].Namespace != deleteKeys[j].Namespace {
			return deleteKeys[i].Namespace < deleteKeys[j].Namespace
		}
		return deleteKeys[i].Name < deleteKeys[j].Name
	})
	for _, key := range deleteKeys {
		delta.DeleteVips = append(delta.DeleteVips, &pb.VirtualIPRef{Namespace: key.Namespace, Name: key.Name})
	}
	return delta, false, nil
}
