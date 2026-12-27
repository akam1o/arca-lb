// Package testsuite runs the shared Controller storage conformance tests on
// every backend (memory, etcd, MySQL, PostgreSQL).
package testsuite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
)

// Factory returns a fresh empty Store and registers cleanup.
type Factory func(t *testing.T) store.Store

func sampleVIP(namespace, name, address, clusterRef, owner string) store.VirtualIP {
	return store.VirtualIP{
		Namespace: namespace, Name: name, ClusterRef: clusterRef, Owner: owner,
		Spec: v1alpha1.VirtualIPSpec{
			ClusterRef: clusterRef, Address: address, Port: 80, Protocol: v1alpha1.ProtocolTCP,
			EncapType: v1alpha1.EncapTypeGRE4, Backends: []v1alpha1.BackendSpec{{Address: "10.0.0.1", Weight: 1}},
		},
	}
}

func int64Ptr(v int64) *int64 { return &v }

// Run executes all shared conformance tests against the factory.
func Run(t *testing.T, newStore Factory) {
	t.Helper()
	t.Run("ImportIdempotencyOwnershipAndReports", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		target := store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes, Region: "tokyo"}
		clusters := []store.LBCluster{{Name: "public", TargetRef: "k8s-a", Nodes: []string{"lb1", "lb2"}}}
		vips := []store.VirtualIP{sampleVIP("default", "web", "10.80.0.100", "public", "")}

		first, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
		if err != nil {
			t.Fatalf("ImportSnapshot first: %v", err)
		}
		if !first.Changed || first.Revision != 1 {
			t.Fatalf("first import = %+v, want changed revision 1", first)
		}
		second, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
		if err != nil {
			t.Fatalf("ImportSnapshot second: %v", err)
		}
		if second.Changed || second.Revision != 1 {
			t.Fatalf("second import = %+v, want idempotent revision 1", second)
		}
		gotVIP, err := st.GetVIP(ctx, "default", "web")
		if err != nil || gotVIP.Owner != "kubernetes" || gotVIP.ClusterRef != "public" || gotVIP.Spec.Address != "10.80.0.100" {
			t.Fatalf("imported VIP = %+v err=%v", gotVIP, err)
		}
		foreign := sampleVIP("default", "foreign", "10.80.0.101", "public", "octavia")
		if _, err := store.UpsertVIP(ctx, st, foreign); err != nil {
			t.Fatalf("UpsertVIP foreign: %v", err)
		}
		third, err := store.ImportSnapshot(ctx, st, "kubernetes", target, clusters, vips, true)
		if err != nil {
			t.Fatalf("ImportSnapshot with foreign: %v", err)
		}
		if third.Changed || third.Revision != 2 {
			t.Fatalf("import with foreign = %+v, want unchanged revision 2", third)
		}
		if _, err := st.GetVIP(ctx, "default", "foreign"); err != nil {
			t.Fatalf("foreign VIP was pruned: %v", err)
		}

		// Agent registration and report updates do not advance config revision.
		agent := store.AgentRegistration{AgentUUID: "11111111-1111-1111-1111-111111111111", TargetRef: "k8s-a", ClusterRef: "public", NodeName: "lb1", AuthIdentity: "spiffe://arca/agent/lb1"}
		agentResult, err := store.UpsertAgent(ctx, st, agent)
		if err != nil || agentResult.Revision != 2 {
			t.Fatalf("UpsertAgent = %+v err=%v, want revision 2", agentResult, err)
		}
		reportResult, err := store.PutAgentReport(ctx, st, store.AgentReport{AgentUUID: agent.AgentUUID, Revision: 2, Status: store.ApplyStatusApplied})
		if err != nil || reportResult.Revision != 2 {
			t.Fatalf("PutAgentReport = %+v err=%v, want revision 2", reportResult, err)
		}
		report, err := st.GetAgentReport(ctx, agent.AgentUUID)
		if err != nil || report.Status != store.ApplyStatusApplied || report.Revision != 2 {
			t.Fatalf("GetAgentReport = %+v err=%v", report, err)
		}
	})

	t.Run("CompareAndSwapAndFailedBatchAtomicity", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes}); err != nil {
			t.Fatalf("setup target: %v", err)
		}
		// Two conflicting writes both expect revision 1: exactly one succeeds.
		start := make(chan struct{})
		type outcome struct {
			vip store.VirtualIP
			err error
		}
		results := make(chan outcome, 2)
		vipA := sampleVIP("default", "web", "10.80.0.100", "public", "kubernetes")
		vipB := sampleVIP("default", "web", "10.80.0.101", "public", "kubernetes")
		go func() {
			<-start
			_, err := st.Commit(ctx, store.ChangeSet{ExpectedRevision: int64Ptr(1), VIPsPut: []store.VirtualIP{vipA}})
			results <- outcome{vip: vipA, err: err}
		}()
		go func() {
			<-start
			_, err := st.Commit(ctx, store.ChangeSet{ExpectedRevision: int64Ptr(1), VIPsPut: []store.VirtualIP{vipB}})
			results <- outcome{vip: vipB, err: err}
		}()
		close(start)
		var winner store.VirtualIP
		successes := 0
		conflicts := 0
		for i := 0; i < 2; i++ {
			res := <-results
			if res.err == nil {
				successes++
				winner = res.vip
			} else if errors.Is(res.err, store.ErrConflict) {
				conflicts++
			} else {
				t.Fatalf("unexpected CAS error: %v", res.err)
			}
		}
		if successes != 1 || conflicts != 1 {
			t.Fatalf("CAS outcomes successes=%d conflicts=%d, want 1/1", successes, conflicts)
		}
		rev, err := st.GetRevision(ctx)
		if err != nil || rev != 2 {
			t.Fatalf("revision after CAS = %d err=%v, want 2", rev, err)
		}
		got, err := st.GetVIP(ctx, "default", "web")
		if err != nil || got.Spec.Address != winner.Spec.Address {
			t.Fatalf("stored VIP = %+v err=%v, want winner %s", got, err, winner.Spec.Address)
		}

		// Invalid batch must not apply any partial mutation.
		bad := store.ChangeSet{
			TargetsPut: []store.DeploymentTarget{{Name: "should-not-exist", Type: store.TargetTypeVM}},
			VIPsPut:    []store.VirtualIP{{Namespace: "default", Name: "", Spec: v1alpha1.VirtualIPSpec{Address: "10.0.0.1"}}},
		}
		if _, err := st.Commit(ctx, bad); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("invalid batch error = %v, want ErrInvalidInput", err)
		}
		revAfterBad, _ := st.GetRevision(ctx)
		if revAfterBad != 2 {
			t.Fatalf("revision after failed batch = %d, want 2", revAfterBad)
		}
		if _, err := st.GetTarget(ctx, "should-not-exist"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("failed batch applied partial target: err=%v", err)
		}
	})

	t.Run("IdempotencyReturnsOriginalRevisionAndRejectsKeyReuse", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		changes := store.ChangeSet{
			IdempotencyKey: "request-1",
			TargetsPut:     []store.DeploymentTarget{{Name: "k8s-a", Type: store.TargetTypeKubernetes}},
		}
		first, err := st.Commit(ctx, changes)
		if err != nil || !first.Changed || first.Revision != 1 || first.Idempotent {
			t.Fatalf("first idempotent commit = %+v err=%v", first, err)
		}
		replay, err := st.Commit(ctx, changes)
		if err != nil || replay.Changed || replay.Revision != 1 || !replay.Idempotent {
			t.Fatalf("replayed commit = %+v err=%v, want revision 1 idempotent", replay, err)
		}
		rev, _ := st.GetRevision(ctx)
		if rev != 1 {
			t.Fatalf("revision after replay = %d, want 1", rev)
		}
		conflicting := changes
		conflicting.TargetsPut = []store.DeploymentTarget{{Name: "k8s-b", Type: store.TargetTypeKubernetes}}
		if _, err := st.Commit(ctx, conflicting); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("idempotency key reuse error = %v, want ErrConflict", err)
		}
		if _, err := st.GetTarget(ctx, "k8s-b"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("conflicting idempotent request was applied: err=%v", err)
		}
	})

	t.Run("HistoryPaginationNotificationsAndResyncAfterHistoryLoss", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		st := newStore(t)
		watch, err := st.Watch(ctx)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		for i := 1; i <= 5; i++ {
			if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: fmt.Sprintf("target-%d", i), Type: store.TargetTypeKubernetes}); err != nil {
				t.Fatalf("commit %d: %v", i, err)
			}
		}
		for want := int64(1); want <= 5; want++ {
			select {
			case event := <-watch:
				if event.Err != nil || event.Revision != want {
					t.Fatalf("watch event = %+v, want revision %d", event, want)
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for watch revision %d", want)
			}
		}

		page, err := st.ListChanges(ctx, 0, 2)
		if err != nil || len(page) != 2 || page[0].Revision != 1 || page[1].Revision != 2 {
			t.Fatalf("ListChanges page 1 = %+v err=%v", page, err)
		}
		page, err = st.ListChanges(ctx, 2, 2)
		if err != nil || len(page) != 2 || page[0].Revision != 3 || page[1].Revision != 4 {
			t.Fatalf("ListChanges page 2 = %+v err=%v", page, err)
		}
		all, err := store.ChangesSince(ctx, st, 0, 2)
		if err != nil || len(all) != 5 || all[4].Revision != 5 {
			t.Fatalf("ChangesSince = %+v err=%v, want revisions 1..5", all, err)
		}
		empty, err := st.ListChanges(ctx, 5, 10)
		if err != nil || len(empty) != 0 {
			t.Fatalf("ListChanges at current = %+v err=%v", empty, err)
		}

		if err := st.PruneChanges(ctx, 2); err != nil {
			t.Fatalf("PruneChanges: %v", err)
		}
		if _, err := st.ListChanges(ctx, 1, 10); !errors.Is(err, store.ErrHistoryLost) {
			t.Fatalf("ListChanges after prune error = %v, want ErrHistoryLost", err)
		}
		if _, err := store.ChangesSince(ctx, st, 1, 2); !errors.Is(err, store.ErrHistoryLost) {
			t.Fatalf("ChangesSince after prune error = %v, want ErrHistoryLost", err)
		}
		remaining, err := st.ListChanges(ctx, 2, 10)
		if err != nil || len(remaining) != 3 || remaining[0].Revision != 3 || remaining[2].Revision != 5 {
			t.Fatalf("remaining history = %+v err=%v", remaining, err)
		}
		// Full snapshot data remains intact and can rebuild after history loss.
		targets, err := st.ListTargets(ctx)
		if err != nil || len(targets) != 5 {
			t.Fatalf("full target snapshot after history loss = %+v err=%v", targets, err)
		}
		if err := st.PruneChanges(ctx, 5); err != nil {
			t.Fatalf("PruneChanges all: %v", err)
		}
		if _, err := st.ListChanges(ctx, 4, 10); !errors.Is(err, store.ErrHistoryLost) {
			t.Fatalf("ListChanges after full prune error = %v, want ErrHistoryLost", err)
		}
		if empty, err := st.ListChanges(ctx, 5, 10); err != nil || len(empty) != 0 {
			t.Fatalf("ListChanges at current after full prune = %+v err=%v", empty, err)
		}
	})

	t.Run("StaleSessionAndRevisionReportsAreRejected", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		agentUUID := "11111111-1111-1111-1111-111111111111"
		epoch1, err := st.NextAgentSession(ctx, agentUUID)
		if err != nil || epoch1 != 1 {
			t.Fatalf("first session epoch = %d err=%v, want 1", epoch1, err)
		}
		epoch2, err := st.NextAgentSession(ctx, agentUUID)
		if err != nil || epoch2 != 2 {
			t.Fatalf("second session epoch = %d err=%v, want 2", epoch2, err)
		}
		accepted, err := st.RecordAgentReport(ctx, store.AgentReport{AgentUUID: agentUUID, Revision: 2, Status: store.ApplyStatusApplied, SessionEpoch: epoch2})
		if err != nil || !accepted {
			t.Fatalf("new session report accepted=%v err=%v, want true", accepted, err)
		}
		// Old session report for an older revision must not roll back state.
		accepted, err = st.RecordAgentReport(ctx, store.AgentReport{AgentUUID: agentUUID, Revision: 1, Status: store.ApplyStatusFailed, Error: "stale", SessionEpoch: epoch1})
		if err != nil || accepted {
			t.Fatalf("stale session report accepted=%v err=%v, want false", accepted, err)
		}
		// Same session with a lower revision must also be rejected.
		accepted, err = st.RecordAgentReport(ctx, store.AgentReport{AgentUUID: agentUUID, Revision: 1, Status: store.ApplyStatusFailed, SessionEpoch: epoch2})
		if err != nil || accepted {
			t.Fatalf("stale revision report accepted=%v err=%v, want false", accepted, err)
		}
		report, err := st.GetAgentReport(ctx, agentUUID)
		if err != nil || report.Revision != 2 || report.Status != store.ApplyStatusApplied || report.SessionEpoch != epoch2 {
			t.Fatalf("stored report = %+v err=%v, want epoch 2 revision 2 applied", report, err)
		}
		accepted, err = st.RecordAgentReport(ctx, store.AgentReport{AgentUUID: agentUUID, Revision: 3, Status: store.ApplyStatusFailed, Error: "new failure", SessionEpoch: epoch2})
		if err != nil || !accepted {
			t.Fatalf("newer revision report accepted=%v err=%v, want true", accepted, err)
		}
	})

	t.Run("ForceSnapshotAndMinimumRevision", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "target-1", Type: store.TargetTypeVM}); err != nil {
			t.Fatalf("target 1: %v", err)
		}
		if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "target-2", Type: store.TargetTypeVM}); err != nil {
			t.Fatalf("target 2: %v", err)
		}
		result, err := st.Commit(ctx, store.ChangeSet{ForceSnapshot: true, MinimumRevision: 5})
		if err != nil || !result.Changed || result.Revision != 5 {
			t.Fatalf("force snapshot commit = %+v err=%v, want changed revision 5", result, err)
		}
		rev, err := st.GetRevision(ctx)
		if err != nil || rev != 5 {
			t.Fatalf("revision after force snapshot = %d err=%v, want 5", rev, err)
		}
		records, err := st.ListChanges(ctx, 4, 10)
		if err != nil || len(records) != 1 || records[0].Revision != 5 || !records[0].Changes.ForceSnapshot {
			t.Fatalf("force snapshot history = %+v err=%v", records, err)
		}
		if _, err := st.ListChanges(ctx, 0, 10); !errors.Is(err, store.ErrHistoryLost) {
			t.Fatalf("history before revision jump error = %v, want ErrHistoryLost", err)
		}
		if _, err := st.GetTarget(ctx, "target-1"); err != nil {
			t.Fatalf("target-1 lost after force snapshot: %v", err)
		}
		next, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "target-3", Type: store.TargetTypeVM})
		if err != nil || next.Revision != 6 {
			t.Fatalf("commit after force snapshot = %+v err=%v, want revision 6", next, err)
		}
	})

	t.Run("SchemaMigrationIsIdempotentAndPreservesConfiguration", func(t *testing.T) {
		st := newStore(t)
		migrator, ok := st.(store.Migrator)
		if !ok {
			t.Skip("backend has no schema migrations")
		}
		ctx := context.Background()
		if _, err := store.UpsertTarget(ctx, st, store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes}); err != nil {
			t.Fatalf("commit before migrate: %v", err)
		}
		if err := migrator.Migrate(ctx); err != nil {
			t.Fatalf("second Migrate: %v", err)
		}
		rev, err := st.GetRevision(ctx)
		if err != nil || rev != 1 {
			t.Fatalf("revision after migrate = %d err=%v, want 1", rev, err)
		}
		if _, err := st.GetTarget(ctx, "k8s-a"); err != nil {
			t.Fatalf("target lost after migrate: %v", err)
		}
	})
}
