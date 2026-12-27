package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	agentconfig "github.com/akam1o/arca-lb/internal/agent/config"
	"github.com/akam1o/arca-lb/internal/agent/dataplane"
	"github.com/akam1o/arca-lb/internal/agent/healthcheck"
	"github.com/akam1o/arca-lb/internal/agent/observability"
	"github.com/akam1o/arca-lb/internal/agent/routing"
	"github.com/akam1o/arca-lb/internal/agent/stateless"
)

// runControllerMode runs the stateless Agent source. It uses no Kubernetes
// API client, no capability/rollout Leases and no local database. Existing
// VPP/FRR state is left untouched until a full Controller snapshot arrives.
func runControllerMode(parent context.Context, cfg *agentconfig.V2Config, logger *slog.Logger) int {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if version != "" && version != "dev" {
		cfg.Controller.Version = version
	}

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

	// Stateless mode deliberately passes nil store: no local database.
	hcEngine := healthcheck.NewEngine(healthcheck.EngineConfig{
		WorkerCount:         cfg.HealthCheck.WorkerCount,
		MaxConcurrentChecks: cfg.HealthCheck.MaxConcurrentChecks,
		DefaultTimeout:      cfg.HealthCheck.DefaultTimeout,
	}, nil, nil, logger)
	applier := stateless.NewApplier(dp, router, hcEngine, logger)
	hcEngine.SetCallback(func(vipKey, backendAddr string, oldState, newState healthcheck.V2BackendState) {
		logger.Info("backend health changed", "vip", vipKey, "backend", backendAddr, "old", oldState, "new", newState)
		applier.OnHealthChange(vipKey)
	})
	if err := hcEngine.Start(ctx); err != nil {
		logger.Error("failed to start health check engine", "error", err)
		return 1
	}
	defer hcEngine.Stop()

	var agentMetrics *observability.Metrics
	if cfg.Metrics.Enabled {
		agentMetrics, err = observability.NewMetrics(prometheus.DefaultRegisterer, hcEngine, logger)
		if err != nil {
			logger.Error("failed to register agent metrics", "error", err)
			return 1
		}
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
			logger.Info("data plane reconnected; re-applying last good snapshot")
			applier.ReconcileAll(ctx)
		})
	}

	client, err := stateless.NewClient(stateless.ClientConfig{
		Endpoint:          cfg.Controller.Endpoint,
		CertFile:          cfg.Controller.CertFile,
		KeyFile:           cfg.Controller.KeyFile,
		CAFile:            cfg.Controller.CAFile,
		AgentUUID:         cfg.Controller.AgentUUID,
		TargetRef:         cfg.Controller.TargetRef,
		ClusterRef:        cfg.Controller.ClusterRef,
		NodeName:          cfg.Controller.NodeName,
		Version:           cfg.Controller.Version,
		Capabilities:      cfg.Controller.Capabilities,
		HeartbeatInterval: cfg.Controller.HeartbeatInterval,
		StatusFreshness:   cfg.Controller.StatusFreshness,
		ReconnectMin:      cfg.Controller.ReconnectMin,
		ReconnectMax:      cfg.Controller.ReconnectMax,
	}, applier, logger)
	if err != nil {
		logger.Error("failed to create Controller client", "error", err)
		return 1
	}
	defer func() {
		if err := client.Close(); err != nil {
			logger.Error("failed to close Controller client", "error", err)
		}
	}()

	healthState := newAgentHTTPHealthState()
	healthState.SetStatusProvider(func() stateless.SyncStatus { return client.Status(time.Now()) })
	if agentMetrics != nil {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				status := client.Status(time.Now())
				agentMetrics.UpdateControllerSync(status.Connected, status.Fresh, status.LastSync, status.LastContact, status.AppliedRevision)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	metricsServer := newAgentHTTPServer(cfg.Metrics, logger, healthState)
	metricsErrCh := startAgentHTTPServer(metricsServer, cfg.Metrics, logger)
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := metricsServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("failed to shutdown agent HTTP server", "error", err)
		}
	}()

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		_ = client.Run(ctx, func() {
			healthState.SetReady(true)
		})
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	exitCode := 0
	select {
	case sig := <-sigCh:
		logger.Info("received signal, shutting down", "signal", sig)
	case err := <-metricsErrCh:
		logger.Error("agent HTTP server exited with error", "error", err)
		exitCode = 1
	case <-clientDone:
		logger.Info("Controller client loop stopped")
	}
	cancel()
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
	}
	return exitCode
}
