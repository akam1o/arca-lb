// Package main is the entry point for the arca-lb v2 agent.
// The agent watches VirtualIP CRDs from the K8s API server,
// reconciles each VIP independently, and manages health checks,
// data-plane programming (VPP), and BGP route announcements (FRR).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	agentconfig "github.com/akam1o/arca-lb/internal/agent/config"
	"github.com/akam1o/arca-lb/internal/agent/dataplane"
	"github.com/akam1o/arca-lb/internal/agent/healthcheck"
	"github.com/akam1o/arca-lb/internal/agent/observability"
	"github.com/akam1o/arca-lb/internal/agent/reconciler"
	"github.com/akam1o/arca-lb/internal/agent/registration"
	agentrollout "github.com/akam1o/arca-lb/internal/agent/rollout"
	"github.com/akam1o/arca-lb/internal/agent/routing"
	"github.com/akam1o/arca-lb/internal/agent/stateless"
	agentstatus "github.com/akam1o/arca-lb/internal/agent/status"
	"github.com/akam1o/arca-lb/internal/agent/store"
	"github.com/akam1o/arca-lb/internal/agent/watcher"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	otelsetup "github.com/akam1o/arca-lb/internal/pkg/otel"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	agentHTTPReadTimeout       = 5 * time.Second
	agentHTTPReadHeaderTimeout = 5 * time.Second
	agentHTTPWriteTimeout      = 10 * time.Second
	agentHTTPIdleTimeout       = 60 * time.Second
)

