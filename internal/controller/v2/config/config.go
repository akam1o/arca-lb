// Package config loads the v0.16 Controller configuration.
package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	mysqlcfg "github.com/go-sql-driver/mysql"
	"gopkg.in/yaml.v3"
)

// Config is the Controller configuration.
type Config struct {
	GRPC            GRPCConfig          `yaml:"grpc"`
	REST            RESTConfig          `yaml:"rest"`
	Metrics         MetricsConfig       `yaml:"metrics"`
	Authorization   AuthorizationConfig `yaml:"authorization"`
	Storage         StorageConfig       `yaml:"storage"`
	StatusFreshness time.Duration       `yaml:"statusFreshness"`
	Log             LogConfig           `yaml:"log"`
}

// MetricsConfig configures the optional Prometheus metrics listener. An empty
// listenAddress disables the endpoint. Path defaults to /metrics.
type MetricsConfig struct {
	ListenAddress string `yaml:"listenAddress"`
	Path          string `yaml:"path"`
}

// AuthorizationConfig optionally restricts management and REST identities to
// specific deployment targets. When TargetPolicies is empty, existing
// deployments keep the legacy behavior (all management identities can manage
// all targets).
type AuthorizationConfig struct {
	TargetPolicies []TargetPolicy `yaml:"targetPolicies"`
}

// TargetPolicy allows one authenticated management/REST identity to manage
// the listed deployment targets. Use "*" in Targets to allow every target.
type TargetPolicy struct {
	Identity string   `yaml:"identity"`
	Targets  []string `yaml:"targets"`
}

// RESTConfig configures the authenticated HTTPS management API. An empty
// listenAddress disables the REST server. It reuses the gRPC server
// certificate, key and client CA for mutual TLS.
type RESTConfig struct {
	ListenAddress     string   `yaml:"listenAddress"`
	AllowedIdentities []string `yaml:"allowedIdentities"`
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
	Type     string         `yaml:"type"`
	Etcd     EtcdConfig     `yaml:"etcd"`
	MySQL    MySQLConfig    `yaml:"mysql"`
	Postgres PostgresConfig `yaml:"postgres"`
}

// MySQLConfig configures the Controller's MySQL backend.
type MySQLConfig struct {
	DSN               string        `yaml:"dsn"`
	Host              string        `yaml:"host"`
	Port              int           `yaml:"port"`
	User              string        `yaml:"user"`
	Password          string        `yaml:"password"`
	PasswordFile      string        `yaml:"passwordFile"`
	Database          string        `yaml:"database"`
	TLSMode           string        `yaml:"tlsMode"`
	MaxOpenConns      int           `yaml:"maxOpenConns"`
	MaxIdleConns      int           `yaml:"maxIdleConns"`
	ConnMaxLifetime   time.Duration `yaml:"connMaxLifetime"`
	WatchPollInterval time.Duration `yaml:"watchPollInterval"`
}

