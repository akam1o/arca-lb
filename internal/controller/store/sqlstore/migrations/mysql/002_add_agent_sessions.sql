CREATE TABLE IF NOT EXISTS controller_agent_sessions (
  agent_uuid VARCHAR(64) NOT NULL,
  session_epoch BIGINT NOT NULL,
  PRIMARY KEY (agent_uuid)
);