// version is set at build time for packaged releases.
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	var configPath string
	flag.StringVar(&configPath, "config", "", "Path to agent configuration file")
	flag.Parse()

	if configPath == "" {
		configPath = os.Getenv("ARCA_AGENT_CONFIG")
	}
	if configPath == "" {
		configPath = "/etc/arca-lb/agent.yaml"
	}

	// Load configuration
	cfg, err := agentconfig.LoadV2Config(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		return 1
	}

	// Setup logging
	logger := setupLogger(cfg.Log)
	slog.SetDefault(logger)

	logger.Info("starting arca-lb agent v2",
		"agent_id", cfg.Agent.ID,
		"dataplane", cfg.DataPlane.Type,
		"routing", cfg.Routing.Type)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Setup OpenTelemetry
	otelShutdown, err := otelsetup.Setup(ctx, otelsetup.Config{
		ServiceName:    "arca-lb-agent",
		ServiceVersion: "2.0.0",
		OTLPEndpoint:   cfg.Telemetry.OTLPEndpoint,
		OTLPInsecure:   cfg.Telemetry.OTLPInsecure,
		MetricsEnabled: cfg.Metrics.Enabled,
	})
	if err != nil {
		logger.Error("failed to setup OpenTelemetry", "error", err)
		return 1
	}
	defer func() {
		otelShutdownCtx, otelShutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer otelShutdownCancel()
		if err := otelShutdown.Shutdown(otelShutdownCtx); err != nil {
			logger.Error("failed to shutdown OpenTelemetry", "error", err)
		}
	}()

	if cfg.Agent.Source == "controller" {
		return runControllerMode(ctx, cfg, logger)
	}

	// Open local store
	st, err := store.Open(cfg.Agent.StorePath)
	if err != nil {
		logger.Error("failed to open local store", "error", err)
		return 1
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Error("failed to close local store", "error", err)
		}
	}()

	// Create data plane
	dp, err := dataplane.New(cfg.DataPlane.Type, dataplane.Config{VPP: cfg.DataPlane.VPPConfig})
	if err != nil {
		logger.Error("failed to create data plane", "error", err)
		return 1
	}
	defer func() {
		if err := dp.Close(); err != nil {
			logger.Error("failed to close data plane", "error", err)
		}
	}()

	// Create router
	var router routing.Router
	if cfg.Routing.Enabled && cfg.Routing.Type == "frr" {
		router, err = routing.NewFRR(routing.FRRConfig{
			VTYShPath:  cfg.Routing.VTYShPath,
			RouteTag:   cfg.Routing.RouteTag,
			CmdTimeout: cfg.Routing.CmdTimeout,
		})
		if err != nil {
			logger.Error("failed to create FRR router", "error", err)
			return 1
		}
	} else {
		router = routing.NewNoop()
	}
	defer func() {
		if err := router.Close(); err != nil {
			logger.Error("failed to close router", "error", err)
		}
	}()

	statusUpdater, err := agentstatus.NewUpdater(agentstatus.Config{
		Kubeconfig:     cfg.Kubernetes.Kubeconfig,
		AgentID:        cfg.Agent.ID,
		AgentStatusTTL: cfg.Agent.StatusTTL,
		QPS:            cfg.Kubernetes.QPS,
		Burst:          cfg.Kubernetes.Burst,
	}, logger)
	if err != nil {
		logger.Error("failed to create status updater", "error", err)
		return 1
	}

	var rolloutCoordinator reconciler.RolloutCoordinator
	if cfg.Rollout.Enabled {
		rolloutCoordinator, err = agentrollout.New(agentrollout.Config{
			Kubeconfig:     cfg.Kubernetes.Kubeconfig,
			Namespace:      cfg.Rollout.LeaseNamespace,
			HolderIdentity: cfg.Agent.ID,
			LeaseDuration:  cfg.Rollout.LeaseDuration,
			RetryInterval:  cfg.Rollout.RetryInterval,
			QPS:            cfg.Kubernetes.QPS,
			Burst:          cfg.Kubernetes.Burst,
		}, logger)
		if err != nil {
			logger.Error("failed to create rollout coordinator", "error", err)
			return 1
		}
		logger.Info("rollout coordinator enabled",
			"lease_namespace", cfg.Rollout.LeaseNamespace,
			"lease_duration", cfg.Rollout.LeaseDuration,
			"retry_interval", cfg.Rollout.RetryInterval)
	}

	// Create health check engine
	hcEngine := healthcheck.NewEngine(healthcheck.EngineConfig{
		WorkerCount:         cfg.HealthCheck.WorkerCount,
		MaxConcurrentChecks: cfg.HealthCheck.MaxConcurrentChecks,
		DefaultTimeout:      cfg.HealthCheck.DefaultTimeout,
	}, st, nil, logger)

	// Create reconciler manager
	reconMgr := reconciler.NewManager(dp, router, st, hcEngine, cfg.Agent.ReconcileInterval, logger)
	reconMgr.SetStatusUpdater(statusUpdater)
	reconMgr.SetTuningDriftConfig(retainedVIPTuningDriftConfig(cfg.DataPlane.VPPConfig))
	reconMgr.SetRolloutCoordinator(rolloutCoordinator)
	var agentMetrics *observability.Metrics
	if cfg.Metrics.Enabled {
		agentMetrics, err = observability.NewMetrics(prometheus.DefaultRegisterer, hcEngine, logger)
		if err != nil {
			logger.Error("failed to register agent metrics", "error", err)
			return 1
		}
		reconMgr.SetMetricsRecorder(agentMetrics)
		if cfg.DataPlane.Type == "vpp" && cfg.Metrics.VPPStatsInterval > 0 {
			poller := observability.NewVPPStatsPoller(
				observability.NewCLIVPPClient(cfg.Metrics.VPPCLISocket, 2*time.Second),
				cfg.Metrics.VPPStatsInterval,
				agentMetrics,
				logger,
			)
			go poller.Run(ctx)
		}
	}
	if notifier, ok := dp.(dataplane.ReconnectNotifier); ok {
		notifier.SetReconnectHandler(func() {
			if agentMetrics != nil {
				agentMetrics.ObserveVPPReconnect()
			}
			logger.Info("data plane reconnected; triggering full VirtualIP resync")
			reconMgr.ReconcileAll()
		})
	}

	// Wire health change callback: when health changes, trigger reconcile
	hcCallback := func(vipKey, backendAddr string, oldState, newState healthcheck.V2BackendState) {
		logger.Info("backend health changed",
			"vip", vipKey, "backend", backendAddr,
			"old", oldState, "new", newState)
		reconMgr.OnHealthChange(vipKey)
	}
	hcEngine.SetCallback(hcCallback)

	// Start health check engine
	if err := hcEngine.Start(ctx); err != nil {
		logger.Error("failed to start health check engine", "error", err)
		return 1
	}

	// Start reconciler
	reconMgr.Start(ctx)

	// Publish this Agent's cluster-scoping capability for the operator's
	// multi-cluster activation gate.
	registrar, err := registration.New(registration.Config{
		Kubeconfig: cfg.Kubernetes.Kubeconfig,
		Namespace:  cfg.Kubernetes.RegistrationNamespace,
		NodeName:   cfg.Agent.ID,
		AgentID:    cfg.Agent.ID,
		Version:    v1alpha1.AgentClusterCapabilityVersion,
		QPS:        cfg.Kubernetes.QPS,
		Burst:      cfg.Kubernetes.Burst,
	}, logger)
	if err != nil {
		logger.Error("failed to create agent registration", "error", err)
		return 1
	}
	go registrar.Run(ctx)

	// Create VIP event handler that bridges watcher events to reconciler + health checks
	handler := &vipEventHandler{
		ctx:           ctx,
		reconciler:    reconMgr,
		hcEngine:      hcEngine,
		statusUpdater: statusUpdater,
		nodeName:      cfg.Agent.ID,
		clusters:      make(map[string]*v1alpha1.LBCluster),
		vips:          make(map[string]*v1alpha1.VirtualIP),
		applied:       make(map[string]*v1alpha1.VirtualIP),
		logger:        logger,
	}

	shutdownAgent := func(metricsServer *http.Server) {
		cancel()
		if metricsServer != nil {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer shutdownCancel()

			if err := metricsServer.Shutdown(shutdownCtx); err != nil {
				logger.Error("failed to shutdown agent HTTP server", "error", err)
			}
		}
		reconMgr.Stop()
		hcEngine.Stop()

		logger.Info("agent shutdown complete")
	}

	// Create and start K8s watcher
	watcherCfg := watcher.Config{
		Kubeconfig:     cfg.Kubernetes.Kubeconfig,
		Namespace:      cfg.Kubernetes.Namespace,
		ResyncInterval: cfg.Kubernetes.ResyncInterval,
		QPS:            cfg.Kubernetes.QPS,
		Burst:          cfg.Kubernetes.Burst,
	}
	w, err := watcher.New(watcherCfg, handler, logger)
	if err != nil {
		logger.Error("failed to create watcher", "error", err)
		shutdownAgent(nil)
		return 1
	}

	healthState := newAgentHTTPHealthState()

	// Start HTTP server for the container healthcheck and optional metrics before
	// initial sync so liveness does not depend on stale dataplane cleanup time.
	metricsServer := newAgentHTTPServer(cfg.Metrics, logger, healthState)
	metricsErrCh := startAgentHTTPServer(metricsServer, cfg.Metrics, logger)

	watcherErrCh := make(chan error, 1)
	watcherSyncedCh := make(chan struct{})
	go func() {
		watcherErrCh <- w.StartWithInitialSync(ctx, func(syncCtx context.Context, currentVIPs []v1alpha1.VirtualIP, currentClusters []v1alpha1.LBCluster) error {
			handler.seedState(currentClusters, currentVIPs)
			ownedVIPs := handler.filterOwnedVIPs(currentClusters, currentVIPs)
			if err := cleanupStaleLastConfigs(syncCtx, st, dp, router, rolloutCoordinator, ownedVIPs, logger); err != nil {
				return fmt.Errorf("stale dataplane cleanup failed: %w", err)
			}
			healthState.SetReady(true)
			close(watcherSyncedCh)
			return nil
		})
	}()

	select {
	case err := <-watcherErrCh:
		if err != nil {
			logger.Error("watcher exited before initial sync", "error", err)
		}
		shutdownAgent(metricsServer)
		return 1
	case err := <-metricsErrCh:
		logger.Error("agent HTTP server exited before initial sync", "error", err)
		shutdownAgent(metricsServer)
		return 1
	case <-watcherSyncedCh:
	}

	// Wait for signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	exitCode := 0
	select {
	case sig := <-sigCh:
		logger.Info("received signal, shutting down", "signal", sig)
	case err := <-watcherErrCh:
		if err != nil {
			logger.Error("watcher exited with error", "error", err)
			exitCode = 1
		}
	case err := <-metricsErrCh:
		logger.Error("agent HTTP server exited with error", "error", err)
		exitCode = 1
	}

	shutdownAgent(metricsServer)
	return exitCode
}

