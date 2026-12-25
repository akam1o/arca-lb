package dataplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	agentconfig "github.com/akam1o/arca-lb/internal/agent/config"
	"go.fd.io/govpp"
	"go.fd.io/govpp/api"
	"go.fd.io/govpp/binapi/ip_types"
	"go.fd.io/govpp/binapi/lb"
	"go.fd.io/govpp/binapi/lb_types"
	"go.fd.io/govpp/core"
)

// VPPConfig holds VPP-specific configuration.
type VPPConfig = agentconfig.VPPDataPlaneConfig

var (
	errVPPValueExists = errors.New("VPP value exists")
	errVPPReconnected = errors.New("VPP connection re-established")
)

// VPP implements DataPlane using fd.io VPP.
type VPP struct {
	config VPPConfig
	conn   *core.Connection
	logger *slog.Logger

	connectFn   func() (*core.Connection, error)
	onReconnect func()

	addBackendFn    func(context.Context, *v1alpha1.VirtualIP, v1alpha1.BackendSpec) error
	removeBackendFn func(context.Context, *v1alpha1.VirtualIP, v1alpha1.BackendSpec) error
	addVIPFn        func(context.Context, *v1alpha1.VirtualIP) error
	deleteVIPFn     func(context.Context, *v1alpha1.VirtualIP) error
	vipExistsFn     func(context.Context, *v1alpha1.VirtualIP) (bool, error)
	lookupVIPFn     func(context.Context, *v1alpha1.VirtualIP) (*lb.LbVipDetails, bool, error)
	dumpBackendsFn  func(context.Context, *v1alpha1.VirtualIP, []v1alpha1.BackendSpec) (map[string]v1alpha1.BackendSpec, error)
	now             func() time.Time

	mu   sync.RWMutex
	vips map[string]*vipEntry // key: namespace/name

	tuningDrifts map[string][]VIPTuningDrift // key: namespace/name
}

type vipEntry struct {
	vip          *v1alpha1.VirtualIP
	backends     map[string]v1alpha1.BackendSpec // key: address
	lastVerified time.Time
}

type vipAttributes struct {
	address             string
	port                int
	protocol            v1alpha1.Protocol
	encapType           string
	dscp                uint8
	serviceType         string
	newFlowsTableLength uint32
}

// NewVPP creates a new VPP data plane.
func NewVPP(config VPPConfig) (*VPP, error) {
	conn, err := connectVPP(config)
	if err != nil {
		return nil, err
	}

	return &VPP{
		config:       config,
		conn:         conn,
		logger:       slog.Default().With("component", "dataplane-vpp"),
		vips:         make(map[string]*vipEntry),
		tuningDrifts: make(map[string][]VIPTuningDrift),
	}, nil
}

func connectVPP(config VPPConfig) (*core.Connection, error) {
	if config.ConnectTimeout <= 0 {
		conn, err := govpp.Connect(config.SocketPath)
		if err != nil {
			return nil, fmt.Errorf("failed to connect to VPP at %s: %w", config.SocketPath, err)
		}
		return conn, nil
	}

	deadline := time.Now().Add(config.ConnectTimeout)
	interval := config.ReconnectInterval
	if interval <= 0 {
		interval = time.Second
	}

	var lastErr error
	for {
		conn, err := govpp.Connect(config.SocketPath)
		if err == nil {
			return conn, nil
		}
		lastErr = err

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("failed to connect to VPP at %s within %s: %w", config.SocketPath, config.ConnectTimeout, lastErr)
		}
		sleepFor := interval
		if sleepFor > remaining {
			sleepFor = remaining
		}
		time.Sleep(sleepFor)
	}
}

// SetReconnectHandler registers a callback invoked (in a new goroutine) after
// the VPP connection has been re-established and cached state has been cleared.
func (v *VPP) SetReconnectHandler(handler func()) {
	v.onReconnect = handler
}

func (v *VPP) connect() (*core.Connection, error) {
	if v.connectFn != nil {
		return v.connectFn()
	}
	return connectVPP(v.config)
}

func (v *VPP) ensureConnectionLocked(ctx context.Context) error {
	if v.conn != nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := v.connect()
	if err != nil {
		return fmt.Errorf("failed to connect to VPP: %w", err)
	}
	v.conn = conn
	v.logger.Info("reconnected to VPP")
	return nil
}

// reconnectLocked drops a broken VPP connection, clears cached dataplane state
// (VPP loses its configuration across a restart), and connects again.
func (v *VPP) reconnectLocked(ctx context.Context) error {
	if v.conn != nil {
		v.conn.Disconnect()
		v.conn = nil
	}
	v.vips = make(map[string]*vipEntry)
	v.tuningDrifts = make(map[string][]VIPTuningDrift)
	conn, err := v.connect()
	if err != nil {
		return err
	}
	v.conn = conn
	v.logger.Warn("reconnected to VPP; cleared cached state for resynchronization")
	if v.onReconnect != nil {
		go v.onReconnect()
	}
	return nil
}

func isVPPConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	for _, target := range []error{net.ErrClosed, io.EOF, syscall.EPIPE, syscall.ECONNRESET, syscall.ECONNREFUSED} {
		if errors.Is(err, target) {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, fragment := range []string{
		"broken pipe",
		"connection reset",
		"connection refused",
		"use of closed network connection",
		"unexpected eof",
		"not connected",
	} {
		if strings.Contains(msg, fragment) {
			return true
		}
	}
	return false
}

func (v *VPP) apiContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := v.config.APITimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return context.WithTimeout(ctx, timeout)
}

