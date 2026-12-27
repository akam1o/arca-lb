CREATE TABLE IF NOT EXISTS controller_agent_sessions (
  agent_uuid VARCHAR(64) NOT NULL PRIMARY KEY,
  session_epoch BIGINT NOT NULL
);