func startAgentHTTPServer(server *http.Server, cfg agentconfig.MetricsSettings, logger *slog.Logger) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		logger.Info("agent HTTP server starting", "address", cfg.Address, "metrics_enabled", cfg.Enabled)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("agent HTTP server error", "error", err)
			errCh <- err
		}
	}()
	return errCh
}

func newAgentHTTPServer(cfg agentconfig.MetricsSettings, logger *slog.Logger, healthState *agentHTTPHealthState) *http.Server {
	return &http.Server{
		Addr:              cfg.Address,
		Handler:           newAgentHTTPMux(cfg, logger, healthState),
		ReadTimeout:       agentHTTPReadTimeout,
		ReadHeaderTimeout: agentHTTPReadHeaderTimeout,
		WriteTimeout:      agentHTTPWriteTimeout,
		IdleTimeout:       agentHTTPIdleTimeout,
	}
}

type agentHTTPHealthState struct {
	ready          atomic.Bool
	statusProvider func() stateless.SyncStatus
}

type agentHTTPStatusResponse struct {
	Ready                         bool   `json:"ready"`
	Connected                     bool   `json:"connected"`
	StatusFresh                   bool   `json:"status_fresh"`
	LastSyncTime                  string `json:"last_sync_time,omitempty"`
	LastSyncUnixNano              int64  `json:"last_sync_unix_nano,omitempty"`
	LastControllerContactTime     string `json:"last_controller_contact_time,omitempty"`
	LastControllerContactUnixNano int64  `json:"last_controller_contact_unix_nano,omitempty"`
	AppliedRevision               int64  `json:"applied_revision"`
}