func (v *VPP) invokeLocked(ctx context.Context, req, reply api.Message) error {
	if err := v.ensureConnectionLocked(ctx); err != nil {
		return err
	}
	callCtx, cancel := v.apiContext(ctx)
	defer cancel()
	err := v.conn.Invoke(callCtx, req, reply)
	if err != nil && isVPPConnectionError(err) {
		if rerr := v.reconnectLocked(ctx); rerr != nil {
			return fmt.Errorf("VPP connection lost (%v); reconnect failed: %w", err, rerr)
		}
		return errVPPReconnected
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("VPP API timeout after %s: %w", v.config.APITimeout, err)
	}
	return err
}

func (v *VPP) retryOnReconnect(fn func() error) error {
	err := fn()
	if errors.Is(err, errVPPReconnected) {
		return fn()
	}
	return err
}

func (v *VPP) vipKey(vip *v1alpha1.VirtualIP) string {
	return vip.Namespace + "/" + vip.Name
}

func (v *VPP) currentTime() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

func (v *VPP) stateVerificationInterval() time.Duration {
	if v.config.StateVerificationInterval > 0 {
		return v.config.StateVerificationInterval
	}
	return 30 * time.Second
}

func (v *VPP) failOnAllBackendsDown(vip *v1alpha1.VirtualIP, healthyBackends []v1alpha1.BackendSpec) error {
	if !v.config.FailOnAllBackendsDown || vip == nil || len(vip.Spec.Backends) == 0 || len(healthyBackends) > 0 {
		return nil
	}
	return fmt.Errorf("all configured backends are down for VIP %s", v.vipKey(vip))
}

func (v *VPP) shouldVerifyCachedVIP(entry *vipEntry, now time.Time) bool {
	if entry == nil {
		return false
	}
	return entry.lastVerified.IsZero() ||
		!now.Before(entry.lastVerified.Add(v.stateVerificationInterval()))
}

func (v *VPP) ApplyVIP(ctx context.Context, vip *v1alpha1.VirtualIP, healthyBackends []v1alpha1.BackendSpec) error {
	return v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.applyVIPLocked(ctx, vip, healthyBackends)
	})
}

func (v *VPP) applyVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP, healthyBackends []v1alpha1.BackendSpec) error {
	key := v.vipKey(vip)
	now := v.currentTime()
	verifiedNow := false
	desiredAttrs, err := v.effectiveVIPAttributes(vip)
	if err != nil {
		return fmt.Errorf("invalid desired VIP attributes for %s: %w", key, err)
	}
	if err := v.failOnAllBackendsDown(vip, healthyBackends); err != nil {
		return err
	}

	existing, exists := v.vips[key]
	if exists {
		existingAttrs, err := v.effectiveVIPAttributes(existing.vip)
		if err != nil {
			return fmt.Errorf("invalid existing VIP attributes for %s: %w", key, err)
		}
		if existingAttrs != desiredAttrs {
			if err := v.deleteCachedVIPForAttributeChangeLocked(ctx, key, existing); err != nil {
				return err
			}
			exists = false
			existing = nil
		} else if v.shouldVerifyCachedVIP(existing, now) {
			refreshed, found, err := v.refreshCachedVIPLocked(ctx, key, vip, healthyBackends, now)
			if err != nil {
				v.markVIPNeedsVerificationLocked(key)
				return fmt.Errorf("failed to verify cached VIP for %s: %w", key, err)
			}
			if found {
				existing = refreshed
				verifiedNow = true
			} else {
				exists = false
				existing = nil
			}
		}
	}

	if !exists {
		// Try to add the VIP first. VPP's lb_vip_dump keeps deleted VIPs
		// visible until garbage collection, so adopting a dumped VIP before
		// trying add would resurrect a removed VIP after delete+recreate.
		// VALUE_EXIST means a live VIP already exists (for example after an
		// agent restart), in which case adopt it instead.
		if err := v.addVIP(ctx, vip); err != nil {
			if !errors.Is(err, errVPPValueExists) {
				return fmt.Errorf("failed to add VIP: %w", err)
			}
			adopted, adoptErr := v.adoptExistingVIPLocked(ctx, vip, healthyBackends, now)
			if adoptErr != nil {
				return fmt.Errorf("failed to inspect existing VIP for %s: %w", key, adoptErr)
			}
			if !adopted {
				return fmt.Errorf("failed to add VIP: %w", err)
			}
			existing = v.vips[key]
		} else {
			existing = &vipEntry{
				vip:      vip.DeepCopy(),
				backends: make(map[string]v1alpha1.BackendSpec),
			}
			v.vips[key] = existing
			v.clearTuningDriftsLocked(key)
		}
		verifiedNow = true
	}

	if err := v.reconcileBackendsLocked(ctx, key, existing, vip, healthyBackends); err != nil {
		v.markVIPNeedsVerificationLocked(key)
		return err
	}
	existing.vip = vip.DeepCopy()
	if verifiedNow {
		existing.lastVerified = now
	}

	return nil
}

func (v *VPP) RemoveVIP(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	return v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.removeVIPLocked(ctx, vip)
	})
}

func (v *VPP) removeVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	key := v.vipKey(vip)
	deleteTarget := vip
	if entry, ok := v.vips[key]; ok {
		deleteTarget = entry.vip
	} else {
		exists, err := v.vipExistsLocked(ctx, vip)
		if err != nil {
			return fmt.Errorf("failed to inspect VIP before remove: %w", err)
		}
		if !exists {
			v.clearTuningDriftsLocked(key)
			return nil // already removed
		}
	}

	if err := v.deleteVIP(ctx, deleteTarget); err != nil {
		return err
	}

	delete(v.vips, key)
	v.clearTuningDriftsLocked(key)
	return nil
}

func (v *VPP) deleteCachedVIPForAttributeChangeLocked(ctx context.Context, key string, entry *vipEntry) error {
	if entry == nil || entry.vip == nil {
		delete(v.vips, key)
		v.clearTuningDriftsLocked(key)
		return nil
	}

	_, exists, err := v.lookupVIP(ctx, entry.vip)
	if err != nil {
		return fmt.Errorf("failed to inspect existing VIP for update: %w", err)
	}
	if exists {
		if err := v.deleteVIP(ctx, entry.vip); err != nil {
			return fmt.Errorf("failed to delete existing VIP for update: %w", err)
		}
	}
	delete(v.vips, key)
	v.clearTuningDriftsLocked(key)
	return nil
}

