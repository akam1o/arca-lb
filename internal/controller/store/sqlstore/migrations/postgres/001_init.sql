CREATE TABLE IF NOT EXISTS schema_migrations (
  version VARCHAR(255) NOT NULL PRIMARY KEY,
  applied_at TIMESTAMP NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_revision (
  id INT NOT NULL PRIMARY KEY,
  revision BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_targets (
  name VARCHAR(253) NOT NULL PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_clusters (
  name VARCHAR(253) NOT NULL PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_vips (
  namespace VARCHAR(253) NOT NULL,
  name VARCHAR(253) NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (namespace, name)
);
CREATE TABLE IF NOT EXISTS controller_agents (
  agent_uuid VARCHAR(64) NOT NULL PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_reports (
  agent_uuid VARCHAR(64) NOT NULL PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_changes (
  revision BIGINT NOT NULL PRIMARY KEY,
  value TEXT NOT NULL,
  created_at TIMESTAMP NOT NULL
);
CREATE TABLE IF NOT EXISTS controller_idempotency (
  key_hash VARCHAR(64) NOT NULL PRIMARY KEY,
  fingerprint VARCHAR(64) NOT NULL,
  revision BIGINT NOT NULL,
  changed BOOLEAN NOT NULL,
  created_at TIMESTAMP NOT NULL
);