func newAgentHTTPHealthState() *agentHTTPHealthState {
	return &agentHTTPHealthState{}
}

func (s *agentHTTPHealthState) SetReady(ready bool) {
	s.ready.Store(ready)
}

func (s *agentHTTPHealthState) Ready() bool {
	return s != nil && s.ready.Load()
}

func (s *agentHTTPHealthState) SetStatusProvider(provider func() stateless.SyncStatus) {
	if s != nil {
		s.statusProvider = provider
	}
}

func newAgentHTTPMux(cfg agentconfig.MetricsSettings, logger *slog.Logger, healthState *agentHTTPHealthState) http.Handler {
	mux := http.NewServeMux()
	if cfg.Enabled {
		mux.Handle(cfg.Path, promhttp.Handler())
	}
	livenessHandler := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("ok")); err != nil {
			logger.Error("failed to write health response", "error", err)
		}
	}
	mux.HandleFunc("/health", livenessHandler)
	mux.HandleFunc("/livez", livenessHandler)
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !healthState.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			if _, err := w.Write([]byte("not ready")); err != nil {
				logger.Error("failed to write readiness response", "error", err)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("ok")); err != nil {
			logger.Error("failed to write readiness response", "error", err)
		}
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		resp := agentHTTPStatusResponse{Ready: healthState.Ready()}
		if healthState != nil && healthState.statusProvider != nil {
			status := healthState.statusProvider()
			resp.Connected = status.Connected
			resp.StatusFresh = status.Fresh
			resp.AppliedRevision = status.AppliedRevision
			if !status.LastSync.IsZero() {
				resp.LastSyncTime = status.LastSync.UTC().Format(time.RFC3339Nano)
				resp.LastSyncUnixNano = status.LastSync.UnixNano()
			}
			if !status.LastContact.IsZero() {
				resp.LastControllerContactTime = status.LastContact.UTC().Format(time.RFC3339Nano)
				resp.LastControllerContactUnixNano = status.LastContact.UnixNano()
			}
		} else {
			resp.StatusFresh = resp.Ready
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			logger.Error("failed to write status response", "error", err)
		}
	})
	return mux
}