func (v *VPP) refreshCachedVIPLocked(ctx context.Context, key string, vip *v1alpha1.VirtualIP, desiredBackends []v1alpha1.BackendSpec, now time.Time) (*vipEntry, bool, error) {
	detail, exists, err := v.lookupVIP(ctx, vip)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		delete(v.vips, key)
		v.clearTuningDriftsLocked(key)
		v.logger.Warn("cached VPP VIP is missing, recreating", "vip", key)
		return nil, false, nil
	}
	if !v.vipDetailsMatchDesired(vip, detail) {
		if err := v.deleteVIP(ctx, vip); err != nil {
			return nil, true, fmt.Errorf("failed to delete cached VIP with stale attributes: %w", err)
		}
		delete(v.vips, key)
		v.clearTuningDriftsLocked(key)
		return nil, false, nil
	}

	backends, err := v.dumpBackends(ctx, vip, desiredBackends)
	if err != nil {
		return nil, true, err
	}
	entry := &vipEntry{
		vip:          vip.DeepCopy(),
		backends:     backends,
		lastVerified: now,
	}
	v.vips[key] = entry
	v.setTuningDriftsLocked(key, v.detectTuningDrifts(vip, detail))
	return entry, true, nil
}

func (v *VPP) markVIPNeedsVerificationLocked(key string) {
	if entry := v.vips[key]; entry != nil {
		entry.lastVerified = time.Time{}
	}
}

func (v *VPP) adoptExistingVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP, desiredBackends []v1alpha1.BackendSpec, now time.Time) (bool, error) {
	detail, exists, err := v.lookupVIP(ctx, vip)
	if err != nil || !exists {
		return exists, err
	}
	if !v.vipDetailsMatchDesired(vip, detail) {
		if err := v.deleteVIP(ctx, vip); err != nil {
			return false, fmt.Errorf("failed to delete retained VIP with stale attributes: %w", err)
		}
		v.clearTuningDriftsLocked(v.vipKey(vip))
		return false, nil
	}

	backends, err := v.dumpBackends(ctx, vip, desiredBackends)
	if err != nil {
		return false, err
	}

	key := v.vipKey(vip)
	v.vips[key] = &vipEntry{
		vip:          vip.DeepCopy(),
		backends:     backends,
		lastVerified: now,
	}
	drifts := v.detectTuningDrifts(vip, detail)
	v.setTuningDriftsLocked(key, drifts)
	v.logger.Info("adopted retained VPP VIP", "vip", key, "backends", len(backends), "tuning_drifts", len(drifts))
	return true, nil
}

func (v *VPP) TuningDrifts(vipKey string) []VIPTuningDrift {
	v.mu.RLock()
	defer v.mu.RUnlock()

	drifts := v.tuningDrifts[vipKey]
	if len(drifts) == 0 {
		return nil
	}
	out := make([]VIPTuningDrift, len(drifts))
	copy(out, drifts)
	return out
}

func (v *VPP) NeedsDrainForVIPUpdate(current, desired *v1alpha1.VirtualIP) (bool, error) {
	if current == nil || desired == nil || current.Spec.Address != desired.Spec.Address {
		return false, nil
	}

	currentAttrs, err := v.effectiveVIPAttributes(current)
	if err != nil {
		return false, fmt.Errorf("invalid current VIP attributes for %s: %w", v.vipKey(current), err)
	}
	desiredAttrs, err := v.effectiveVIPAttributes(desired)
	if err != nil {
		return false, fmt.Errorf("invalid desired VIP attributes for %s: %w", v.vipKey(desired), err)
	}
	return currentAttrs != desiredAttrs, nil
}

func (v *VPP) NeedsDrainForRetainedVIP(ctx context.Context, vip *v1alpha1.VirtualIP) (bool, error) {
	if vip == nil {
		return false, nil
	}
	var needsDrain bool
	err := v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		var err error
		needsDrain, err = v.needsDrainForRetainedVIPLocked(ctx, vip)
		return err
	})
	return needsDrain, err
}

func (v *VPP) needsDrainForRetainedVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP) (bool, error) {
	key := v.vipKey(vip)
	desiredAttrs, err := v.effectiveVIPAttributes(vip)
	if err != nil {
		return false, fmt.Errorf("invalid desired VIP attributes for %s: %w", key, err)
	}

	if entry := v.vips[key]; entry != nil {
		existingAttrs, err := v.effectiveVIPAttributes(entry.vip)
		if err != nil {
			return false, fmt.Errorf("invalid cached VIP attributes for %s: %w", key, err)
		}
		if existingAttrs != desiredAttrs {
			return true, nil
		}
	}

	detail, exists, err := v.lookupVIP(ctx, vip)
	if err != nil || !exists {
		if entry := v.vips[key]; entry != nil && !exists {
			entry.lastVerified = time.Time{}
		}
		return false, err
	}
	matchesDesired := v.vipDetailsMatchDesired(vip, detail)
	if !matchesDesired {
		v.markVIPNeedsVerificationLocked(key)
	}
	return !matchesDesired, nil
}

func (v *VPP) RecreateVIP(ctx context.Context, vip *v1alpha1.VirtualIP, healthyBackends []v1alpha1.BackendSpec) error {
	return v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.recreateVIPLocked(ctx, vip, healthyBackends)
	})
}

