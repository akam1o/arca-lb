// Command arcalb-controller-v2 runs the v0.16 arca-lb Controller with the
// dedicated etcd storage backend and mTLS gRPC Agent/Management services.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/etcd"
	mysqlstore "github.com/akam1o/arca-lb/internal/controller/store/mysql"
	postgresstore "github.com/akam1o/arca-lb/internal/controller/store/postgres"
	"github.com/akam1o/arca-lb/internal/controller/v2/config"
	"github.com/akam1o/arca-lb/internal/controller/v2/server"
)

var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	var configPath string
	showVersion := flag.Bool("version", false, "Print Controller version and exit")
	flag.StringVar(&configPath, "config", "deploy/config/controller-v2.yaml", "Path to Controller configuration file")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return 0
	}

	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		return 1
	}
	logger := newLogger(cfg.Log)
	slog.SetDefault(logger)
	logger.Info("starting arca-lb Controller", "version", version)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var st store.Store
	switch cfg.Storage.Type {
	case "etcd":
		etcdStore, err := etcd.New(ctx, etcd.Config{
			Endpoints:      cfg.Storage.Etcd.Endpoints,
			KeyPrefix:      cfg.Storage.Etcd.KeyPrefix,
			DialTimeout:    cfg.Storage.Etcd.DialTimeout,
			RequestTimeout: cfg.Storage.Etcd.RequestTimeout,
			TLS:            cfg.Storage.Etcd.TLS,
			CertFile:       cfg.Storage.Etcd.CertFile,
			KeyFile:        cfg.Storage.Etcd.KeyFile,
			CAFile:         cfg.Storage.Etcd.CAFile,
		})
		if err != nil {
			logger.Error("failed to initialize etcd storage", "error", err)
			return 1
		}
		st = etcdStore
	case "mysql":
		mysqlStore, err := mysqlstore.New(ctx, mysqlstore.Config{
			DSN:               cfg.Storage.MySQL.DSNString(),
			WatchPollInterval: cfg.Storage.MySQL.WatchPollInterval,
			MaxOpenConns:      cfg.Storage.MySQL.MaxOpenConns,
			MaxIdleConns:      cfg.Storage.MySQL.MaxIdleConns,
			ConnMaxLifetime:   cfg.Storage.MySQL.ConnMaxLifetime,
		})
		if err != nil {
			logger.Error("failed to initialize MySQL storage", "error", err)
			return 1
		}
		st = mysqlStore
	case "postgres":
		postgresStore, err := postgresstore.New(ctx, postgresstore.Config{
			DSN:               cfg.Storage.Postgres.DSNString(),
			WatchPollInterval: cfg.Storage.Postgres.WatchPollInterval,
			MaxOpenConns:      cfg.Storage.Postgres.MaxOpenConns,
			MaxIdleConns:      cfg.Storage.Postgres.MaxIdleConns,
			ConnMaxLifetime:   cfg.Storage.Postgres.ConnMaxLifetime,
		})
		if err != nil {
			logger.Error("failed to initialize PostgreSQL storage", "error", err)
			return 1
		}
		st = postgresStore
	default:
		logger.Error("unsupported storage type", "type", cfg.Storage.Type)
		return 1
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Error("failed to close storage", "error", err)
		}
	}()

	srv, err := server.New(cfg, st, logger)
	if err != nil {
		logger.Error("failed to create Controller server", "error", err)
		return 1
	}
	restSrv, err := server.NewRESTServer(cfg, srv, logger)
	if err != nil {
		logger.Error("failed to create Controller REST server", "error", err)
		return 1
	}
	var metricsSrv *http.Server
	if strings.TrimSpace(cfg.Metrics.ListenAddress) != "" {
		mux := http.NewServeMux()
		mux.Handle(cfg.Metrics.Path, srv.MetricsHandler())
		metricsSrv = &http.Server{
			Addr:              cfg.Metrics.ListenAddress,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
	}

	errCh := make(chan error, 3)
	go func() {
		logger.Info("starting arca-lb controller", "listen", cfg.GRPC.ListenAddress)
		errCh <- srv.Start()
	}()
	if restSrv != nil {
		go func() {
			logger.Info("starting arca-lb Controller REST API", "listen", cfg.REST.ListenAddress)
			errCh <- restSrv.Start()
		}()
	}
	if metricsSrv != nil {
		go func() {
			logger.Info("starting arca-lb Controller metrics", "listen", cfg.Metrics.ListenAddress, "path", cfg.Metrics.Path)
			errCh <- metricsSrv.ListenAndServe()
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	exitCode := 0
	select {
	case sig := <-sigCh:
		logger.Info("received signal, shutting down", "signal", sig)
	case err := <-errCh:
		if err != nil {
			logger.Error("Controller server stopped with error", "error", err)
			exitCode = 1
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if restSrv != nil {
		if err := restSrv.Stop(shutdownCtx); err != nil {
			logger.Warn("failed to stop REST server gracefully", "error", err)
		}
	}
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("failed to stop metrics server gracefully", "error", err)
		}
	}
	if err := srv.Stop(shutdownCtx); err != nil {
		logger.Warn("failed to stop gRPC server gracefully", "error", err)
	}
	return exitCode
}

func newLogger(cfg config.LogConfig) *slog.Logger {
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
	if cfg.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}