// vipEventHandler bridges watcher events to the reconciler and health check engine,
// filtering VirtualIPs by LBCluster membership and placement policy.
type vipEventHandler struct {
	ctx           context.Context
	reconciler    *reconciler.Manager
	hcEngine      *healthcheck.Engine
	statusUpdater healthCheckConditionUpdater
	nodeName      string
	logger        *slog.Logger

	mu       sync.Mutex
	clusters map[string]*v1alpha1.LBCluster
	vips     map[string]*v1alpha1.VirtualIP
	applied  map[string]*v1alpha1.VirtualIP
}

type healthCheckConditionUpdater interface {
	UpdateHealthCheckCondition(ctx context.Context, vip *v1alpha1.VirtualIP, condition metav1.Condition) error
}

func vipKey(vip *v1alpha1.VirtualIP) string {
	return vip.Namespace + "/" + vip.Name
}

func (h *vipEventHandler) ensureMapsLocked() {
	if h.clusters == nil {
		h.clusters = make(map[string]*v1alpha1.LBCluster)
	}
	if h.vips == nil {
		h.vips = make(map[string]*v1alpha1.VirtualIP)
	}
	if h.applied == nil {
		h.applied = make(map[string]*v1alpha1.VirtualIP)
	}
}

func (h *vipEventHandler) seedState(clusters []v1alpha1.LBCluster, vips []v1alpha1.VirtualIP) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureMapsLocked()
	for i := range clusters {
		cluster := clusters[i].DeepCopy()
		h.clusters[cluster.Name] = cluster
	}
	for i := range vips {
		vip := vips[i].DeepCopy()
		h.vips[vipKey(vip)] = vip
	}
}

func (h *vipEventHandler) filterOwnedVIPs(clusters []v1alpha1.LBCluster, vips []v1alpha1.VirtualIP) []v1alpha1.VirtualIP {
	owned := make([]v1alpha1.VirtualIP, 0, len(vips))
	for i := range vips {
		if ownsVIP(h.nodeName, clusters, vips, &vips[i]) {
			owned = append(owned, vips[i])
		}
	}
	return owned
}

func ownsVIP(nodeName string, clusters []v1alpha1.LBCluster, vips []v1alpha1.VirtualIP, vip *v1alpha1.VirtualIP) bool {
	if vip == nil || !vip.DeletionTimestamp.IsZero() {
		return false
	}
	clusterName, ok := lbcluster.NodeCluster(clusters, nodeName)
	if !ok || clusterName != lbcluster.EffectiveName(vip) {
		return false
	}
	placement := lbcluster.EvaluatePlacement(vip, clusters, vips, true)
	return placement.Valid
}

func (h *vipEventHandler) snapshotLocked() ([]v1alpha1.LBCluster, []v1alpha1.VirtualIP) {
	clusters := make([]v1alpha1.LBCluster, 0, len(h.clusters))
	for _, cluster := range h.clusters {
		clusters = append(clusters, *cluster)
	}
	vips := make([]v1alpha1.VirtualIP, 0, len(h.vips))
	for _, vip := range h.vips {
		vips = append(vips, *vip)
	}
	return clusters, vips
}

func (h *vipEventHandler) OnVIPUpdate(vip *v1alpha1.VirtualIP) {
	key := vipKey(vip)
	h.mu.Lock()
	h.ensureMapsLocked()
	h.vips[key] = vip.DeepCopy()
	clusters, vips := h.snapshotLocked()
	owned := ownsVIP(h.nodeName, clusters, vips, vip)
	if owned {
		h.applied[key] = vip.DeepCopy()
	} else {
		delete(h.applied, key)
	}
	h.mu.Unlock()

	if owned {
		h.applyVIPUpdate(vip)
		return
	}
	h.logger.Debug("ignoring VirtualIP outside node LBCluster placement",
		"vip", key, "cluster", lbcluster.EffectiveName(vip), "node", h.nodeName)
}

