package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadV2Config_Defaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	// Minimal config
	content := `
agent:
  id: test-agent
dataplane:
  type: noop
routing:
  type: noop
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadV2Config(cfgPath)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}

	if cfg.Agent.ID != "test-agent" {
		t.Errorf("Agent.ID = %q, want test-agent", cfg.Agent.ID)
	}
	if cfg.DataPlane.Type != "noop" {
		t.Errorf("DataPlane.Type = %q, want noop", cfg.DataPlane.Type)
	}
	// Check defaults
	if cfg.Routing.Type != "noop" {
		t.Errorf("Routing.Type = %q, want noop", cfg.Routing.Type)
	}
	if cfg.HealthCheck.WorkerCount != 4 {
		t.Errorf("HealthCheck.WorkerCount = %d, want 4", cfg.HealthCheck.WorkerCount)
	}
	if cfg.Metrics.Address != "127.0.0.1:9090" {
		t.Errorf("Metrics.Address = %q, want 127.0.0.1:9090", cfg.Metrics.Address)
	}
	if cfg.Kubernetes.QPS != 50 {
		t.Errorf("Kubernetes.QPS = %v, want 50", cfg.Kubernetes.QPS)
	}
	if cfg.Kubernetes.Burst != 100 {
		t.Errorf("Kubernetes.Burst = %d, want 100", cfg.Kubernetes.Burst)
	}
	if cfg.Metrics.VPPStatsInterval != 10*time.Second {
		t.Errorf("Metrics.VPPStatsInterval = %s, want 10s", cfg.Metrics.VPPStatsInterval)
	}
	if cfg.Metrics.VPPCLISocket != "/run/vpp/cli.sock" {
		t.Errorf("Metrics.VPPCLISocket = %q, want /run/vpp/cli.sock", cfg.Metrics.VPPCLISocket)
	}
	if cfg.Rollout.LeaseDuration == 0 {
		t.Error("Rollout.LeaseDuration should default")
	}
	if cfg.Rollout.RetryInterval == 0 {
		t.Error("Rollout.RetryInterval should default")
	}
	if cfg.Agent.StatusTTL != 2*time.Minute {
		t.Errorf("Agent.StatusTTL = %s, want 2m", cfg.Agent.StatusTTL)
	}
	if cfg.Log.Level != "info" {
		t.Errorf("Log.Level = %q, want info", cfg.Log.Level)
	}
	if cfg.Log.Format != "json" {
		t.Errorf("Log.Format = %q, want json", cfg.Log.Format)
	}
	if cfg.Telemetry.OTLPInsecure {
		t.Error("Telemetry.OTLPInsecure = true, want false")
	}
}

func TestLoadV2ConfigRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: test-agent
  status_ttl_seconds: 120
dataplane:
  type: noop
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadV2Config(cfgPath)
	if err == nil || !strings.Contains(err.Error(), "field status_ttl_seconds not found") {
		t.Fatalf("LoadV2Config error = %v, want unknown field error", err)
	}
}

func TestLoadV2ConfigRejectsDuplicateYAMLKeys(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: test-agent
dataplane:
  type: vpp
  vpp:
    encap_type: L3DSR
    encap_type: GRE4
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadV2Config(cfgPath)
	if err == nil || !strings.Contains(err.Error(), `duplicate yaml key "dataplane.vpp.encap_type"`) {
		t.Fatalf("LoadV2Config error = %v, want duplicate yaml key error", err)
	}
}

func TestLoadV2ConfigRejectsMultipleYAMLDocuments(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: test-agent
dataplane:
  type: noop
---
dataplane:
  type: vpp
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadV2Config(cfgPath)
	if err == nil || !strings.Contains(err.Error(), "multiple yaml documents are not supported") {
		t.Fatalf("LoadV2Config error = %v, want multiple yaml document error", err)
	}
}

func TestLoadV2Config_EnvOverride(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: original-id
dataplane:
  type: noop
routing:
  type: noop
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARCA_AGENT_ID", "env-override-id")
	t.Setenv("ARCA_DATAPLANE_TYPE", "vpp")
	t.Setenv("ARCA_ROLLOUT_ENABLED", "true")
	t.Setenv("ARCA_ROLLOUT_LEASE_NAMESPACE", "rollout-ns")
	t.Setenv("ARCA_AGENT_STATUS_TTL", "5m")
	t.Setenv("ARCA_OTLP_ENDPOINT", "collector.example.com:4317")
	t.Setenv("ARCA_OTLP_INSECURE", "true")

	cfg, err := LoadV2Config(cfgPath)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}

	if cfg.Agent.ID != "env-override-id" {
		t.Errorf("Agent.ID = %q, want env-override-id", cfg.Agent.ID)
	}
	if cfg.DataPlane.Type != "vpp" {
		t.Errorf("DataPlane.Type = %q, want vpp", cfg.DataPlane.Type)
	}
	if !cfg.Rollout.Enabled {
		t.Error("Rollout.Enabled = false, want true")
	}
	if cfg.Rollout.LeaseNamespace != "rollout-ns" {
		t.Errorf("Rollout.LeaseNamespace = %q, want rollout-ns", cfg.Rollout.LeaseNamespace)
	}
	if cfg.Agent.StatusTTL != 5*time.Minute {
		t.Errorf("Agent.StatusTTL = %s, want 5m", cfg.Agent.StatusTTL)
	}
	if cfg.Telemetry.OTLPEndpoint != "collector.example.com:4317" {
		t.Errorf("Telemetry.OTLPEndpoint = %q, want collector.example.com:4317", cfg.Telemetry.OTLPEndpoint)
	}
	if !cfg.Telemetry.OTLPInsecure {
		t.Error("Telemetry.OTLPInsecure = false, want true")
	}
}

func TestLoadV2ConfigParsesTypedVPPConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: test-agent
dataplane:
  type: vpp
  vpp:
    socket_path: /tmp/vpp.sock
    connect_timeout: 2s
    api_timeout: 4s
    reconnect_interval: 3
    encap_type: GRE4
    dscp: 12
    service_type: NODEPORT
    new_flows_table_length: 131072
    fail_on_all_backends_down: true
    state_verification_interval: 45s
    retained_vip_tuning_drift_policy: preserve
    retained_vip_tuning_drift_drain: 11s
    rolling_recreate_drain: 12s
routing:
  type: noop
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadV2Config(cfgPath)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}

	vpp := cfg.DataPlane.VPPConfig
	if vpp.SocketPath != "/tmp/vpp.sock" {
		t.Fatalf("SocketPath = %q, want /tmp/vpp.sock", vpp.SocketPath)
	}
	if vpp.ConnectTimeout != 2*time.Second {
		t.Fatalf("ConnectTimeout = %s, want 2s", vpp.ConnectTimeout)
	}
	if vpp.APITimeout != 4*time.Second {
		t.Fatalf("APITimeout = %s, want 4s", vpp.APITimeout)
	}
	if vpp.ReconnectInterval != 3*time.Second {
		t.Fatalf("ReconnectInterval = %s, want 3s", vpp.ReconnectInterval)
	}
	if vpp.EncapType != "GRE4" {
		t.Fatalf("EncapType = %q, want GRE4", vpp.EncapType)
	}
	if vpp.DSCP != 12 {
		t.Fatalf("DSCP = %d, want 12", vpp.DSCP)
	}
	if vpp.ServiceType != "NODEPORT" {
		t.Fatalf("ServiceType = %q, want NODEPORT", vpp.ServiceType)
	}
	if vpp.NewFlowsTableLength != 131072 {
		t.Fatalf("NewFlowsTableLength = %d, want 131072", vpp.NewFlowsTableLength)
	}
	if !vpp.FailOnAllBackendsDown {
		t.Fatal("FailOnAllBackendsDown = false, want true")
	}
	if vpp.StateVerificationInterval != 45*time.Second {
		t.Fatalf("StateVerificationInterval = %s, want 45s", vpp.StateVerificationInterval)
	}
	if vpp.RetainedVIPTuningDriftPolicy != "preserve" {
		t.Fatalf("RetainedVIPTuningDriftPolicy = %q, want preserve", vpp.RetainedVIPTuningDriftPolicy)
	}
	if vpp.RetainedVIPTuningDriftDrain != 11*time.Second {
		t.Fatalf("RetainedVIPTuningDriftDrain = %s, want 11s", vpp.RetainedVIPTuningDriftDrain)
	}
	if vpp.RollingRecreateDrain != 12*time.Second {
		t.Fatalf("RollingRecreateDrain = %s, want 12s", vpp.RollingRecreateDrain)
	}
}

func TestLoadV2ConfigTracksUnsetVPPSettingsSeparatelyFromDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: test-agent
dataplane:
  type: vpp
  vpp:
    socket_path: /tmp/vpp.sock
routing:
  type: noop
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadV2Config(cfgPath)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}

	if cfg.DataPlane.VPP == nil {
		t.Fatal("DataPlane.VPP = nil, want parsed VPP settings")
	}
	if cfg.DataPlane.VPP.SocketPath == nil || *cfg.DataPlane.VPP.SocketPath != "/tmp/vpp.sock" {
		t.Fatalf("DataPlane.VPP.SocketPath = %v, want /tmp/vpp.sock", cfg.DataPlane.VPP.SocketPath)
	}
	if cfg.DataPlane.VPP.DSCP != nil {
		t.Fatalf("DataPlane.VPP.DSCP = %v, want nil for unset field", *cfg.DataPlane.VPP.DSCP)
	}
	if cfg.DataPlane.VPP.ConnectTimeout != nil {
		t.Fatalf("DataPlane.VPP.ConnectTimeout = %s, want nil for unset field", *cfg.DataPlane.VPP.ConnectTimeout)
	}
	if cfg.DataPlane.VPPConfig.SocketPath != "/tmp/vpp.sock" {
		t.Fatalf("VPPConfig.SocketPath = %q, want /tmp/vpp.sock", cfg.DataPlane.VPPConfig.SocketPath)
	}
	if cfg.DataPlane.VPPConfig.DSCP != 10 {
		t.Fatalf("VPPConfig.DSCP = %d, want default 10", cfg.DataPlane.VPPConfig.DSCP)
	}
	if cfg.DataPlane.VPPConfig.ConnectTimeout != 10*time.Second {
		t.Fatalf("VPPConfig.ConnectTimeout = %s, want default 10s", cfg.DataPlane.VPPConfig.ConnectTimeout)
	}
}

func TestLoadV2ConfigRejectsInvalidEnvOverrides(t *testing.T) {
	tests := []struct {
		name    string
		envName string
		value   string
	}{
		{
			name:    "agent status ttl",
			envName: "ARCA_AGENT_STATUS_TTL",
			value:   "later",
		},
		{
			name:    "otlp insecure",
			envName: "ARCA_OTLP_INSECURE",
			value:   "definitely",
		},
		{
			name:    "rollout enabled",
			envName: "ARCA_ROLLOUT_ENABLED",
			value:   "sometimes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")

			content := `
