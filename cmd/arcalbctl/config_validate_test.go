package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validControllerConfig = `grpc:
  listenAddress: ":9443"
  certFile: server.crt
  keyFile: server.key
  clientCAFile: ca.crt
  managementIdentities: [operator]
storage:
  type: etcd
  etcd:
    endpoints: ["http://127.0.0.1:2379"]
`

const validAgentConfig = `agent:
  id: lb03
  source: kubernetes
dataplane:
  type: noop
routing:
  enabled: false
  type: noop
`

func writeTempConfig(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestConfigValidateAcceptsValidFiles(t *testing.T) {
	controller := writeTempConfig(t, "controller.yaml", validControllerConfig)
	agent := writeTempConfig(t, "agent.yaml", validAgentConfig)
	if got := validateControllerConfigFile(controller); !got.Valid || len(got.Errors) != 0 {
		t.Fatalf("controller validation = %+v, want valid", got)
	}
	if got := validateAgentConfigFile(agent); !got.Valid || len(got.Errors) != 0 {
		t.Fatalf("agent validation = %+v, want valid", got)
	}
}

func TestConfigValidateIdentifiesUnknownField(t *testing.T) {
	path := writeTempConfig(t, "agent.yaml", validAgentConfig+"\nunknownField: value\n")
	result := validateAgentConfigFile(path)
	if result.Valid || len(result.Errors) == 0 {
		t.Fatalf("result = %+v, want invalid", result)
	}
	found := false
	for _, detail := range result.Errors {
		if detail.Field == "unknownField" {
			found = true
		}
	}
	if !found {
		t.Fatalf("errors = %+v, want unknownField identified", result.Errors)
	}
}

func TestConfigValidateIdentifiesMissingAndInvalidFields(t *testing.T) {
	agentPath := writeTempConfig(t, "agent.yaml", `agent:
  id: lb03
  source: controller
dataplane:
  type: noop
routing:
  enabled: false
  type: noop
`)
	result := validateAgentConfigFile(agentPath)
	if result.Valid || len(result.Errors) == 0 {
		t.Fatalf("agent result = %+v, want invalid", result)
	}
	if result.Errors[0].Field != "controller.endpoint" || !strings.Contains(result.Errors[0].Message, "controller.endpoint is required") {
		t.Fatalf("agent errors = %+v", result.Errors)
	}

	controllerPath := writeTempConfig(t, "controller.yaml", strings.Replace(validControllerConfig, "  certFile: server.crt\n", "", 1))
	result = validateControllerConfigFile(controllerPath)
	if result.Valid || len(result.Errors) == 0 {
		t.Fatalf("controller result = %+v, want invalid", result)
	}
	if result.Errors[0].Field != "grpc.certFile" {
		t.Fatalf("controller errors = %+v, want grpc.certFile", result.Errors)
	}

	badMetrics := writeTempConfig(t, "metrics.yaml", strings.Replace(validControllerConfig, "storage:", "metrics:\n  path: metrics\nstorage:", 1))
	result = validateControllerConfigFile(badMetrics)
	if result.Valid || len(result.Errors) == 0 || result.Errors[0].Field != "metrics.path" {
		t.Fatalf("metrics errors = %+v, want metrics.path", result.Errors)
	}
}

func TestConfigValidateRedactsSecrets(t *testing.T) {
	secret := "top-secret-password-value"
	path := writeTempConfig(t, "controller.yaml", strings.Replace(validControllerConfig, "storage:\n  type: etcd", "storage:\n  type: "+secret+"\n  mysql:\n    password: "+secret, 1))
	result := validateControllerConfigFile(path)
	if result.Valid || len(result.Errors) == 0 {
		t.Fatalf("result = %+v, want invalid", result)
	}
	if strings.Contains(result.Errors[0].Message, secret) {
		t.Fatalf("secret leaked in error: %+v", result.Errors[0])
	}
	if !strings.Contains(result.Errors[0].Message, "[REDACTED]") {
		t.Fatalf("redaction marker missing: %+v", result.Errors[0])
	}
	if result.Errors[0].Field != "storage.type" {
		t.Fatalf("field = %q, want storage.type", result.Errors[0].Field)
	}
}

func TestConfigValidateIdentifiesDuplicateKey(t *testing.T) {
	path := writeTempConfig(t, "agent.yaml", validAgentConfig+"\nagent:\n  id: duplicate\n")
	result := validateAgentConfigFile(path)
	if result.Valid || len(result.Errors) == 0 {
		t.Fatalf("result = %+v, want invalid", result)
	}
	if result.Errors[0].Field != "agent" {
		t.Fatalf("field = %q, want agent", result.Errors[0].Field)
	}
}