func (v *VPP) recreateVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP, healthyBackends []v1alpha1.BackendSpec) error {
	key := v.vipKey(vip)
	if err := v.failOnAllBackendsDown(vip, healthyBackends); err != nil {
		return err
	}

	deleteTarget := vip
	if entry, ok := v.vips[key]; ok {
		deleteTarget = entry.vip
	}
	if err := v.deleteVIP(ctx, deleteTarget); err != nil {
		if errors.Is(err, errVPPReconnected) {
			return err
		}
		retained, inspectErr := v.vipExists(ctx, deleteTarget)
		if inspectErr != nil {
			retained = false
		}
		return &VIPRecreateError{
			Stage:              VIPRecreateStageDelete,
			RouteSafeToRestore: retained,
			Err:                fmt.Errorf("failed to delete VIP before recreate: %w", err),
		}
	}
	delete(v.vips, key)

	if err := v.addVIP(ctx, vip); err != nil {
		v.clearTuningDriftsLocked(key)
		return &VIPRecreateError{
			Stage: VIPRecreateStageAdd,
			Err:   fmt.Errorf("failed to add VIP during recreate: %w", err),
		}
	}

	entry := &vipEntry{
		vip:      vip.DeepCopy(),
		backends: make(map[string]v1alpha1.BackendSpec),
	}
	v.vips[key] = entry
	v.clearTuningDriftsLocked(key)
	if err := v.reconcileBackendsLocked(ctx, key, entry, vip, healthyBackends); err != nil {
		return &VIPRecreateError{
			Stage: VIPRecreateStageBackends,
			Err:   err,
		}
	}

	return nil
}

func (v *VPP) SetBackends(ctx context.Context, vip *v1alpha1.VirtualIP, backends []v1alpha1.BackendSpec) error {
	return v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.setBackendsLocked(ctx, vip, backends)
	})
}

func (v *VPP) setBackendsLocked(ctx context.Context, vip *v1alpha1.VirtualIP, backends []v1alpha1.BackendSpec) error {
	key := v.vipKey(vip)
	entry, ok := v.vips[key]
	if !ok {
		return fmt.Errorf("VIP %s not found in data plane", key)
	}
	if err := v.failOnAllBackendsDown(vip, backends); err != nil {
		return err
	}

	return v.reconcileBackendsLocked(ctx, key, entry, vip, backends)
}