// PostgresConfig configures the Controller's PostgreSQL backend.
type PostgresConfig struct {
	DSN               string        `yaml:"dsn"`
	Host              string        `yaml:"host"`
	Port              int           `yaml:"port"`
	User              string        `yaml:"user"`
	Password          string        `yaml:"password"`
	PasswordFile      string        `yaml:"passwordFile"`
	Database          string        `yaml:"database"`
	SSLMode           string        `yaml:"sslMode"`
	SSLRootCertFile   string        `yaml:"sslRootCertFile"`
	SSLCertFile       string        `yaml:"sslCertFile"`
	SSLKeyFile        string        `yaml:"sslKeyFile"`
	MaxOpenConns      int           `yaml:"maxOpenConns"`
	MaxIdleConns      int           `yaml:"maxIdleConns"`
	ConnMaxLifetime   time.Duration `yaml:"connMaxLifetime"`
	WatchPollInterval time.Duration `yaml:"watchPollInterval"`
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
	if err := cfg.loadSecrets(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.GRPC.ListenAddress == "" {
		c.GRPC.ListenAddress = ":9443"
	}
	if c.Metrics.Path == "" {
		c.Metrics.Path = "/metrics"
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
	if c.Storage.MySQL.Port == 0 {
		c.Storage.MySQL.Port = 3306
	}
	if c.Storage.MySQL.WatchPollInterval == 0 {
		c.Storage.MySQL.WatchPollInterval = 100 * time.Millisecond
	}
	if c.Storage.Postgres.Port == 0 {
		c.Storage.Postgres.Port = 5432
	}
	if c.Storage.Postgres.SSLMode == "" {
		c.Storage.Postgres.SSLMode = "disable"
	}
	if c.Storage.Postgres.WatchPollInterval == 0 {
		c.Storage.Postgres.WatchPollInterval = 100 * time.Millisecond
	}
	if c.StatusFreshness == 0 {
		c.StatusFreshness = 30 * time.Second
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "json"
	}
}

func (c *Config) loadSecrets() error {
	password, err := loadSecretValue("storage.mysql.password", c.Storage.MySQL.Password, c.Storage.MySQL.PasswordFile)
	if err != nil {
		return err
	}
	c.Storage.MySQL.Password = password
	password, err = loadSecretValue("storage.postgres.password", c.Storage.Postgres.Password, c.Storage.Postgres.PasswordFile)
	if err != nil {
		return err
	}
	c.Storage.Postgres.Password = password
	return nil
}

func loadSecretValue(field, value, filePath string) (string, error) {
	if value != "" && filePath != "" {
		return "", fmt.Errorf("%s and %sFile must not both be set", field, field)
	}
	if filePath == "" {
		return value, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read %sFile: %w", field, err)
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

// MySQLDSN returns the explicit DSN or builds one from structured fields.
func (c MySQLConfig) DSNString() string {
	if c.DSN != "" {
		return c.DSN
	}
	cfg := mysqlcfg.NewConfig()
	cfg.User = c.User
	cfg.Passwd = c.Password
	cfg.Net = "tcp"
	cfg.Addr = fmt.Sprintf("%s:%d", c.Host, c.Port)
	cfg.DBName = c.Database
	cfg.ParseTime = true
	if c.TLSMode != "" {
		cfg.TLSConfig = c.TLSMode
	}
	return cfg.FormatDSN()
}

// PostgresDSNString returns the explicit DSN or builds one from structured fields.
func (c PostgresConfig) DSNString() string {
	if c.DSN != "" {
		return c.DSN
	}
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   fmt.Sprintf("%s:%d", c.Host, c.Port),
		Path:   "/" + c.Database,
	}
	q := url.Values{}
	q.Set("sslmode", c.SSLMode)
	if c.SSLRootCertFile != "" {
		q.Set("sslrootcert", c.SSLRootCertFile)
	}
	if c.SSLCertFile != "" {
		q.Set("sslcert", c.SSLCertFile)
	}
	if c.SSLKeyFile != "" {
		q.Set("sslkey", c.SSLKeyFile)
	}
	u.RawQuery = q.Encode()
	return u.String()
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
	if c.StatusFreshness <= 0 {
		return fmt.Errorf("statusFreshness must be positive")
	}
	if c.Metrics.Path == "" || !strings.HasPrefix(c.Metrics.Path, "/") {
		return fmt.Errorf("metrics.path must start with /")
	}
	seenPolicies := make(map[string]struct{}, len(c.Authorization.TargetPolicies))
	for i, policy := range c.Authorization.TargetPolicies {
		identity := strings.TrimSpace(policy.Identity)
		if identity == "" {
			return fmt.Errorf("authorization.targetPolicies[%d].identity is required", i)
		}
		if _, dup := seenPolicies[identity]; dup {
			return fmt.Errorf("authorization.targetPolicies contains duplicate identity %q", identity)
		}
		seenPolicies[identity] = struct{}{}
		if len(policy.Targets) == 0 {
			return fmt.Errorf("authorization.targetPolicies[%d].targets must not be empty", i)
		}
		for j, target := range policy.Targets {
			if strings.TrimSpace(target) == "" {
				return fmt.Errorf("authorization.targetPolicies[%d].targets[%d] must not be empty", i, j)
			}
		}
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
	case "mysql":
		if c.Storage.MySQL.DSN == "" {
			if c.Storage.MySQL.Host == "" || c.Storage.MySQL.User == "" || c.Storage.MySQL.Database == "" {
				return fmt.Errorf("storage.mysql host, user and database are required (or set storage.mysql.dsn)")
			}
			if c.Storage.MySQL.Port < 1 || c.Storage.MySQL.Port > 65535 {
				return fmt.Errorf("storage.mysql.port must be between 1 and 65535")
			}
		}
		if c.Storage.MySQL.WatchPollInterval <= 0 {
			return fmt.Errorf("storage.mysql.watchPollInterval must be positive")
		}
	case "postgres":
		if c.Storage.Postgres.DSN == "" {
			if c.Storage.Postgres.Host == "" || c.Storage.Postgres.User == "" || c.Storage.Postgres.Database == "" {
				return fmt.Errorf("storage.postgres host, user and database are required (or set storage.postgres.dsn)")
			}
			if c.Storage.Postgres.Port < 1 || c.Storage.Postgres.Port > 65535 {
				return fmt.Errorf("storage.postgres.port must be between 1 and 65535")
			}
		}
		if c.Storage.Postgres.WatchPollInterval <= 0 {
			return fmt.Errorf("storage.postgres.watchPollInterval must be positive")
		}
	default:
		return fmt.Errorf("unsupported storage.type %q (supported: etcd, mysql, postgres)", c.Storage.Type)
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