agent:
  id: test-agent
dataplane:
  type: noop
`
			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			t.Setenv(tt.envName, tt.value)

			_, err := LoadV2Config(cfgPath)
			if err == nil || !strings.Contains(err.Error(), tt.envName) {
				t.Fatalf("LoadV2Config error = %v, want %s validation error", err, tt.envName)
			}
		})
	}
}

func TestLoadV2Config_TelemetryInsecureYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
agent:
  id: test-agent
dataplane:
  type: noop
telemetry:
  otlpEndpoint: collector.example.com:4317
  otlpInsecure: true
routing:
  type: noop
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadV2Config(cfgPath)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}

	if cfg.Telemetry.OTLPEndpoint != "collector.example.com:4317" {
		t.Errorf("Telemetry.OTLPEndpoint = %q, want collector.example.com:4317", cfg.Telemetry.OTLPEndpoint)
	}
	if !cfg.Telemetry.OTLPInsecure {
		t.Error("Telemetry.OTLPInsecure = false, want true")
	}
}

func TestLoadV2Config_InvalidDataPlaneType(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")

	content := `
dataplane:
  type: invalid
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadV2Config(cfgPath)
	if err == nil {
		t.Fatal("expected validation error for invalid dataplane type")
	}
}

func TestLoadV2ConfigRequiresExplicitRuntimeBackendTypes(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "missing dataplane type",
			yaml: `
agent:
  id: test-agent
routing:
  type: noop
`,
			wantErr: "dataplane.type is required",
		},
		{
			name: "missing routing type",
			yaml: `
agent:
  id: test-agent
dataplane:
  type: noop
`,
			wantErr: "routing.type is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")
			if err := os.WriteFile(cfgPath, []byte(tt.yaml), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadV2Config(cfgPath)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadV2Config error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadV2Config_InvalidAgentID(t *testing.T) {
	tests := []struct {
		name    string
		agentID string
	}{
		{
			name:    "blank",
			agentID: "  ",
		},
		{
			name:    "whitespace",
			agentID: "agent one",
		},
		{
			name:    "control character",
			agentID: "agent\none",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")

			content := `
agent:
  id: "` + tt.agentID + `"
dataplane:
  type: noop
`
			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadV2Config(cfgPath)
			if err == nil {
				t.Fatal("expected validation error for invalid agent id")
			}
			if !strings.Contains(err.Error(), "agent.id") {
				t.Fatalf("LoadV2Config error = %q, want it to contain agent.id", err)
			}
		})
	}
}

