// Package config loads the v0.16 Controller configuration.
package config

import (
	"bytes"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the Controller configuration.
type Config struct {
	GRPC    GRPCConfig    `yaml:"grpc"`
	Storage StorageConfig `yaml:"storage"`
	Log     LogConfig     `yaml:"log"`
}

// GRPCConfig configures the Controller's mTLS gRPC listener.
type GRPCConfig struct {
	ListenAddress        string   `yaml:"listenAddress"`
	CertFile             string   `yaml:"certFile"`
	KeyFile              string   `yaml:"keyFile"`
	ClientCAFile         string   `yaml:"clientCAFile"`
	ManagementIdentities []string `yaml:"managementIdentities"`
}

// StorageConfig selects the Controller storage backend.
type StorageConfig struct {
	Type string     `yaml:"type"`
	Etcd EtcdConfig `yaml:"etcd"`
}

// EtcdConfig configures the dedicated arca-lb etcd backend.
type EtcdConfig struct {
	Endpoints      []string      `yaml:"endpoints"`
	KeyPrefix      string        `yaml:"keyPrefix"`
	TLS            bool          `yaml:"tls"`
	CertFile       string        `yaml:"certFile"`
	KeyFile        string        `yaml:"keyFile"`
	CAFile         string        `yaml:"caFile"`
	DialTimeout    time.Duration `yaml:"dialTimeout"`
	RequestTimeout time.Duration `yaml:"requestTimeout"`
}

// LogConfig configures logging.
type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// LoadConfig reads and validates the Controller configuration.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}
	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.GRPC.ListenAddress == "" {
		c.GRPC.ListenAddress = ":9443"
	}
	if c.Storage.Type == "" {
		c.Storage.Type = "etcd"
	}
	if c.Storage.Etcd.KeyPrefix == "" {
		c.Storage.Etcd.KeyPrefix = "/arca-lb/controller/v1"
	}
	if c.Storage.Etcd.DialTimeout == 0 {
		c.Storage.Etcd.DialTimeout = 5 * time.Second
	}
	if c.Storage.Etcd.RequestTimeout == 0 {
		c.Storage.Etcd.RequestTimeout = 5 * time.Second
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "json"
	}
}

// Validate validates the Controller configuration.
func (c *Config) Validate() error {
	if c.GRPC.ListenAddress == "" {
		return fmt.Errorf("grpc.listenAddress is required")
	}
	if c.GRPC.CertFile == "" || c.GRPC.KeyFile == "" {
		return fmt.Errorf("grpc.certFile and grpc.keyFile are required")
	}
	if c.GRPC.ClientCAFile == "" {
		return fmt.Errorf("grpc.clientCAFile is required for Agent mTLS authentication")
	}
	switch c.Storage.Type {
	case "etcd":
		if len(c.Storage.Etcd.Endpoints) == 0 {
			return fmt.Errorf("storage.etcd.endpoints is required")
		}
		if c.Storage.Etcd.DialTimeout <= 0 {
			return fmt.Errorf("storage.etcd.dialTimeout must be positive")
		}
		if c.Storage.Etcd.RequestTimeout <= 0 {
			return fmt.Errorf("storage.etcd.requestTimeout must be positive")
		}
		if c.Storage.Etcd.TLS && c.Storage.Etcd.CAFile == "" {
			return fmt.Errorf("storage.etcd.caFile is required when storage.etcd.tls is enabled")
		}
	default:
		return fmt.Errorf("unsupported storage.type %q (supported: etcd)", c.Storage.Type)
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log.level must be one of debug, info, warn, error")
	}
	switch c.Log.Format {
	case "json", "text":
	default:
		return fmt.Errorf("log.format must be json or text")
	}
	return nil
}
