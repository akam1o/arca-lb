package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadConfigAppliesDefaultsAndValidatesMTLS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.yaml")
	data := []byte(`grpc:
  listenAddress: ":9444"
  certFile: server.crt
  keyFile: server.key
  clientCAFile: ca.crt
  managementIdentities: [operator]
storage:
  type: etcd
  etcd:
    endpoints: ["http://127.0.0.1:2379"]
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.GRPC.ListenAddress != ":9444" || len(cfg.GRPC.ManagementIdentities) != 1 {
		t.Fatalf("grpc config = %+v", cfg.GRPC)
	}
	if cfg.Storage.Etcd.KeyPrefix != "/arca-lb/controller/v1" || cfg.Storage.Etcd.DialTimeout != 5*time.Second || cfg.Storage.Etcd.RequestTimeout != 5*time.Second {
		t.Fatalf("etcd defaults = %+v", cfg.Storage.Etcd)
	}
	if cfg.Log.Level != "info" || cfg.Log.Format != "json" {
		t.Fatalf("log defaults = %+v", cfg.Log)
	}
	if cfg.Metrics.Path != "/metrics" || cfg.Metrics.ListenAddress != "" {
		t.Fatalf("metrics defaults = %+v", cfg.Metrics)
	}

	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("grpc:\n  listenAddress: \":9444\"\n  certFile: server.crt\n  keyFile: server.key\nstorage:\n  type: etcd\n  etcd:\n    endpoints: [http://127.0.0.1:2379]\n"), 0600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := LoadConfig(badPath); err == nil {
		t.Fatal("LoadConfig accepted config without clientCAFile")
	}
	badMetrics := filepath.Join(dir, "bad-metrics.yaml")
	if err := os.WriteFile(badMetrics, []byte("grpc:\n  listenAddress: \":9444\"\n  certFile: server.crt\n  keyFile: server.key\n  clientCAFile: ca.crt\nmetrics:\n  path: metrics\nstorage:\n  type: etcd\n  etcd:\n    endpoints: [http://127.0.0.1:2379]\n"), 0600); err != nil {
		t.Fatalf("write bad metrics config: %v", err)
	}
	if _, err := LoadConfig(badMetrics); err == nil {
		t.Fatal("LoadConfig accepted metrics.path without leading slash")
	}
}

func TestValidateRejectsUnknownStorageAndTLSWithoutCA(t *testing.T) {
	cfg := &Config{
		GRPC: GRPCConfig{ListenAddress: ":9443", CertFile: "s.crt", KeyFile: "s.key", ClientCAFile: "ca.crt"},
		Storage: StorageConfig{Type: "etcd", Etcd: EtcdConfig{
			Endpoints: []string{"https://127.0.0.1:2379"}, TLS: true, DialTimeout: time.Second, RequestTimeout: time.Second,
		}},
		Log: LogConfig{Level: "info", Format: "json"},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted etcd TLS without CA file")
	}
	cfg.Storage.Etcd.CAFile = "etcd-ca.crt"
	cfg.Storage.Type = "memory"
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted unsupported storage type")
	}
}

func TestLoadControllerExampleConfig(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "deploy", "config", "controller-v2.yaml")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(%s): %v", path, err)
	}
	if cfg.Storage.Type != "etcd" || len(cfg.GRPC.ManagementIdentities) != 1 || cfg.GRPC.ManagementIdentities[0] != "operator" {
		t.Fatalf("example controller config = grpc=%+v storage=%+v", cfg.GRPC, cfg.Storage)
	}
}

func TestLoadConfigAuthorizationPolicies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.yaml")
	data := []byte(`grpc:
  listenAddress: ":9444"
  certFile: server.crt
  keyFile: server.key
  clientCAFile: ca.crt
  managementIdentities: [operator, tenant-a]
authorization:
  targetPolicies:
    - identity: operator
      targets: ["*"]
    - identity: tenant-a
      targets: [tokyo-k8s]
storage:
  type: etcd
  etcd:
    endpoints: ["http://127.0.0.1:2379"]
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Authorization.TargetPolicies) != 2 || cfg.Authorization.TargetPolicies[1].Identity != "tenant-a" || cfg.Authorization.TargetPolicies[1].Targets[0] != "tokyo-k8s" {
		t.Fatalf("authorization policies = %+v", cfg.Authorization.TargetPolicies)
	}
	for name, content := range map[string]string{
		"duplicate": `grpc: {listenAddress: ":9444", certFile: s.crt, keyFile: s.key, clientCAFile: ca.crt}
authorization:
  targetPolicies:
    - identity: operator
      targets: ["*"]
    - identity: operator
      targets: [target-a]
storage: {type: etcd, etcd: {endpoints: ["http://127.0.0.1:2379"]}}`,
		"empty-targets": `grpc: {listenAddress: ":9444", certFile: s.crt, keyFile: s.key, clientCAFile: ca.crt}
authorization:
  targetPolicies:
    - identity: operator
      targets: []
storage: {type: etcd, etcd: {endpoints: ["http://127.0.0.1:2379"]}}`,
	} {
		bad := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(bad, []byte(content), 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if _, err := LoadConfig(bad); err == nil {
			t.Fatalf("LoadConfig accepted invalid authorization policy %s", name)
		}
	}
}