func (h *vipEventHandler) applyVIPUpdate(vip *v1alpha1.VirtualIP) {
	key := vipKey(vip)
	h.logger.Info("VIP update received", "vip", key, "generation", vip.Generation, "cluster", lbcluster.EffectiveName(vip))

	if err := vipvalidation.ValidateDataPlane(vip); err != nil {
		h.logger.Error("invalid VirtualIP spec, ignoring update", "vip", key, "error", err)
		return
	}

	// Start/update health checks
	if vip.Spec.HealthCheck != nil {
		if err := h.hcEngine.UpdateVIP(vip); err != nil {
			h.logger.Error("failed to update health check", "vip", key, "error", err)
			h.hcEngine.StopVIP(key)
			h.updateHealthCheckCondition(vip, metav1.ConditionFalse, "InvalidHealthCheck", err.Error())
			h.reconciler.OnVIPUpdate(vip)
			return
		}
		h.updateHealthCheckCondition(vip, metav1.ConditionTrue, "Configured", "Health check configured")
	} else {
		h.hcEngine.StopVIP(key)
		h.updateHealthCheckCondition(vip, metav1.ConditionTrue, "Disabled", "Health check disabled")
	}

	// Trigger reconciliation
	h.reconciler.OnVIPUpdate(vip)
}

func (h *vipEventHandler) OnVIPDelete(vip *v1alpha1.VirtualIP) {
	key := vipKey(vip)
	h.mu.Lock()
	h.ensureMapsLocked()
	delete(h.vips, key)
	prev, hadApplied := h.applied[key]
	delete(h.applied, key)
	h.mu.Unlock()
	if !hadApplied {
		prev = vip
	}
	h.removeVIP(prev)
}

func (h *vipEventHandler) removeVIP(vip *v1alpha1.VirtualIP) {
	key := vipKey(vip)
	h.logger.Info("VIP delete received", "vip", key)
	h.hcEngine.StopVIP(key)
	h.reconciler.OnVIPDelete(vip)
}

func (h *vipEventHandler) OnLBClusterUpdate(cluster *v1alpha1.LBCluster) {
	h.mu.Lock()
	h.ensureMapsLocked()
	h.clusters[cluster.Name] = cluster.DeepCopy()
	updates, removals := h.reconcileMembershipLocked()
	h.mu.Unlock()
	h.dispatchMembershipChanges(updates, removals)
}

func (h *vipEventHandler) OnLBClusterDelete(cluster *v1alpha1.LBCluster) {
	h.mu.Lock()
	h.ensureMapsLocked()
	delete(h.clusters, cluster.Name)
	updates, removals := h.reconcileMembershipLocked()
	h.mu.Unlock()
	h.dispatchMembershipChanges(updates, removals)
}

func (h *vipEventHandler) reconcileMembershipLocked() ([]*v1alpha1.VirtualIP, []*v1alpha1.VirtualIP) {
	clusters, vips := h.snapshotLocked()
	var updates []*v1alpha1.VirtualIP
	var removals []*v1alpha1.VirtualIP
	for key, vip := range h.vips {
		owned := ownsVIP(h.nodeName, clusters, vips, vip)
		_, wasApplied := h.applied[key]
		switch {
		case owned && !wasApplied:
			h.applied[key] = vip.DeepCopy()
			updates = append(updates, vip.DeepCopy())
		case !owned && wasApplied:
			removals = append(removals, h.applied[key].DeepCopy())
			delete(h.applied, key)
		}
	}
	return updates, removals
}

func (h *vipEventHandler) dispatchMembershipChanges(updates, removals []*v1alpha1.VirtualIP) {
	for _, vip := range removals {
		h.removeVIP(vip)
	}
	for _, vip := range updates {
		h.applyVIPUpdate(vip)
	}
}

func (h *vipEventHandler) updateHealthCheckCondition(vip *v1alpha1.VirtualIP, status metav1.ConditionStatus, reason, message string) {
	if h.statusUpdater == nil {
		return
	}

	ctx := h.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	condition := metav1.Condition{
		Type:               agentstatus.ConditionHealthCheckReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: vip.Generation,
	}
	if err := h.statusUpdater.UpdateHealthCheckCondition(ctx, vip, condition); err != nil {
		h.logger.Warn("failed to update health check condition", "vip", keyForLog(vip), "error", err)
	}
}

