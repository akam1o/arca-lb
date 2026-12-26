CREATE TABLE IF NOT EXISTS schema_migrations (
  version VARCHAR(255) NOT NULL,
  applied_at TIMESTAMP NOT NULL,
  PRIMARY KEY (version)
);
CREATE TABLE IF NOT EXISTS controller_revision (
  id INT NOT NULL,
  revision BIGINT NOT NULL,
  PRIMARY KEY (id)
);
CREATE TABLE IF NOT EXISTS controller_targets (
  name VARCHAR(253) NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (name)
);
CREATE TABLE IF NOT EXISTS controller_clusters (
  name VARCHAR(253) NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (name)
);
CREATE TABLE IF NOT EXISTS controller_vips (
  namespace VARCHAR(253) NOT NULL,
  name VARCHAR(253) NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (namespace, name)
);
CREATE TABLE IF NOT EXISTS controller_agents (
  agent_uuid VARCHAR(64) NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (agent_uuid)
);
CREATE TABLE IF NOT EXISTS controller_reports (
  agent_uuid VARCHAR(64) NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (agent_uuid)
);
CREATE TABLE IF NOT EXISTS controller_changes (
  revision BIGINT NOT NULL,
  value TEXT NOT NULL,
  created_at TIMESTAMP NOT NULL,
  PRIMARY KEY (revision)
);
CREATE TABLE IF NOT EXISTS controller_idempotency (
  key_hash VARCHAR(64) NOT NULL,
  fingerprint VARCHAR(64) NOT NULL,
  revision BIGINT NOT NULL,
  changed BOOLEAN NOT NULL,
  created_at TIMESTAMP NOT NULL,
  PRIMARY KEY (key_hash)
);