func (v *VPP) reconcileBackendsLocked(
	ctx context.Context,
	key string,
	entry *vipEntry,
	vip *v1alpha1.VirtualIP,
	backends []v1alpha1.BackendSpec,
) error {
	desired := make(map[string]v1alpha1.BackendSpec)
	for _, be := range backends {
		desired[be.Address] = be
	}

	var firstErr error

	// Remove backends not in desired set
	for addr, be := range entry.backends {
		if _, ok := desired[addr]; !ok {
			if err := v.removeBackend(ctx, vip, be); err != nil {
				v.logger.Warn("failed to remove backend", "vip", key, "backend", addr, "error", err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			delete(entry.backends, addr)
		}
	}

	// Add backends not yet present
	for addr, be := range desired {
		if _, ok := entry.backends[addr]; ok {
			entry.backends[addr] = be
			continue
		}

		if err := v.addBackend(ctx, vip, be); err != nil {
			v.logger.Warn("failed to add backend", "vip", key, "backend", addr, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		entry.backends[addr] = be
	}

	if firstErr != nil {
		return fmt.Errorf("failed to reconcile backend set for VIP %s: %w", key, firstErr)
	}

	if len(desired) > 0 {
		applied := 0
		for addr := range desired {
			if _, ok := entry.backends[addr]; ok {
				applied++
			}
		}
		if applied == 0 {
			return fmt.Errorf("failed to apply any healthy backend for VIP %s", key)
		}
	}

	return nil
}

func (v *VPP) addBackend(ctx context.Context, vip *v1alpha1.VirtualIP, backend v1alpha1.BackendSpec) error {
	if v.addBackendFn != nil {
		return v.addBackendFn(ctx, vip, backend)
	}
	return v.addBackendLocked(ctx, vip, backend)
}

func (v *VPP) removeBackend(ctx context.Context, vip *v1alpha1.VirtualIP, backend v1alpha1.BackendSpec) error {
	if v.removeBackendFn != nil {
		return v.removeBackendFn(ctx, vip, backend)
	}
	return v.removeBackendLocked(ctx, vip, backend)
}

func (v *VPP) addVIP(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	if v.addVIPFn != nil {
		return v.addVIPFn(ctx, vip)
	}
	return v.addVIPLocked(ctx, vip)
}

func (v *VPP) deleteVIP(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	if v.deleteVIPFn != nil {
		return v.deleteVIPFn(ctx, vip)
	}
	return v.deleteVIPLocked(ctx, vip)
}

func (v *VPP) lookupVIP(ctx context.Context, vip *v1alpha1.VirtualIP) (*lb.LbVipDetails, bool, error) {
	if v.lookupVIPFn != nil {
		return v.lookupVIPFn(ctx, vip)
	}
	return v.lookupVIPLocked(ctx, vip)
}

func (v *VPP) dumpBackends(ctx context.Context, vip *v1alpha1.VirtualIP, desiredBackends []v1alpha1.BackendSpec) (map[string]v1alpha1.BackendSpec, error) {
	if v.dumpBackendsFn != nil {
		return v.dumpBackendsFn(ctx, vip, desiredBackends)
	}
	return v.dumpBackendsLocked(ctx, vip, desiredBackends)
}

func (v *VPP) vipExists(ctx context.Context, vip *v1alpha1.VirtualIP) (bool, error) {
	if v.vipExistsFn != nil {
		return v.vipExistsFn(ctx, vip)
	}
	return v.vipExistsLocked(ctx, vip)
}

func (v *VPP) AddBackend(ctx context.Context, vip *v1alpha1.VirtualIP, backend v1alpha1.BackendSpec) error {
	return v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.addBackendPublicLocked(ctx, vip, backend)
	})
}

func (v *VPP) addBackendPublicLocked(ctx context.Context, vip *v1alpha1.VirtualIP, backend v1alpha1.BackendSpec) error {
	key := v.vipKey(vip)
	entry, ok := v.vips[key]
	if !ok {
		return fmt.Errorf("VIP %s not found in data plane", key)
	}

	if err := v.addBackend(ctx, vip, backend); err != nil {
		return err
	}

	entry.backends[backend.Address] = backend
	return nil
}

func (v *VPP) RemoveBackend(ctx context.Context, vip *v1alpha1.VirtualIP, backend v1alpha1.BackendSpec) error {
	return v.retryOnReconnect(func() error {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.removeBackendPublicLocked(ctx, vip, backend)
	})
}

func (v *VPP) removeBackendPublicLocked(ctx context.Context, vip *v1alpha1.VirtualIP, backend v1alpha1.BackendSpec) error {
	key := v.vipKey(vip)
	entry, ok := v.vips[key]
	if !ok {
		return nil
	}

	if err := v.removeBackend(ctx, vip, backend); err != nil {
		return err
	}

	delete(entry.backends, backend.Address)
	return nil
}

func (v *VPP) GetState(_ context.Context) (*State, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	var vips []VIPState
	for _, entry := range v.vips {
		vs := VIPState{
			Name:     entry.vip.Name,
			Address:  entry.vip.Spec.Address,
			Port:     entry.vip.Spec.Port,
			Protocol: entry.vip.Spec.Protocol,
		}
		for _, be := range entry.backends {
			vs.Backends = append(vs.Backends, BackendEntry{
				Address: be.Address,
				Weight:  be.Weight,
			})
		}
		vips = append(vips, vs)
	}

	return &State{VIPs: vips}, nil
}

func (v *VPP) Close() error {
	if v == nil || v.conn == nil {
		return nil
	}
	v.conn.Disconnect()
	return nil
}

// --- internal VPP API helpers ---

func (v *VPP) vipExistsLocked(ctx context.Context, vip *v1alpha1.VirtualIP) (bool, error) {
	_, exists, err := v.lookupVIPLocked(ctx, vip)
	return exists, err
}

func (v *VPP) lookupVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP) (*lb.LbVipDetails, bool, error) {
	pfx, err := parseIPPrefix(vip.Spec.Address)
	if err != nil {
		return nil, false, err
	}
	protocol, err := protocolNumber(vip.Spec.Protocol)
	if err != nil {
		return nil, false, err
	}
	port := uint16(vip.Spec.Port)

	if err := v.ensureConnectionLocked(ctx); err != nil {
		return nil, false, err
	}
	callCtx, cancel := v.apiContext(ctx)
	defer cancel()
	stream, err := lb.NewServiceClient(v.conn).LbVipDump(callCtx, &lb.LbVipDump{})
	if err != nil {
		if isVPPConnectionError(err) {
			if rerr := v.reconnectLocked(ctx); rerr != nil {
				return nil, false, fmt.Errorf("LbVipDump failed (%v); reconnect failed: %w", err, rerr)
			}
			return nil, false, errVPPReconnected
		}
		return nil, false, fmt.Errorf("LbVipDump failed: %w", err)
	}
	defer func() { _ = stream.Close() }()

	var matched *lb.LbVipDetails
	for {
		detail, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isVPPConnectionError(err) {
				if rerr := v.reconnectLocked(ctx); rerr != nil {
					return nil, false, fmt.Errorf("LbVipDump failed (%v); reconnect failed: %w", err, rerr)
				}
				return nil, false, errVPPReconnected
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, false, fmt.Errorf("VPP API timeout after %s during LbVipDump: %w", v.config.APITimeout, err)
			}
			return nil, false, fmt.Errorf("LbVipDump failed: %w", err)
		}
		if lbVIPMatches(detail.Vip, pfx, protocol, port) {
			// Keep the last matching entry: VPP may still list a removed VIP
			// alongside the newly added active VIP with the same prefix.
			copied := *detail
			matched = &copied
		}
	}
	if matched == nil {
		return nil, false, nil
	}
	return matched, true, nil
}

func (v *VPP) dumpBackendsLocked(ctx context.Context, vip *v1alpha1.VirtualIP, desiredBackends []v1alpha1.BackendSpec) (map[string]v1alpha1.BackendSpec, error) {
	pfx, err := parseIPPrefix(vip.Spec.Address)
	if err != nil {
		return nil, err
	}
	protocol, err := protocolNumber(vip.Spec.Protocol)
	if err != nil {
		return nil, err
	}
	port := uint16(vip.Spec.Port)

	desiredByAddress := make(map[string]v1alpha1.BackendSpec, len(desiredBackends))
	for _, be := range desiredBackends {
		desiredByAddress[be.Address] = be
	}

	backends := make(map[string]v1alpha1.BackendSpec)
	// Dump all application servers and filter locally. VPP's lb_as_dump filter
	// expects raw ip46 layout (IPv4 in the last 4 bytes) and host-order port,
	// unlike the address/port encoding used by the add APIs.
	if err := v.ensureConnectionLocked(ctx); err != nil {
		return nil, err
	}
	callCtx, cancel := v.apiContext(ctx)
	defer cancel()
	stream, err := lb.NewServiceClient(v.conn).LbAsDump(callCtx, &lb.LbAsDump{})
	if err != nil {
		if isVPPConnectionError(err) {
			if rerr := v.reconnectLocked(ctx); rerr != nil {
				return nil, fmt.Errorf("LbAsDump failed (%v); reconnect failed: %w", err, rerr)
			}
			return nil, errVPPReconnected
		}
		return nil, fmt.Errorf("LbAsDump failed: %w", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		detail, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isVPPConnectionError(err) {
				if rerr := v.reconnectLocked(ctx); rerr != nil {
					return nil, fmt.Errorf("LbAsDump failed (%v); reconnect failed: %w", err, rerr)
				}
				return nil, errVPPReconnected
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("VPP API timeout after %s during LbAsDump: %w", v.config.APITimeout, err)
			}
			return nil, fmt.Errorf("LbAsDump failed: %w", err)
		}
		if !lbVIPMatches(detail.Vip, pfx, protocol, port) {
			continue
		}
		if detail.Flags&0x1 == 0 {
			// LB_AS_FLAGS_USED: ignore application servers removed from a
			// deleted or updated VIP that are still present in the pool.
			continue
		}

		addr, err := addressToString(detail.AppSrv)
		if err != nil {
			return nil, err
		}
		if be, ok := desiredByAddress[addr]; ok {
			backends[addr] = be
		} else {
			backends[addr] = v1alpha1.BackendSpec{
				Address: addr,
				Weight:  v1alpha1.DefaultBackendWeight,
			}
		}
	}

	return backends, nil
}

