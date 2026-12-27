package stateless

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"sync"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/agent/dataplane"
	"github.com/akam1o/arca-lb/internal/agent/routing"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
)

// HealthManager is the subset of the health check engine used by the stateless
// applier. The concrete implementation is *healthcheck.Engine.
type HealthManager interface {
	UpdateVIP(vip *v1alpha1.VirtualIP) error
	StopVIP(vipKey string)
	HealthyBackends(vipKey string, backends []v1alpha1.BackendSpec) []v1alpha1.BackendSpec
}

type appliedVIP struct {
	vip     *v1alpha1.VirtualIP
	healthy []v1alpha1.BackendSpec
}

// Applier applies Controller snapshots to the data plane and router with
// previous-good rollback. It keeps only in-memory state and never opens a
// local database.
type Applier struct {
	dp     dataplane.DataPlane
	router routing.Router
	health HealthManager
	logger *slog.Logger

	mu       sync.Mutex
	lastGood map[string]appliedVIP
}

// NewApplier creates a stateless snapshot applier.
func NewApplier(dp dataplane.DataPlane, router routing.Router, health HealthManager, logger *slog.Logger) *Applier {
	if logger == nil {
		logger = slog.Default()
	}
	return &Applier{
		dp:       dp,
		router:   router,
		health:   health,
		logger:   logger.With("component", "stateless-applier"),
		lastGood: make(map[string]appliedVIP),
	}
}

func vipKey(vip *v1alpha1.VirtualIP) string {
	if vip.Namespace == "" {
		return vip.Name
	}
	return vip.Namespace + "/" + vip.Name
}

// VIPRef identifies a VirtualIP for delta deletion.
type VIPRef struct {
	Namespace string
	Name      string
}

func validateDesiredVIPs(vips []*v1alpha1.VirtualIP) (map[string]*v1alpha1.VirtualIP, error) {
	desired := make(map[string]*v1alpha1.VirtualIP, len(vips))
	for _, vip := range vips {
		if vip == nil {
			return nil, fmt.Errorf("nil VirtualIP in snapshot")
		}
		if err := vipvalidation.Validate(vip); err != nil {
			return nil, fmt.Errorf("invalid VirtualIP %s: %w", vipKey(vip), err)
		}
		key := vipKey(vip)
		if _, dup := desired[key]; dup {
			return nil, fmt.Errorf("duplicate VirtualIP %s in snapshot", key)
		}
		desired[key] = vip.DeepCopy()
	}
	return desired, nil
}

// ApplySnapshot validates and applies the complete desired VIP set. On any
// failure it restores the previous good configuration and returns the error so
// the caller can NACK the revision.
func (a *Applier) ApplySnapshot(ctx context.Context, vips []*v1alpha1.VirtualIP) error {
	desired, err := validateDesiredVIPs(vips)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.applyDesiredLocked(ctx, desired)
}

// ApplyDelta applies incremental upserts/deletes to the last good in-memory
// configuration with the same rollback semantics as ApplySnapshot.
func (a *Applier) ApplyDelta(ctx context.Context, upserts []*v1alpha1.VirtualIP, deletes []VIPRef) error {
	validated, err := validateDesiredVIPs(upserts)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	desired := make(map[string]*v1alpha1.VirtualIP, len(a.lastGood)+len(validated))
	for key, entry := range a.lastGood {
		desired[key] = entry.vip.DeepCopy()
	}
	for _, ref := range deletes {
		if ref.Namespace == "" || ref.Name == "" {
			return fmt.Errorf("delta delete reference requires namespace and name")
		}
		key := ref.Namespace + "/" + ref.Name
		delete(desired, key)
	}
	for key, vip := range validated {
		desired[key] = vip
	}
	return a.applyDesiredLocked(ctx, desired)
}

