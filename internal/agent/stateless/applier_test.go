package stateless

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/agent/dataplane"
	"github.com/akam1o/arca-lb/internal/agent/routing"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeDP struct {
	mu          sync.Mutex
	vips        map[string]*v1alpha1.VirtualIP
	backends    map[string][]string
	applyCalls  []string
	removeCalls []string
	failApply   map[string]error
	failRemove  map[string]error
}

func newFakeDP() *fakeDP {
	return &fakeDP{vips: map[string]*v1alpha1.VirtualIP{}, backends: map[string][]string{}, failApply: map[string]error{}, failRemove: map[string]error{}}
}

func (f *fakeDP) ApplyVIP(_ context.Context, vip *v1alpha1.VirtualIP, healthy []v1alpha1.BackendSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := vipKey(vip)
	f.applyCalls = append(f.applyCalls, key)
	if err := f.failApply[key]; err != nil {
		return err
	}
	f.vips[key] = vip.DeepCopy()
	addresses := make([]string, 0, len(healthy))
	for _, be := range healthy {
		addresses = append(addresses, be.Address)
	}
	f.backends[key] = addresses
	return nil
}
func (f *fakeDP) RemoveVIP(_ context.Context, vip *v1alpha1.VirtualIP) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := vipKey(vip)
	f.removeCalls = append(f.removeCalls, key)
	if err := f.failRemove[key]; err != nil {
		return err
	}
	delete(f.vips, key)
	delete(f.backends, key)
	return nil
}
func (f *fakeDP) SetBackends(_ context.Context, _ *v1alpha1.VirtualIP, _ []v1alpha1.BackendSpec) error {
	return nil
}
func (f *fakeDP) AddBackend(_ context.Context, _ *v1alpha1.VirtualIP, _ v1alpha1.BackendSpec) error {
	return nil
}
func (f *fakeDP) RemoveBackend(_ context.Context, _ *v1alpha1.VirtualIP, _ v1alpha1.BackendSpec) error {
	return nil
}
func (f *fakeDP) GetState(context.Context) (*dataplane.State, error) { return &dataplane.State{}, nil }
func (f *fakeDP) Close() error                                       { return nil }

type fakeRouter struct {
	mu        sync.Mutex
	announced map[string]bool
	announce  []string
	withdraw  []string
	fail      map[string]error
}

func newFakeRouter() *fakeRouter {
	return &fakeRouter{announced: map[string]bool{}, fail: map[string]error{}}
}
func (f *fakeRouter) AnnounceVIP(_ context.Context, address string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.announce = append(f.announce, address)
	if err := f.fail[address]; err != nil {
		return err
	}
	f.announced[address] = true
	return nil
}
func (f *fakeRouter) WithdrawVIP(_ context.Context, address string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.withdraw = append(f.withdraw, address)
	if err := f.fail[address]; err != nil {
		return err
	}
	delete(f.announced, address)
	return nil
}
func (f *fakeRouter) IsAnnounced(address string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.announced[address]
}
func (f *fakeRouter) Close() error { return nil }

var _ routing.Router = &fakeRouter{}

type fakeHealth struct {
	mu      sync.Mutex
	healthy map[string][]v1alpha1.BackendSpec
	updates []string
	stops   []string
}

func newFakeHealth() *fakeHealth {
	return &fakeHealth{healthy: map[string][]v1alpha1.BackendSpec{}}
}
func (f *fakeHealth) UpdateVIP(vip *v1alpha1.VirtualIP) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, vipKey(vip))
	return nil
}
func (f *fakeHealth) StopVIP(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, key)
	delete(f.healthy, key)
}
func (f *fakeHealth) HealthyBackends(key string, _ []v1alpha1.BackendSpec) []v1alpha1.BackendSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]v1alpha1.BackendSpec(nil), f.healthy[key]...)
}
func (f *fakeHealth) setHealthy(key string, backends []v1alpha1.BackendSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthy[key] = append([]v1alpha1.BackendSpec(nil), backends...)
}