func (v *VPP) sameVIPAttributes(existing, desired *v1alpha1.VirtualIP) bool {
	existingAttrs, err := v.effectiveVIPAttributes(existing)
	if err != nil {
		return false
	}
	desiredAttrs, err := v.effectiveVIPAttributes(desired)
	if err != nil {
		return false
	}
	return existingAttrs == desiredAttrs
}

func (v *VPP) effectiveVIPAttributes(vip *v1alpha1.VirtualIP) (vipAttributes, error) {
	encapType := v.config.EncapType
	if vip.Spec.EncapType != "" {
		encapType = string(vip.Spec.EncapType)
	}

	dscp, err := v.effectiveDSCP(encapType, vip)
	if err != nil {
		return vipAttributes{}, err
	}

	return vipAttributes{
		address:             vip.Spec.Address,
		port:                vip.Spec.Port,
		protocol:            vip.Spec.Protocol,
		encapType:           encapType,
		dscp:                dscp,
		serviceType:         v.config.ServiceType,
		newFlowsTableLength: v.config.NewFlowsTableLength,
	}, nil
}

func (v *VPP) effectiveDSCP(encapType string, vip *v1alpha1.VirtualIP) (uint8, error) {
	if encapType != "L3DSR" {
		return 0, nil
	}

	dscp := v.config.DSCP
	if vip.Spec.DSCP != nil {
		dscp = *vip.Spec.DSCP
	}
	if dscp == 0 {
		return 0, fmt.Errorf("invalid dscp=0 for L3DSR; must be 1-63")
	}
	return dscp, nil
}

func (v *VPP) addVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	pfx, err := parseIPPrefix(vip.Spec.Address)
	if err != nil {
		return err
	}
	protocol, err := protocolNumber(vip.Spec.Protocol)
	if err != nil {
		return err
	}

	encapType := v.config.EncapType
	if vip.Spec.EncapType != "" {
		encapType = string(vip.Spec.EncapType)
	}
	encap, err := encapToAPI(encapType)
	if err != nil {
		return err
	}
	serviceType, err := serviceTypeToAPI(v.config.ServiceType)
	if err != nil {
		return err
	}

	dscp, err := v.effectiveDSCP(encapType, vip)
	if err != nil {
		return err
	}

	req := &lb.LbAddDelVip{
		Pfx:                 pfx,
		Protocol:            protocol,
		Port:                uint16(vip.Spec.Port),
		Encap:               lb_types.LbEncapType(lbEnumAPI(uint32(encap))),
		Dscp:                dscp,
		Type:                lb_types.LbSrvType(lbEnumAPI(uint32(serviceType))),
		TargetPort:          uint16(vip.Spec.Port),
		NewFlowsTableLength: v.config.NewFlowsTableLength,
		IsDel:               false,
	}

	reply := &lb.LbAddDelVipReply{}
	if err := v.invokeLocked(ctx, req, reply); err != nil {
		if errors.Is(err, errVPPReconnected) {
			return err
		}
		return fmt.Errorf("LbAddDelVip failed: %w", err)
	}
	if reply.Retval != 0 {
		if reply.Retval == -81 {
			return fmt.Errorf("%w: VPP returned error code %d", errVPPValueExists, reply.Retval)
		}
		return fmt.Errorf("VPP returned error code %d", reply.Retval)
	}
	return nil
}

func (v *VPP) deleteVIPLocked(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	pfx, err := parseIPPrefix(vip.Spec.Address)
	if err != nil {
		return err
	}
	protocol, err := protocolNumber(vip.Spec.Protocol)
	if err != nil {
		return err
	}

	encapType := v.config.EncapType
	if vip.Spec.EncapType != "" {
		encapType = string(vip.Spec.EncapType)
	}
	encap, err := encapToAPI(encapType)
	if err != nil {
		return err
	}
	serviceType, err := serviceTypeToAPI(v.config.ServiceType)
	if err != nil {
		return err
	}

	dscp, err := v.effectiveDSCP(encapType, vip)
	if err != nil {
		return err
	}

	req := &lb.LbAddDelVip{
		Pfx:      pfx,
		Protocol: protocol,
		Port:     uint16(vip.Spec.Port),
		Encap:    lb_types.LbEncapType(lbEnumAPI(uint32(encap))),
		Dscp:     dscp,
		Type:     lb_types.LbSrvType(lbEnumAPI(uint32(serviceType))),
		IsDel:    true,
	}

	reply := &lb.LbAddDelVipReply{}
	if err := v.invokeLocked(ctx, req, reply); err != nil {
		if errors.Is(err, errVPPReconnected) {
			return err
		}
		return fmt.Errorf("LbAddDelVip (delete) failed: %w", err)
	}
	if reply.Retval != 0 && reply.Retval != -6 {
		return fmt.Errorf("VPP returned error code %d on delete", reply.Retval)
	}
	return nil
}