func (a *Applier) applyDesiredLocked(ctx context.Context, desired map[string]*v1alpha1.VirtualIP) error {
	previous := cloneAppliedMap(a.lastGood)
	newGood := make(map[string]appliedVIP, len(desired))
	keys := sortedKeys(desired)
	for _, key := range keys {
		vip := desired[key]
		if prev, ok := previous[key]; ok && reflect.DeepEqual(prev.vip.Spec, vip.Spec) {
			copied := prev
			copied.vip = vip.DeepCopy()
			newGood[key] = copied
			continue
		}
		healthy := vip.Spec.Backends
		if vip.Spec.HealthCheck != nil && a.health != nil {
			if err := a.health.UpdateVIP(vip); err != nil {
				a.rollbackLocked(ctx, previous, desired)
				return fmt.Errorf("failed to configure health check for %s: %w", key, err)
			}
			healthy = a.health.HealthyBackends(key, vip.Spec.Backends)
		} else if a.health != nil {
			a.health.StopVIP(key)
		}
		if err := a.dp.ApplyVIP(ctx, vip, healthy); err != nil {
			a.rollbackLocked(ctx, previous, desired)
			return fmt.Errorf("failed to apply VIP %s to data plane: %w", key, err)
		}
		newGood[key] = appliedVIP{vip: vip.DeepCopy(), healthy: cloneBackends(healthy)}
	}

	previousKeys := make([]string, 0, len(previous))
	for key := range previous {
		if _, ok := desired[key]; !ok {
			previousKeys = append(previousKeys, key)
		}
	}
	sort.Strings(previousKeys)
	for _, key := range previousKeys {
		if a.health != nil {
			a.health.StopVIP(key)
		}
		if err := a.dp.RemoveVIP(ctx, previous[key].vip); err != nil {
			a.rollbackLocked(ctx, previous, desired)
			return fmt.Errorf("failed to remove VIP %s from data plane: %w", key, err)
		}
	}

	if err := a.reconcileRoutesLocked(ctx, routeCounts(previous), routeCounts(newGood)); err != nil {
		a.rollbackLocked(ctx, previous, desired)
		return err
	}
	a.lastGood = newGood
	return nil
}

func (a *Applier) rollbackLocked(ctx context.Context, previous map[string]appliedVIP, attempted map[string]*v1alpha1.VirtualIP) {
	a.logger.Warn("rolling back to previous good configuration", "previous_vips", len(previous), "attempted_vips", len(attempted))
	for _, key := range sortedKeys(attempted) {
		if _, ok := previous[key]; ok {
			continue
		}
		if a.health != nil {
			a.health.StopVIP(key)
		}
		if err := a.dp.RemoveVIP(ctx, attempted[key]); err != nil {
			a.logger.Warn("rollback failed to remove attempted VIP", "vip", key, "error", err)
		}
	}
	for _, key := range sortedAppliedKeys(previous) {
		entry := previous[key]
		if a.health != nil {
			if entry.vip.Spec.HealthCheck != nil {
				if err := a.health.UpdateVIP(entry.vip); err != nil {
					a.logger.Warn("rollback failed to restore health check", "vip", key, "error", err)
				}
			} else {
				a.health.StopVIP(key)
			}
		}
		if err := a.dp.ApplyVIP(ctx, entry.vip, entry.healthy); err != nil {
			a.logger.Warn("rollback failed to restore VIP", "vip", key, "error", err)
		}
	}
	prevCounts := routeCounts(previous)
	attemptedGood := make(map[string]appliedVIP, len(attempted))
	for key, vip := range attempted {
		healthy := vip.Spec.Backends
		if vip.Spec.HealthCheck != nil && a.health != nil {
			healthy = a.health.HealthyBackends(key, vip.Spec.Backends)
		}
		attemptedGood[key] = appliedVIP{vip: vip, healthy: healthy}
	}
	attemptedCounts := routeCounts(attemptedGood)
	addresses := map[string]struct{}{}
	for addr := range prevCounts {
		addresses[addr] = struct{}{}
	}
	for addr := range attemptedCounts {
		addresses[addr] = struct{}{}
	}
	ordered := make([]string, 0, len(addresses))
	for addr := range addresses {
		ordered = append(ordered, addr)
	}
	sort.Strings(ordered)
	for _, addr := range ordered {
		if prevCounts[addr] > 0 {
			if err := a.router.AnnounceVIP(ctx, addr); err != nil {
				a.logger.Warn("rollback failed to restore route", "address", addr, "error", err)
			}
		} else if attemptedCounts[addr] > 0 {
			if err := a.router.WithdrawVIP(ctx, addr); err != nil {
				a.logger.Warn("rollback failed to withdraw attempted route", "address", addr, "error", err)
			}
		}
	}
}