func TestLoadV2Config_InvalidHealthCheckSettings(t *testing.T) {
	tests := []struct {
		name       string
		healthYAML string
		wantErr    string
	}{
		{
			name:       "negative worker count",
			healthYAML: "workerCount: -1\n",
			wantErr:    "healthCheck.workerCount",
		},
		{
			name:       "negative max concurrent checks",
			healthYAML: "maxConcurrentChecks: -1\n",
			wantErr:    "healthCheck.maxConcurrentChecks",
		},
		{
			name:       "negative default timeout",
			healthYAML: "defaultTimeout: -1s\n",
			wantErr:    "healthCheck.defaultTimeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")
			content := "agent:\n  id: test-agent\ndataplane:\n  type: noop\nhealthCheck:\n"
			for _, line := range strings.Split(strings.TrimSuffix(tt.healthYAML, "\n"), "\n") {
				content += "  " + line + "\n"
			}

			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadV2Config(cfgPath)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadV2Config error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadV2Config_InvalidMetricsPath(t *testing.T) {
	tests := []struct {
		name        string
		metricsYAML string
		wantErr     string
	}{
		{
			name:        "relative path",
			metricsYAML: "enabled: true\npath: metrics\n",
			wantErr:     "metrics.path",
		},
		{
			name:        "health path conflict",
			metricsYAML: "enabled: true\npath: /health\n",
			wantErr:     "metrics.path",
		},
		{
			name:        "liveness path conflict",
			metricsYAML: "enabled: true\npath: /livez\n",
			wantErr:     "metrics.path",
		},
		{
			name:        "readiness path conflict",
			metricsYAML: "enabled: true\npath: /readyz\n",
			wantErr:     "metrics.path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")
			content := "agent:\n  id: test-agent\ndataplane:\n  type: noop\nrouting:\n  type: noop\nmetrics:\n"
			for _, line := range strings.Split(strings.TrimSuffix(tt.metricsYAML, "\n"), "\n") {
				content += "  " + line + "\n"
			}

			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadV2Config(cfgPath)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadV2Config error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadV2Config_InvalidDurationSettings(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "negative kubernetes resync interval",
			yaml: `
kubernetes:
  resyncInterval: -1s
`,
			wantErr: "kubernetes.resyncInterval",
		},
		{
			name: "negative routing command timeout",
			yaml: `
routing:
  type: noop
  cmdTimeout: -1s
`,
			wantErr: "routing.cmdTimeout",
		},
		{
			name: "negative rollout lease duration",
			yaml: `
rollout:
  leaseDuration: -1s
`,
			wantErr: "rollout.leaseDuration",
		},
		{
			name: "negative rollout retry interval",
			yaml: `
rollout:
  retryInterval: -1s
`,
			wantErr: "rollout.retryInterval",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")
			content := "agent:\n  id: test-agent\ndataplane:\n  type: noop\n"
			if !strings.Contains(tt.yaml, "\nrouting:") {
				content += "routing:\n  type: noop\n"
			}
			content += tt.yaml

			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadV2Config(cfgPath)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %q, want to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadV2Config_InvalidVPPSettings(t *testing.T) {
	tests := []struct {
		name    string
		vppYAML string
		wantErr string
	}{
		{
			name:    "unknown setting",
			vppYAML: "socketPath: /run/vpp/api.sock\n",
			wantErr: "dataplane.vpp.socketPath",
		},
		{
			name:    "invalid encap type",
			vppYAML: "encap_type: L3dsr\n",
			wantErr: "dataplane.vpp.encap_type",
		},
		{
			name:    "invalid service type",
			vppYAML: "service_type: ClusterIP\n",
			wantErr: "dataplane.vpp.service_type",
		},
		{
			name:    "dscp wraps uint8",
			vppYAML: "dscp: 300\n",
			wantErr: "dataplane.vpp.dscp",
		},
		{
			name:    "zero flow table length",
			vppYAML: "new_flows_table_length: 0\n",
			wantErr: "dataplane.vpp.new_flows_table_length",
		},
		{
			name:    "flow table length wraps uint32",
			vppYAML: "new_flows_table_length: 4294967296\n",
			wantErr: "dataplane.vpp.new_flows_table_length",
		},
		{
			name:    "flow table length is not power of two",
			vppYAML: "new_flows_table_length: 65537\n",
			wantErr: "dataplane.vpp.new_flows_table_length",
		},
		{
			name:    "invalid fail on all backends down",
			vppYAML: "fail_on_all_backends_down: eventually\n",
			wantErr: "dataplane.vpp.fail_on_all_backends_down",
		},
		{
			name:    "invalid connect timeout",
			vppYAML: "connect_timeout: eventually\n",
			wantErr: "dataplane.vpp.connect_timeout",
		},
		{
			name:    "invalid API timeout",
			vppYAML: "api_timeout: eventually\n",
			wantErr: "dataplane.vpp.api_timeout",
		},
		{
			name:    "zero API timeout",
			vppYAML: "api_timeout: 0s\n",
			wantErr: "dataplane.vpp.api_timeout",
		},
		{
			name:    "zero reconnect interval",
			vppYAML: "reconnect_interval: 0s\n",
			wantErr: "dataplane.vpp.reconnect_interval",
		},
		{
			name:    "invalid retained tuning drift policy",
			vppYAML: "retained_vip_tuning_drift_policy: rolling-recreate\n",
			wantErr: "dataplane.vpp.retained_vip_tuning_drift_policy",
		},
		{
			name:    "invalid state verification interval",
			vppYAML: "state_verification_interval: eventually\n",
			wantErr: "dataplane.vpp.state_verification_interval",
		},
		{
			name:    "zero state verification interval",
			vppYAML: "state_verification_interval: 0s\n",
			wantErr: "dataplane.vpp.state_verification_interval",
		},
		{
			name:    "negative retained tuning drift drain",
			vppYAML: "retained_vip_tuning_drift_drain: -1s\n",
			wantErr: "dataplane.vpp.retained_vip_tuning_drift_drain",
		},
		{
			name:    "zero retained tuning drift drain",
			vppYAML: "retained_vip_tuning_drift_drain: 0s\n",
			wantErr: "dataplane.vpp.retained_vip_tuning_drift_drain",
		},
		{
			name:    "invalid rolling recreate drain",
			vppYAML: "rolling_recreate_drain: eventually\n",
			wantErr: "dataplane.vpp.rolling_recreate_drain",
		},
		{
			name:    "negative rolling recreate drain",
			vppYAML: "rolling_recreate_drain: -1s\n",
			wantErr: "dataplane.vpp.rolling_recreate_drain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "agent.yaml")
			content := "agent:\n  id: test-agent\ndataplane:\n  type: vpp\n  vpp:\n"
			for _, line := range strings.Split(strings.TrimSuffix(tt.vppYAML, "\n"), "\n") {
				content += "    " + line + "\n"
			}

			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadV2Config(cfgPath)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadV2Config error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadV2Config_InvalidKubernetesQPS(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "agent:\n  id: test-agent\ndataplane:\n  type: noop\nrouting:\n  type: noop\nkubernetes:\n  qps: -1\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadV2Config(cfgPath); err == nil || !strings.Contains(err.Error(), "kubernetes.qps") {
		t.Fatalf("LoadV2Config error = %v, want kubernetes.qps validation error", err)
	}
}

func TestLoadV2Config_InvalidMetricsVPPStatsInterval(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "agent:\n  id: test-agent\ndataplane:\n  type: noop\nrouting:\n  type: noop\nmetrics:\n  vppStatsInterval: -1s\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadV2Config(cfgPath); err == nil || !strings.Contains(err.Error(), "metrics.vppStatsInterval") {
		t.Fatalf("LoadV2Config error = %v, want metrics.vppStatsInterval validation error", err)
	}
}

func TestLoadV2Config_MissingFile(t *testing.T) {
	_, err := LoadV2Config("/nonexistent/path.yaml")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestLoadV2Config_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bad.yaml")

	if err := os.WriteFile(cfgPath, []byte(":::invalid"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadV2Config(cfgPath)
	if err == nil {
		t.Fatal("expected error for invalid YAML")
	}
}

func TestLoadV2ConfigControllerSourceRequiresOnlyControllerCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "controller-agent.yaml")
	data := []byte(`agent:
  id: lb01
  source: controller
  storePath: /nonexistent/agent.db
controller:
  endpoint: controller.example.test:9443
  certFile: /etc/arca-lb/agent/client.crt
  keyFile: /etc/arca-lb/agent/client.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: k8s-a
  clusterRef: public
  nodeName: lb01
dataplane:
  type: noop
routing:
  type: noop
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadV2Config(path)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}
	if cfg.Agent.Source != "controller" || cfg.Controller.Endpoint != "controller.example.test:9443" {
		t.Fatalf("controller config = source=%q endpoint=%q", cfg.Agent.Source, cfg.Controller.Endpoint)
	}
	if cfg.Controller.Version != "0.18.0" || cfg.Controller.HeartbeatInterval != 10*time.Second || cfg.Controller.StatusFreshness != 30*time.Second {
		t.Fatalf("controller defaults = version=%q heartbeat=%s freshness=%s", cfg.Controller.Version, cfg.Controller.HeartbeatInterval, cfg.Controller.StatusFreshness)
	}
	if len(cfg.Controller.Capabilities) == 0 {
		t.Fatal("controller capabilities default not applied")
	}

	badPath := filepath.Join(dir, "bad-controller-agent.yaml")
	bad := []byte(`agent:
  id: lb01
  source: controller
controller:
  targetRef: k8s-a
  clusterRef: public
dataplane:
  type: noop
routing:
  type: noop
`)
	if err := os.WriteFile(badPath, bad, 0600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := LoadV2Config(badPath); err == nil {
		t.Fatal("LoadV2Config accepted controller source without endpoint/credentials")
	}
}

func TestLoadV2ConfigBareMetalControllerExample(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "config", "agent-controller.example.yaml")
	cfg, err := LoadV2Config(path)
	if err != nil {
		t.Fatalf("LoadV2Config(%s): %v", path, err)
	}
	if cfg.Agent.Source != "controller" || cfg.Controller.TargetRef != "baremetal-site" || cfg.Controller.ClusterRef != "default" {
		t.Fatalf("example controller config = %+v", cfg.Controller)
	}
	if cfg.DataPlane.Type != "vpp" || cfg.Routing.Type != "frr" {
		t.Fatalf("example dataplane/routing = %s/%s", cfg.DataPlane.Type, cfg.Routing.Type)
	}
}

func TestLoadV2ConfigControllerSourceAllowsAutoClusterRef(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auto-cluster-agent.yaml")
	data := []byte(`agent:
  id: lb01
  source: controller
controller:
  endpoint: controller.example.test:9443
  certFile: client.crt
  keyFile: client.key
  caFile: ca.crt
  targetRef: tokyo-k8s
  statusFreshness: 45s
dataplane:
  type: noop
routing:
  type: noop
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadV2Config(path)
	if err != nil {
		t.Fatalf("LoadV2Config: %v", err)
	}
	if cfg.Controller.ClusterRef != "" || cfg.Controller.NodeName != "lb01" || cfg.Controller.StatusFreshness != 45*time.Second {
		t.Fatalf("auto cluster config = %+v", cfg.Controller)
	}
}