func (v *VPP) addBackendLocked(ctx context.Context, vip *v1alpha1.VirtualIP, be v1alpha1.BackendSpec) error {
	pfx, err := parseIPPrefix(vip.Spec.Address)
	if err != nil {
		return err
	}
	protocol, err := protocolNumber(vip.Spec.Protocol)
	if err != nil {
		return err
	}

	asAddr, err := parseIPAddress(be.Address)
	if err != nil {
		return fmt.Errorf("failed to parse backend address %s: %w", be.Address, err)
	}

	req := &lb.LbAddDelAs{
		Pfx:       pfx,
		Protocol:  protocol,
		Port:      uint16(vip.Spec.Port),
		AsAddress: asAddr,
		IsDel:     false,
		IsFlush:   false,
	}

	reply := &lb.LbAddDelAsReply{}
	if err := v.invokeLocked(ctx, req, reply); err != nil {
		if errors.Is(err, errVPPReconnected) {
			return err
		}
		return fmt.Errorf("LbAddDelAs failed: %w", err)
	}
	if reply.Retval != 0 {
		return fmt.Errorf("VPP returned error code %d adding backend", reply.Retval)
	}
	return nil
}

func (v *VPP) removeBackendLocked(ctx context.Context, vip *v1alpha1.VirtualIP, be v1alpha1.BackendSpec) error {
	pfx, err := parseIPPrefix(vip.Spec.Address)
	if err != nil {
		return err
	}
	protocol, err := protocolNumber(vip.Spec.Protocol)
	if err != nil {
		return err
	}

	asAddr, err := parseIPAddress(be.Address)
	if err != nil {
		return fmt.Errorf("failed to parse backend address %s: %w", be.Address, err)
	}

	req := &lb.LbAddDelAs{
		Pfx:       pfx,
		Protocol:  protocol,
		Port:      uint16(vip.Spec.Port),
		AsAddress: asAddr,
		IsDel:     true,
	}

	reply := &lb.LbAddDelAsReply{}
	if err := v.invokeLocked(ctx, req, reply); err != nil {
		if errors.Is(err, errVPPReconnected) {
			return err
		}
		return fmt.Errorf("LbAddDelAs (delete) failed: %w", err)
	}
	if reply.Retval != 0 && reply.Retval != -6 {
		return fmt.Errorf("VPP returned error code %d removing backend", reply.Retval)
	}
	return nil
}

// --- helpers ---

func lbVIPMatches(vip lb_types.LbVip, pfx ip_types.AddressWithPrefix, protocol uint8, port uint16) bool {
	// VPP's lb_vip_dump/lb_as_details apply htonl() to the u8 protocol field,
	// which truncates to 0 on little-endian hosts. Treat a dumped protocol of
	// 0 as unknown so pfx+port matching still works with affected VPP versions.
	protocolMatches := uint8(vip.Protocol) == protocol || uint8(vip.Protocol) == 0
	return vip.Pfx == pfx && protocolMatches && vip.Port == port
}

func addressToString(addr ip_types.Address) (string, error) {
	switch addr.Af {
	case ip_types.ADDRESS_IP4:
		ip4 := addr.Un.GetIP4()
		return net.IP(ip4[:]).String(), nil
	case ip_types.ADDRESS_IP6:
		ip6 := addr.Un.GetIP6()
		return net.IP(ip6[:]).String(), nil
	default:
		return "", fmt.Errorf("unsupported VPP address family: %v", addr.Af)
	}
}

func (v *VPP) vipDetailsMatchDesired(vip *v1alpha1.VirtualIP, detail *lb.LbVipDetails) bool {
	attrs, err := v.effectiveVIPAttributes(vip)
	if err != nil {
		return false
	}
	encap, err := encapToAPI(attrs.encapType)
	if err != nil {
		return false
	}
	serviceType, err := serviceTypeToAPI(attrs.serviceType)
	if err != nil {
		return false
	}
	actualEncap, ok := encapFromVPPVipType(uint32(detail.Encap))
	if !ok || actualEncap != encap {
		return false
	}
	if attrs.encapType == "L3DSR" {
		// VPP's lb_vip_dump returns lb_vip_type in the encap field and leaves
		// the service fields holding unrelated union data for L3DSR VIPs.
		return uint8(detail.Dscp) == attrs.dscp
	}
	if attrs.encapType == "GRE4" || attrs.encapType == "GRE6" {
		// GRE VIPs do not use DSCP or NAT service fields; only the encap type
		// is meaningful in the dump.
		return true
	}
	// VPP's lb_vip_dump returns the NAT service type and target port without
	// network-order conversion; undo the observed byte order before comparing.
	actualServiceType := lb_types.LbSrvType(bits.ReverseBytes32(uint32(detail.SrvType)))
	actualTargetPort := bits.ReverseBytes16(detail.TargetPort)
	return actualServiceType == serviceType && actualTargetPort == uint16(attrs.port)
}

// encapFromVPPVipType maps the lb_vip_type value returned by VPP's lb_vip_dump
// (in the encap field) back to the lb_encap_type used by the add API.
func encapFromVPPVipType(t uint32) (lb_types.LbEncapType, bool) {
	switch lb_types.LbVipType(t) {
	case lb_types.LB_API_VIP_TYPE_IP4_GRE4, lb_types.LB_API_VIP_TYPE_IP6_GRE4:
		return lb_types.LB_API_ENCAP_TYPE_GRE4, true
	case lb_types.LB_API_VIP_TYPE_IP4_GRE6, lb_types.LB_API_VIP_TYPE_IP6_GRE6:
		return lb_types.LB_API_ENCAP_TYPE_GRE6, true
	case lb_types.LB_API_VIP_TYPE_IP4_L3DSR:
		return lb_types.LB_API_ENCAP_TYPE_L3DSR, true
	case lb_types.LB_API_VIP_TYPE_IP4_NAT4:
		return lb_types.LB_API_ENCAP_TYPE_NAT4, true
	case lb_types.LB_API_VIP_TYPE_IP6_NAT6:
		return lb_types.LB_API_ENCAP_TYPE_NAT6, true
	default:
		return 0, false
	}
}