// OnHealthChange re-applies backends and route state for the current good VIP
// when its health state changes.
func (a *Applier) OnHealthChange(vipKey string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.lastGood[vipKey]
	if !ok || entry.vip.Spec.HealthCheck == nil || a.health == nil {
		return
	}
	healthy := a.health.HealthyBackends(vipKey, entry.vip.Spec.Backends)
	if backendSetsEqual(entry.healthy, healthy) && (len(healthy) > 0) == a.router.IsAnnounced(entry.vip.Spec.Address) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	oldCounts := routeCounts(a.lastGood)
	if err := a.dp.ApplyVIP(ctx, entry.vip, healthy); err != nil {
		a.logger.Warn("failed to apply health change to data plane", "vip", vipKey, "error", err)
		_ = a.router.WithdrawVIP(ctx, entry.vip.Spec.Address)
		entry.healthy = nil
		a.lastGood[vipKey] = entry
		return
	}
	entry.healthy = cloneBackends(healthy)
	a.lastGood[vipKey] = entry
	newCounts := routeCounts(a.lastGood)
	address := entry.vip.Spec.Address
	if newCounts[address] > 0 {
		if oldCounts[address] == 0 || !a.router.IsAnnounced(address) {
			if err := a.router.AnnounceVIP(ctx, address); err != nil {
				a.logger.Warn("failed to announce VIP route after health change", "address", address, "error", err)
			}
		}
	} else if oldCounts[address] > 0 || a.router.IsAnnounced(address) {
		if err := a.router.WithdrawVIP(ctx, address); err != nil {
			a.logger.Warn("failed to withdraw VIP route after health change", "address", address, "error", err)
		}
	}
}

// ReconcileAll re-applies the current good in-memory configuration, for
// example after a VPP reconnect.
func (a *Applier) ReconcileAll(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.lastGood) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, key := range sortedAppliedKeys(a.lastGood) {
		entry := a.lastGood[key]
		if err := a.dp.ApplyVIP(ctx, entry.vip, entry.healthy); err != nil {
			a.logger.Warn("failed to re-apply VIP after data plane reconnect", "vip", key, "error", err)
			continue
		}
		if len(entry.healthy) > 0 {
			if err := a.router.AnnounceVIP(ctx, entry.vip.Spec.Address); err != nil {
				a.logger.Warn("failed to re-announce VIP route after data plane reconnect", "address", entry.vip.Spec.Address, "error", err)
			}
		}
	}
}

// LastGoodCount returns the number of VIPs in the last applied good snapshot.
func (a *Applier) LastGoodCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.lastGood)
}

func (a *Applier) reconcileRoutesLocked(ctx context.Context, previousCounts, newCounts map[string]int) error {
	addresses := make(map[string]struct{}, len(previousCounts)+len(newCounts))
	for addr := range previousCounts {
		addresses[addr] = struct{}{}
	}
	for addr := range newCounts {
		addresses[addr] = struct{}{}
	}
	ordered := make([]string, 0, len(addresses))
	for addr := range addresses {
		ordered = append(ordered, addr)
	}
	sort.Strings(ordered)
	for _, addr := range ordered {
		prev := previousCounts[addr]
		next := newCounts[addr]
		if next > 0 {
			if prev == 0 || !a.router.IsAnnounced(addr) {
				if err := a.router.AnnounceVIP(ctx, addr); err != nil {
					return fmt.Errorf("failed to announce route for %s: %w", addr, err)
				}
			}
		} else if prev > 0 || a.router.IsAnnounced(addr) {
			if err := a.router.WithdrawVIP(ctx, addr); err != nil {
				return fmt.Errorf("failed to withdraw route for %s: %w", addr, err)
			}
		}
	}
	return nil
}

func routeCounts(vips map[string]appliedVIP) map[string]int {
	counts := make(map[string]int)
	for _, entry := range vips {
		if len(entry.healthy) > 0 {
			counts[entry.vip.Spec.Address]++
		}
	}
	return counts
}

func cloneAppliedMap(in map[string]appliedVIP) map[string]appliedVIP {
	out := make(map[string]appliedVIP, len(in))
	for key, entry := range in {
		out[key] = appliedVIP{vip: entry.vip.DeepCopy(), healthy: cloneBackends(entry.healthy)}
	}
	return out
}

func cloneBackends(in []v1alpha1.BackendSpec) []v1alpha1.BackendSpec {
	return append([]v1alpha1.BackendSpec(nil), in...)
}

func backendSetsEqual(left, right []v1alpha1.BackendSpec) bool {
	if len(left) != len(right) {
		return false
	}
	leftSet := make(map[string]struct{}, len(left))
	for _, be := range left {
		leftSet[be.Address] = struct{}{}
	}
	for _, be := range right {
		if _, ok := leftSet[be.Address]; !ok {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]*v1alpha1.VirtualIP) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedAppliedKeys(m map[string]appliedVIP) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