func keyForLog(vip *v1alpha1.VirtualIP) string {
	return healthcheck.KeyForVIP(vip)
}

type retainedConfigSource string

const (
	retainedConfigLastApplied retainedConfigSource = "last-applied"
	retainedConfigPending     retainedConfigSource = "pending"
)

type retainedConfig struct {
	key    string
	source retainedConfigSource
	vip    *v1alpha1.VirtualIP
}

func cleanupStaleLastConfigs(
	ctx context.Context,
	st *store.Store,
	dp dataplane.DataPlane,
	router routing.Router,
	rollouts reconciler.RolloutCoordinator,
	currentVIPs []v1alpha1.VirtualIP,
	logger *slog.Logger,
) error {
	if st == nil || dp == nil {
		return nil
	}

	lastConfigs, err := st.LoadAllLastConfigs()
	if err != nil {
		return fmt.Errorf("failed to load last-applied configs: %w", err)
	}
	pendingConfigs, err := st.LoadAllPendingConfigs()
	if err != nil {
		return fmt.Errorf("failed to load pending configs: %w", err)
	}
	if len(lastConfigs) == 0 && len(pendingConfigs) == 0 {
		return nil
	}

	currentByKey := make(map[string]*v1alpha1.VirtualIP, len(currentVIPs))
	currentValidByKey := make(map[string]bool, len(currentVIPs))
	currentAddresses := make(map[string]struct{}, len(currentVIPs))
	for i := range currentVIPs {
		currentVIP := &currentVIPs[i]
		key := healthcheck.KeyForVIP(currentVIP)
		if !currentVIP.DeletionTimestamp.IsZero() {
			logger.Info("treating terminating VirtualIP as stale during initial cleanup", "vip", key)
			continue
		}
		currentByKey[key] = currentVIP
		if err := vipvalidation.Validate(currentVIP); err != nil {
			logger.Warn("ignoring invalid current VirtualIP for stale route protection", "vip", key, "error", err)
			continue
		}
		currentValidByKey[key] = true
		currentAddresses[currentVIP.Spec.Address] = struct{}{}
	}

	var firstErr error
	retainedConfigs := make([]retainedConfig, 0, len(lastConfigs)+len(pendingConfigs))
	for key, data := range lastConfigs {
		vip, err := virtualIPFromRetainedConfig(key, data, retainedConfigLastApplied)
		if err != nil {
			logger.Warn("failed to decode retained VIP config", "vip", key, "source", retainedConfigLastApplied, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		retainedConfigs = append(retainedConfigs, retainedConfig{key: key, source: retainedConfigLastApplied, vip: vip})
	}
	for key, data := range pendingConfigs {
		vip, err := virtualIPFromRetainedConfig(key, data, retainedConfigPending)
		if err != nil {
			logger.Warn("failed to decode retained VIP config", "vip", key, "source", retainedConfigPending, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		retainedConfigs = append(retainedConfigs, retainedConfig{key: key, source: retainedConfigPending, vip: vip})
	}

	for _, retained := range retainedConfigs {
		key := retained.key
		vip := retained.vip
		if _, ok := currentByKey[key]; ok && !currentValidByKey[key] && vip.Spec.Address != "" {
			currentAddresses[vip.Spec.Address] = struct{}{}
		}
	}

	for _, retained := range retainedConfigs {
		key := retained.key
		vip := retained.vip
		if currentVIP, ok := currentByKey[key]; ok {
			// Invalid current specs are ignored by the event handler; keep the
			// last known good dataplane state for this key until a valid spec arrives.
			if !currentValidByKey[key] {
				logger.Warn("preserving retained VIP for invalid current VirtualIP", "vip", key)
				continue
			}
			if sameRetainedVIPIdentity(vip, currentVIP) {
				continue
			}
		}

		_, addressInUse := currentAddresses[vip.Spec.Address]
		withdrawRoute := !addressInUse
		_, currentKeyExists := currentByKey[key]
		deleteHealthStates := !currentKeyExists
		cleanup := func(ctx context.Context) error {
			return cleanupRetainedVIP(ctx, st, dp, router, key, retained.source, vip, withdrawRoute, deleteHealthStates, logger)
		}
		var cleanupErr error
		if rollouts != nil {
			cleanupErr = rollouts.RunExclusive(ctx, rolloutKeyForCleanup(key, vip), cleanup)
		} else {
			cleanupErr = cleanup(ctx)
		}
		if cleanupErr != nil {
			logger.Warn("failed to clean stale retained VIP", "vip", key, "error", cleanupErr)
			if firstErr == nil {
				firstErr = cleanupErr
			}
		}
	}

	return firstErr
}

func cleanupRetainedVIP(
	ctx context.Context,
	st *store.Store,
	dp dataplane.DataPlane,
	router routing.Router,
	key string,
	source retainedConfigSource,
	vip *v1alpha1.VirtualIP,
	withdrawRoute bool,
	deleteHealthStates bool,
	logger *slog.Logger,
) error {
	logger.Info("cleaning stale retained VIP from dataplane", "vip", key, "source", source, "address", vip.Spec.Address, "withdraw_route", withdrawRoute)
	if withdrawRoute && router != nil {
		if err := router.WithdrawVIP(ctx, vip.Spec.Address); err != nil {
			return fmt.Errorf("failed to withdraw stale retained VIP route: %w", err)
		}
	}
	if err := dp.RemoveVIP(ctx, vip); err != nil {
		return fmt.Errorf("failed to remove stale retained VIP from dataplane: %w", err)
	}
	switch source {
	case retainedConfigLastApplied:
		if err := st.DeleteLastConfig(key); err != nil {
			return fmt.Errorf("failed to delete stale last-applied config: %w", err)
		}
	case retainedConfigPending:
		if err := st.DeletePendingConfig(key); err != nil {
			return fmt.Errorf("failed to delete stale pending config: %w", err)
		}
	default:
		return fmt.Errorf("unknown retained config source %q", source)
	}
	if !deleteHealthStates {
		return nil
	}
	if err := st.DeleteHealthStatesForVIP(key); err != nil {
		return fmt.Errorf("failed to delete stale health states: %w", err)
	}
	return nil
}

func rolloutKeyForCleanup(key string, vip *v1alpha1.VirtualIP) string {
	if vip != nil && vip.Spec.Address != "" {
		return "vip-address/" + vip.Spec.Address
	}
	return "virtualip/" + key
}

func virtualIPFromRetainedConfig(key string, data []byte, source retainedConfigSource) (*v1alpha1.VirtualIP, error) {
	namespace, name, ok := strings.Cut(key, "/")
	if !ok || namespace == "" || name == "" {
		return nil, fmt.Errorf("invalid namespaced VIP key %q", key)
	}

	var spec v1alpha1.VirtualIPSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("failed to decode %s config for %s: %w", source, key, err)
	}

	return &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
		Spec: spec,
	}, nil
}

func sameRetainedVIPIdentity(a, b *v1alpha1.VirtualIP) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Spec.Address == b.Spec.Address &&
		a.Spec.Port == b.Spec.Port &&
		a.Spec.Protocol == b.Spec.Protocol &&
		a.Spec.EncapType == b.Spec.EncapType &&
		uint8PtrEqual(a.Spec.DSCP, b.Spec.DSCP)
}

func uint8PtrEqual(a, b *uint8) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func retainedVIPTuningDriftConfig(vpp agentconfig.VPPDataPlaneConfig) reconciler.TuningDriftConfig {
	cfg := reconciler.TuningDriftConfig{
		Policy: vpp.RetainedVIPTuningDriftPolicy,
	}
	if vpp.RetainedVIPTuningDriftDrain > 0 {
		cfg.DrainDuration = vpp.RetainedVIPTuningDriftDrain
	} else if vpp.RollingRecreateDrain > 0 {
		cfg.DrainDuration = vpp.RollingRecreateDrain
	}
	return cfg
}

func setupLogger(cfg agentconfig.LogSettings) *slog.Logger {
	var level slog.Level
	switch cfg.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{Level: level}

	var handler slog.Handler
	if cfg.Format == "text" {
		handler = slog.NewTextHandler(os.Stdout, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	}

	return slog.New(handler)
}