// vppDumpFlowTableLength predicts the flow_table_length value returned by VPP's
// lb_vip_dump for a configured new_flows_table_length. The dump API truncates
// the htonl() result to u16 before govpp reads it as network order.
func vppDumpFlowTableLength(desired uint32) uint16 {
	return bits.ReverseBytes16(uint16(bits.ReverseBytes32(desired)))
}

func (v *VPP) detectTuningDrifts(vip *v1alpha1.VirtualIP, detail *lb.LbVipDetails) []VIPTuningDrift {
	attrs, err := v.effectiveVIPAttributes(vip)
	if err != nil {
		return nil
	}

	// VPP's add API accepts u32, while the dump API exposes a truncated,
	// byte-swapped u16. Compare against the value the dump API would return to
	// avoid recreating a correctly configured retained VIP forever.
	if detail.FlowTableLength == vppDumpFlowTableLength(attrs.newFlowsTableLength) {
		return nil
	}

	return []VIPTuningDrift{{
		Field:   "new_flows_table_length",
		Current: fmt.Sprint(detail.FlowTableLength),
		Desired: fmt.Sprint(attrs.newFlowsTableLength),
	}}
}

func (v *VPP) setTuningDriftsLocked(key string, drifts []VIPTuningDrift) {
	if len(drifts) == 0 {
		v.clearTuningDriftsLocked(key)
		return
	}
	if v.tuningDrifts == nil {
		v.tuningDrifts = make(map[string][]VIPTuningDrift)
	}
	v.tuningDrifts[key] = append([]VIPTuningDrift(nil), drifts...)
}

func (v *VPP) clearTuningDriftsLocked(key string) {
	if v.tuningDrifts == nil {
		return
	}
	delete(v.tuningDrifts, key)
}

func protocolNumber(p v1alpha1.Protocol) (uint8, error) {
	switch p {
	case v1alpha1.ProtocolTCP:
		return 6, nil
	case v1alpha1.ProtocolUDP:
		return 17, nil
	default:
		return 0, fmt.Errorf("unsupported VPP protocol: %s", p)
	}
}

func encapToAPI(t string) (lb_types.LbEncapType, error) {
	switch t {
	case "GRE4":
		return lb_types.LB_API_ENCAP_TYPE_GRE4, nil
	case "GRE6":
		return lb_types.LB_API_ENCAP_TYPE_GRE6, nil
	case "L3DSR":
		return lb_types.LB_API_ENCAP_TYPE_L3DSR, nil
	case "NAT4":
		return lb_types.LB_API_ENCAP_TYPE_NAT4, nil
	case "NAT6":
		return lb_types.LB_API_ENCAP_TYPE_NAT6, nil
	default:
		return 0, fmt.Errorf("unsupported VPP encap type: %s", t)
	}
}

func serviceTypeToAPI(t string) (lb_types.LbSrvType, error) {
	switch t {
	case "CLUSTERIP":
		return lb_types.LB_API_SRV_TYPE_CLUSTERIP, nil
	case "NODEPORT":
		return lb_types.LB_API_SRV_TYPE_NODEPORT, nil
	default:
		return 0, fmt.Errorf("unsupported VPP service type: %s", t)
	}
}

// lbEnumAPI converts a VPP LB API enum value to the value govpp must marshal.
//
// VPP's lb plugin compares the enum fields of lb_add_del_vip/lb_add_del_vip_v2
// (encap, type) directly against host-order constants without calling ntohl().
// govpp marshals uint32 fields in network byte order, so the enum bytes must be
// reversed to match the plugin's little-endian comparison. Plain integer fields
// such as port and new_flows_table_length are not affected because the plugin
// does convert those with ntohs()/ntohl().
func lbEnumAPI(v uint32) uint32 {
	return bits.ReverseBytes32(v)
}

func parseIPPrefix(addr string) (ip_types.AddressWithPrefix, error) {
	ip := net.ParseIP(addr)
	if ip == nil {
		return ip_types.AddressWithPrefix{}, fmt.Errorf("invalid IP address: %s", addr)
	}

	if ip4 := ip.To4(); ip4 != nil {
		var a [4]byte
		copy(a[:], ip4)
		return ip_types.AddressWithPrefix{
			Address: ip_types.Address{
				Af: ip_types.ADDRESS_IP4,
				Un: ip_types.AddressUnionIP4(ip_types.IP4Address(a)),
			},
			// The VPP LB API expects ip46 prefix lengths: IPv4 host prefixes
			// use 96 + 32 = 128, matching lb_vip_add_adjacency's plen - 96.
			Len: 128,
		}, nil
	}

	var a [16]byte
	copy(a[:], ip.To16())
	return ip_types.AddressWithPrefix{
		Address: ip_types.Address{
			Af: ip_types.ADDRESS_IP6,
			Un: ip_types.AddressUnionIP6(ip_types.IP6Address(a)),
		},
		Len: 128,
	}, nil
}

func parseIPAddress(addr string) (ip_types.Address, error) {
	ip := net.ParseIP(addr)
	if ip == nil {
		return ip_types.Address{}, fmt.Errorf("invalid IP address: %s", addr)
	}

	if ip4 := ip.To4(); ip4 != nil {
		var a [4]byte
		copy(a[:], ip4)
		return ip_types.Address{
			Af: ip_types.ADDRESS_IP4,
			Un: ip_types.AddressUnionIP4(ip_types.IP4Address(a)),
		}, nil
	}

	var a [16]byte
	copy(a[:], ip.To16())
	return ip_types.Address{
		Af: ip_types.ADDRESS_IP6,
		Un: ip_types.AddressUnionIP6(ip_types.IP6Address(a)),
	}, nil
}