func testVIP(name, address string, backends ...string) *v1alpha1.VirtualIP {
	bes := make([]v1alpha1.BackendSpec, 0, len(backends))
	for _, address := range backends {
		bes = append(bes, v1alpha1.BackendSpec{Address: address, Weight: 1})
	}
	return &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: v1alpha1.VirtualIPSpec{
			Address: address, Port: 80, Protocol: v1alpha1.ProtocolTCP,
			EncapType: v1alpha1.EncapTypeGRE4, Backends: bes,
		},
	}
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestApplierRollsBackPartialSnapshotAndRestoresPreviousGood(t *testing.T) {
	dp, router, health := newFakeDP(), newFakeRouter(), newFakeHealth()
	applier := NewApplier(dp, router, health, testLogger())
	ctx := context.Background()
	vipA := testVIP("a", "10.80.0.1", "10.0.0.1")
	if err := applier.ApplySnapshot(ctx, []*v1alpha1.VirtualIP{vipA}); err != nil {
		t.Fatalf("initial ApplySnapshot: %v", err)
	}
	if !router.IsAnnounced("10.80.0.1") || applier.LastGoodCount() != 1 {
		t.Fatalf("initial state not applied: announced=%v good=%d", router.IsAnnounced("10.80.0.1"), applier.LastGoodCount())
	}

	vipA2 := testVIP("a", "10.80.0.1", "10.0.0.1", "10.0.0.2")
	vipB := testVIP("b", "10.80.0.2", "10.0.0.3")
	dp.failApply["default/b"] = errors.New("vpp backend failure")
	if err := applier.ApplySnapshot(ctx, []*v1alpha1.VirtualIP{vipA2, vipB}); err == nil {
		t.Fatal("ApplySnapshot with failing VIP succeeded")
	}
	if applier.LastGoodCount() != 1 {
		t.Fatalf("last good count = %d, want 1", applier.LastGoodCount())
	}
	if len(dp.backends["default/a"]) != 1 || dp.backends["default/a"][0] != "10.0.0.1" {
		t.Fatalf("previous VIP A not restored: %#v", dp.backends["default/a"])
	}
	if _, exists := dp.vips["default/b"]; exists {
		t.Fatal("attempted VIP B remained in dataplane")
	}
	if router.IsAnnounced("10.80.0.2") {
		t.Fatal("attempted VIP B route remained announced")
	}
	if !router.IsAnnounced("10.80.0.1") {
		t.Fatal("previous VIP A route was not restored")
	}
}

func TestApplierHealthCheckGatesRouteUntilHealthyAndWithdrawsOnFailure(t *testing.T) {
	dp, router, health := newFakeDP(), newFakeRouter(), newFakeHealth()
	applier := NewApplier(dp, router, health, testLogger())
	ctx := context.Background()
	vip := testVIP("web", "10.80.0.10", "10.0.0.1")
	vip.Spec.HealthCheck = &v1alpha1.HealthCheckSpec{Type: v1alpha1.HCTypePing, IntervalSeconds: 2, TimeoutSeconds: 1, RiseCount: 1, FallCount: 1}
	if err := applier.ApplySnapshot(ctx, []*v1alpha1.VirtualIP{vip}); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}
	if router.IsAnnounced("10.80.0.10") {
		t.Fatal("route advertised before health checks succeeded")
	}
	if len(dp.backends["default/web"]) != 0 {
		t.Fatalf("backends applied before healthy: %#v", dp.backends["default/web"])
	}
	health.setHealthy("default/web", vip.Spec.Backends)
	applier.OnHealthChange("default/web")
	if !router.IsAnnounced("10.80.0.10") {
		t.Fatal("route not advertised after health check succeeded")
	}
	if len(dp.backends["default/web"]) != 1 || dp.backends["default/web"][0] != "10.0.0.1" {
		t.Fatalf("healthy backend not applied: %#v", dp.backends["default/web"])
	}
	health.setHealthy("default/web", nil)
	applier.OnHealthChange("default/web")
	if router.IsAnnounced("10.80.0.10") {
		t.Fatal("route still advertised after all backends became unhealthy")
	}
}

func TestApplierEmptySnapshotRemovesPreviousState(t *testing.T) {
	dp, router, health := newFakeDP(), newFakeRouter(), newFakeHealth()
	applier := NewApplier(dp, router, health, testLogger())
	ctx := context.Background()
	vip := testVIP("web", "10.80.0.10", "10.0.0.1")
	if err := applier.ApplySnapshot(ctx, []*v1alpha1.VirtualIP{vip}); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}
	if err := applier.ApplySnapshot(ctx, nil); err != nil {
		t.Fatalf("empty ApplySnapshot: %v", err)
	}
	if applier.LastGoodCount() != 0 || len(dp.vips) != 0 || router.IsAnnounced("10.80.0.10") {
		t.Fatalf("state not removed by empty snapshot: good=%d vips=%d announced=%v", applier.LastGoodCount(), len(dp.vips), router.IsAnnounced("10.80.0.10"))
	}
}

func TestApplierRejectsInvalidSnapshotWithoutTouchingPreviousState(t *testing.T) {
	dp, router, health := newFakeDP(), newFakeRouter(), newFakeHealth()
	applier := NewApplier(dp, router, health, testLogger())
	ctx := context.Background()
	vip := testVIP("web", "10.80.0.10", "10.0.0.1")
	if err := applier.ApplySnapshot(ctx, []*v1alpha1.VirtualIP{vip}); err != nil {
		t.Fatalf("ApplySnapshot: %v", err)
	}
	bad := testVIP("bad", "not-an-ip", "10.0.0.1")
	if err := applier.ApplySnapshot(ctx, []*v1alpha1.VirtualIP{vip, bad}); err == nil {
		t.Fatal("invalid snapshot accepted")
	}
	if applier.LastGoodCount() != 1 || !router.IsAnnounced("10.80.0.10") {
		t.Fatal("invalid snapshot changed previous good state")
	}
}
