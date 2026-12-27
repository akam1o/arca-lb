// Package sqlstore implements the Controller storage API on SQL databases.
// MySQL and PostgreSQL share the same transaction, CAS, idempotency, history and
// watch semantics through this package.
package sqlstore

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
)

//go:embed migrations/mysql/*.sql migrations/postgres/*.sql
var migrationFS embed.FS

const (
	defaultWatchPollInterval = 100 * time.Millisecond
	defaultListLimit         = 100
	maxListLimit             = 1000
)

// Config configures a SQL store.
type Config struct {
	DriverName        string
	Dialect           string // "mysql" or "postgres"
	DSN               string
	WatchPollInterval time.Duration
	MaxOpenConns      int
	MaxIdleConns      int
	ConnMaxLifetime   time.Duration
}

// Store is a SQL-backed Controller Store.
type Store struct {
	db                *sql.DB
	dialect           string
	watchPollInterval time.Duration
}

// New opens the database, applies schema migrations and ensures revision row.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.DriverName == "" || cfg.DSN == "" {
		return nil, fmt.Errorf("SQL driver and DSN are required")
	}
	switch cfg.Dialect {
	case "mysql", "postgres":
	default:
		return nil, fmt.Errorf("unsupported SQL dialect %q", cfg.Dialect)
	}
	db, err := sql.Open(cfg.DriverName, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("failed to open SQL database: %w", err)
	}
	if cfg.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to connect to SQL database: %w", err)
	}
	watchInterval := cfg.WatchPollInterval
	if watchInterval <= 0 {
		watchInterval = defaultWatchPollInterval
	}
	s := &Store{db: db, dialect: cfg.Dialect, watchPollInterval: watchInterval}
	if err := s.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.ensureRevision(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) rebind(query string) string {
	if s.dialect != "postgres" {
		return query
	}
	var b strings.Builder
	index := 1
	for _, r := range query {
		if r == '?' {
			b.WriteString("$")
			b.WriteString(strconv.Itoa(index))
			index++
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Migrate applies all pending embedded migrations for the dialect. Active-active
// Controllers can start against the same fresh database concurrently, so
// migrations are serialized with a dialect-specific advisory lock held on one
// pinned connection for the whole migration pass.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire migration connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if err := s.acquireMigrationLock(ctx, conn); err != nil {
		return err
	}
	defer s.releaseMigrationLock(conn)
	return s.migrateLocked(ctx, conn)
}

func (s *Store) acquireMigrationLock(ctx context.Context, conn *sql.Conn) error {
	switch s.dialect {
	case "mysql":
		var acquired sql.NullInt64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 30)", "arca_lb_controller_migrations").Scan(&acquired); err != nil {
			return fmt.Errorf("failed to acquire MySQL migration lock: %w", err)
		}
		if !acquired.Valid || acquired.Int64 != 1 {
			return fmt.Errorf("timed out acquiring MySQL migration lock")
		}
	case "postgres":
		var ignored any
		if err := conn.QueryRowContext(ctx, "SELECT pg_advisory_lock($1)", int64(0x61726361)).Scan(&ignored); err != nil {
			return fmt.Errorf("failed to acquire PostgreSQL migration lock: %w", err)
		}
	}
	return nil
}

func (s *Store) releaseMigrationLock(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch s.dialect {
	case "mysql":
		var released sql.NullInt64
		_ = conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", "arca_lb_controller_migrations").Scan(&released)
	case "postgres":
		var released sql.NullBool
		_ = conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock($1)", int64(0x61726361)).Scan(&released)
	}
}

func (s *Store) migrateLocked(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, s.rebind("CREATE TABLE IF NOT EXISTS schema_migrations (version VARCHAR(255) NOT NULL PRIMARY KEY, applied_at TIMESTAMP NOT NULL)")); err != nil {
		return fmt.Errorf("failed to create schema_migrations: %w", err)
	}
	entries, err := migrationFS.ReadDir("migrations/" + s.dialect)
	if err != nil {
		return fmt.Errorf("failed to read migrations: %w", err)
	}
	versions := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			versions = append(versions, entry.Name())
		}
	}
	sort.Strings(versions)
	for _, name := range versions {
		version := strings.TrimSuffix(name, ".sql")
		var exists int
		err := conn.QueryRowContext(ctx, s.rebind("SELECT 1 FROM schema_migrations WHERE version = ?"), version).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("failed to check migration %s: %w", version, err)
		}
		data, err := migrationFS.ReadFile("migrations/" + s.dialect + "/" + name)
		if err != nil {
			return fmt.Errorf("failed to read migration %s: %w", version, err)
		}
		for _, statement := range splitStatements(string(data)) {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("failed to apply migration %s: %w", version, err)
			}
		}
		if _, err := conn.ExecContext(ctx, s.rebind("INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)"), version, time.Now().UTC()); err != nil {
			return fmt.Errorf("failed to record migration %s: %w", version, err)
		}
	}
	return nil
}

func splitStatements(sqlText string) []string {
	parts := strings.Split(sqlText, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		statement := strings.TrimSpace(part)
		if statement != "" {
			out = append(out, statement)
		}
	}
	return out
}

func (s *Store) ensureRevision(ctx context.Context) error {
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM controller_revision WHERE id = 1").Scan(&one)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("failed to read controller revision row: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind("INSERT INTO controller_revision (id, revision) VALUES (1, 0)")); err != nil {
		// Another Controller replica may have inserted the row concurrently.
		var check int
		if checkErr := s.db.QueryRowContext(ctx, "SELECT 1 FROM controller_revision WHERE id = 1").Scan(&check); checkErr == nil {
			return nil
		}
		return fmt.Errorf("failed to initialize controller revision row: %w", err)
	}
	return nil
}

func (s *Store) GetRevision(ctx context.Context) (int64, error) {
	var revision int64
	if err := s.db.QueryRowContext(ctx, "SELECT revision FROM controller_revision WHERE id = 1").Scan(&revision); err != nil {
		return 0, fmt.Errorf("failed to read controller revision: %w", err)
	}
	return revision, nil
}

func scanJSON[T any](row *sql.Row) (*T, error) {
	var value string
	if err := row.Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	var out T
	if err := json.Unmarshal([]byte(value), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Store) GetTarget(ctx context.Context, name string) (*store.DeploymentTarget, error) {
	target, err := scanJSON[store.DeploymentTarget](s.db.QueryRowContext(ctx, s.rebind("SELECT value FROM controller_targets WHERE name = ?"), name))
	if err != nil {
		return nil, fmt.Errorf("failed to get target %s: %w", name, err)
	}
	return target, nil
}

func (s *Store) listJSON(ctx context.Context, query string, decode func([]byte) error) error {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return err
		}
		if err := decode([]byte(value)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) ListTargets(ctx context.Context) ([]store.DeploymentTarget, error) {
	out := make([]store.DeploymentTarget, 0)
	err := s.listJSON(ctx, "SELECT value FROM controller_targets ORDER BY name", func(data []byte) error {
		var target store.DeploymentTarget
		if err := json.Unmarshal(data, &target); err != nil {
			return err
		}
		out = append(out, target)
		return nil
	})
	return out, err
}

func (s *Store) GetCluster(ctx context.Context, name string) (*store.LBCluster, error) {
	cluster, err := scanJSON[store.LBCluster](s.db.QueryRowContext(ctx, s.rebind("SELECT value FROM controller_clusters WHERE name = ?"), name))
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster %s: %w", name, err)
	}
	return cluster, nil
}

func (s *Store) ListClusters(ctx context.Context) ([]store.LBCluster, error) {
	out := make([]store.LBCluster, 0)
	err := s.listJSON(ctx, "SELECT value FROM controller_clusters ORDER BY name", func(data []byte) error {
		var cluster store.LBCluster
		if err := json.Unmarshal(data, &cluster); err != nil {
			return err
		}
		out = append(out, cluster)
		return nil
	})
	return out, err
}

func (s *Store) GetVIP(ctx context.Context, namespace, name string) (*store.VirtualIP, error) {
	vip, err := scanJSON[store.VirtualIP](s.db.QueryRowContext(ctx, s.rebind("SELECT value FROM controller_vips WHERE namespace = ? AND name = ?"), namespace, name))
	if err != nil {
		return nil, fmt.Errorf("failed to get VIP %s/%s: %w", namespace, name, err)
	}
	return vip, nil
}

func (s *Store) ListVIPs(ctx context.Context) ([]store.VirtualIP, error) {
	out := make([]store.VirtualIP, 0)
	err := s.listJSON(ctx, "SELECT value FROM controller_vips ORDER BY namespace, name", func(data []byte) error {
		var vip store.VirtualIP
		if err := json.Unmarshal(data, &vip); err != nil {
			return err
		}
		out = append(out, vip)
		return nil
	})
	return out, err
}

func (s *Store) GetAgent(ctx context.Context, agentUUID string) (*store.AgentRegistration, error) {
	agent, err := scanJSON[store.AgentRegistration](s.db.QueryRowContext(ctx, s.rebind("SELECT value FROM controller_agents WHERE agent_uuid = ?"), agentUUID))
	if err != nil {
		return nil, fmt.Errorf("failed to get agent %s: %w", agentUUID, err)
	}
	return agent, nil
}

func (s *Store) ListAgents(ctx context.Context) ([]store.AgentRegistration, error) {
	out := make([]store.AgentRegistration, 0)
	err := s.listJSON(ctx, "SELECT value FROM controller_agents ORDER BY agent_uuid", func(data []byte) error {
		var agent store.AgentRegistration
		if err := json.Unmarshal(data, &agent); err != nil {
			return err
		}
		out = append(out, agent)
		return nil
	})
	return out, err
}

func (s *Store) GetAgentReport(ctx context.Context, agentUUID string) (*store.AgentReport, error) {
	report, err := scanJSON[store.AgentReport](s.db.QueryRowContext(ctx, s.rebind("SELECT value FROM controller_reports WHERE agent_uuid = ?"), agentUUID))
	if err != nil {
		return nil, fmt.Errorf("failed to get report %s: %w", agentUUID, err)
	}
	return report, nil
}

type sqlMutation struct {
	table      string
	keyCols    []string
	keyVals    []any
	value      string
	deleted    bool
	exists     bool
	configType string
	appliedPut any
	appliedDel any
}

func (s *Store) NextAgentSession(ctx context.Context, agentUUID string) (int64, error) {
	if agentUUID == "" {
		return 0, fmt.Errorf("%w: agent UUID is required", store.ErrInvalidInput)
	}
	for attempt := 0; attempt < 8; attempt++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return 0, fmt.Errorf("failed to begin session transaction: %w", err)
		}
		var epoch int64
		err = tx.QueryRowContext(ctx, s.rebind("SELECT session_epoch FROM controller_agent_sessions WHERE agent_uuid = ? FOR UPDATE"), agentUUID).Scan(&epoch)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO controller_agent_sessions (agent_uuid, session_epoch) VALUES (?, 1)"), agentUUID); err != nil {
				_ = tx.Rollback()
				continue
			}
			if err := tx.Commit(); err != nil {
				return 0, fmt.Errorf("failed to commit session transaction: %w", err)
			}
			return 1, nil
		}
		if err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("failed to read session epoch: %w", err)
		}
		next := epoch + 1
		if _, err := tx.ExecContext(ctx, s.rebind("UPDATE controller_agent_sessions SET session_epoch = ? WHERE agent_uuid = ?"), next, agentUUID); err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("failed to update session epoch: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("failed to commit session transaction: %w", err)
		}
		return next, nil
	}
	return 0, fmt.Errorf("failed to allocate agent session after retries")
}

func (s *Store) RecordAgentReport(ctx context.Context, report store.AgentReport) (bool, error) {
	if report.AgentUUID == "" {
		return false, fmt.Errorf("%w: agent UUID is required", store.ErrInvalidInput)
	}
	for attempt := 0; attempt < 8; attempt++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return false, fmt.Errorf("failed to begin report transaction: %w", err)
		}
		var existingValue string
		err = tx.QueryRowContext(ctx, s.rebind("SELECT value FROM controller_reports WHERE agent_uuid = ? FOR UPDATE"), report.AgentUUID).Scan(&existingValue)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			return false, fmt.Errorf("failed to read report: %w", err)
		}
		if exists {
			var existing store.AgentReport
			if err := json.Unmarshal([]byte(existingValue), &existing); err != nil {
				_ = tx.Rollback()
				return false, fmt.Errorf("failed to decode report: %w", err)
			}
			if report.SessionEpoch < existing.SessionEpoch ||
				(report.SessionEpoch == existing.SessionEpoch && report.Revision < existing.Revision) {
				_ = tx.Rollback()
				return false, nil
			}
		}
		data, err := json.Marshal(report)
		if err != nil {
			_ = tx.Rollback()
			return false, err
		}
		if exists {
			if _, err := tx.ExecContext(ctx, s.rebind("UPDATE controller_reports SET value = ? WHERE agent_uuid = ?"), string(data), report.AgentUUID); err != nil {
				_ = tx.Rollback()
				return false, fmt.Errorf("failed to update report: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO controller_reports (agent_uuid, value) VALUES (?, ?)"), report.AgentUUID, string(data)); err != nil {
				_ = tx.Rollback()
				continue
			}
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("failed to commit report transaction: %w", err)
		}
		return true, nil
	}
	return false, fmt.Errorf("failed to store agent report after retries")
}

func (s *Store) Commit(ctx context.Context, changes store.ChangeSet) (store.CommitResult, error) {
	if err := store.ValidateChangeSet(changes); err != nil {
		return store.CommitResult{}, err
	}
	fingerprint := store.ChangesFingerprint(changes)
	keyHash := ""
	if changes.IdempotencyKey != "" {
		keyHash = store.IdempotencyKeyHash(changes.IdempotencyKey)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.CommitResult{}, fmt.Errorf("failed to begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var currentRev int64
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM controller_revision WHERE id = 1 FOR UPDATE").Scan(&currentRev); err != nil {
		return store.CommitResult{}, fmt.Errorf("failed to lock controller revision: %w", err)
	}
	if keyHash != "" {
		var storedFingerprint string
		var storedRevision int64
		var storedChanged bool
		err := tx.QueryRowContext(ctx, s.rebind("SELECT fingerprint, revision, changed FROM controller_idempotency WHERE key_hash = ?"), keyHash).Scan(&storedFingerprint, &storedRevision, &storedChanged)
		if err == nil {
			if storedFingerprint != fingerprint {
				return store.CommitResult{}, fmt.Errorf("%w: idempotency key reused with different changes", store.ErrConflict)
			}
			_ = tx.Rollback()
			committed = true
			return store.CommitResult{Revision: storedRevision, Changed: false, Idempotent: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return store.CommitResult{}, fmt.Errorf("failed to read idempotency record: %w", err)
		}
	}
	if changes.ExpectedRevision != nil && *changes.ExpectedRevision != currentRev {
		return store.CommitResult{}, fmt.Errorf("%w: expected revision %d, current %d", store.ErrConflict, *changes.ExpectedRevision, currentRev)
	}

	mutations := make([]sqlMutation, 0)
	appliedConfig := store.ChangeSet{ForceSnapshot: changes.ForceSnapshot}
	configChanged := changes.ForceSnapshot

	readExisting := func(table string, keyCols []string, keyVals []any) (string, bool, error) {
		where := make([]string, 0, len(keyCols))
		for _, col := range keyCols {
			where = append(where, col+" = ?")
		}
		query := s.rebind("SELECT value FROM " + table + " WHERE " + strings.Join(where, " AND "))
		var value string
		err := tx.QueryRowContext(ctx, query, keyVals...).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return value, true, nil
	}

	addPut := func(table string, keyCols []string, keyVals []any, value any, configType string, appliedPut any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		existing, exists, err := readExisting(table, keyCols, keyVals)
		if err != nil {
			return err
		}
		if exists && existing == string(data) {
			return nil
		}
		mutations = append(mutations, sqlMutation{table: table, keyCols: keyCols, keyVals: keyVals, value: string(data), exists: exists, configType: configType, appliedPut: appliedPut})
		if configType != "" {
			configChanged = true
			appendAppliedConfig(&appliedConfig, configType, appliedPut, nil)
		}
		return nil
	}
	addDelete := func(table string, keyCols []string, keyVals []any, configType string, appliedDel any) (string, error) {
		existingValue, exists, err := readExisting(table, keyCols, keyVals)
		if err != nil {
			return "", err
		}
		if !exists {
			return "", nil
		}
		mutations = append(mutations, sqlMutation{table: table, keyCols: keyCols, keyVals: keyVals, deleted: true, exists: true, configType: configType, appliedDel: appliedDel})
		if configType != "" {
			configChanged = true
			appendAppliedConfig(&appliedConfig, configType, nil, appliedDel)
		}
		return existingValue, nil
	}

	for _, target := range changes.TargetsPut {
		if err := addPut("controller_targets", []string{"name"}, []any{target.Name}, target, "targetPut", target); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, name := range changes.TargetsDelete {
		if _, err := addDelete("controller_targets", []string{"name"}, []any{name}, "targetDel", name); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, cluster := range changes.ClustersPut {
		if err := addPut("controller_clusters", []string{"name"}, []any{cluster.Name}, cluster, "clusterPut", cluster); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, name := range changes.ClustersDelete {
		if _, err := addDelete("controller_clusters", []string{"name"}, []any{name}, "clusterDel", name); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, vip := range changes.VIPsPut {
		if err := addPut("controller_vips", []string{"namespace", "name"}, []any{vip.Namespace, vip.Name}, vip, "vipPut", vip); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, key := range changes.VIPsDelete {
		existingValue, err := addDelete("controller_vips", []string{"namespace", "name"}, []any{key.Namespace, key.Name}, "", nil)
		if err != nil {
			return store.CommitResult{}, err
		}
		if existingValue != "" {
			configChanged = true
			deletedKey := key
			var existingVIP store.VirtualIP
			if err := json.Unmarshal([]byte(existingValue), &existingVIP); err == nil {
				deletedKey.ClusterRef = existingVIP.ClusterRef
			}
			appliedConfig.VIPsDelete = append(appliedConfig.VIPsDelete, deletedKey)
		}
	}
	for _, agent := range changes.AgentsPut {
		if err := addPut("controller_agents", []string{"agent_uuid"}, []any{agent.AgentUUID}, agent, "", nil); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, agentUUID := range changes.AgentsDelete {
		if _, err := addDelete("controller_agents", []string{"agent_uuid"}, []any{agentUUID}, "", nil); err != nil {
			return store.CommitResult{}, err
		}
	}
	for _, report := range changes.ReportsPut {
		if err := addPut("controller_reports", []string{"agent_uuid"}, []any{report.AgentUUID}, report, "", nil); err != nil {
			return store.CommitResult{}, err
		}
	}

	for _, mutation := range mutations {
		if mutation.deleted {
			where := make([]string, 0, len(mutation.keyCols))
			for _, col := range mutation.keyCols {
				where = append(where, col+" = ?")
			}
			query := s.rebind("DELETE FROM " + mutation.table + " WHERE " + strings.Join(where, " AND "))
			if _, err := tx.ExecContext(ctx, query, mutation.keyVals...); err != nil {
				return store.CommitResult{}, fmt.Errorf("failed to delete from %s: %w", mutation.table, err)
			}
			continue
		}
		if mutation.exists {
			where := make([]string, 0, len(mutation.keyCols))
			for _, col := range mutation.keyCols {
				where = append(where, col+" = ?")
			}
			query := s.rebind("UPDATE " + mutation.table + " SET value = ? WHERE " + strings.Join(where, " AND "))
			args := append([]any{mutation.value}, mutation.keyVals...)
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return store.CommitResult{}, fmt.Errorf("failed to update %s: %w", mutation.table, err)
			}
			continue
		}
		cols := append(append([]string(nil), mutation.keyCols...), "value")
		placeholders := make([]string, 0, len(cols))
		for range cols {
			placeholders = append(placeholders, "?")
		}
		query := s.rebind("INSERT INTO " + mutation.table + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(placeholders, ", ") + ")")
		args := append(append([]any(nil), mutation.keyVals...), mutation.value)
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return store.CommitResult{}, fmt.Errorf("failed to insert into %s: %w", mutation.table, err)
		}
	}

	changed := len(mutations) > 0 || configChanged
	newRev := currentRev
	if configChanged {
		newRev = currentRev + 1
		if changes.MinimumRevision > newRev {
			newRev = changes.MinimumRevision
		}
		if _, err := tx.ExecContext(ctx, s.rebind("UPDATE controller_revision SET revision = ? WHERE id = 1"), newRev); err != nil {
			return store.CommitResult{}, fmt.Errorf("failed to update revision: %w", err)
		}
		record := store.ChangeRecord{Revision: newRev, Changes: appliedConfig, CreatedAt: time.Now().UTC()}
		data, err := json.Marshal(record)
		if err != nil {
			return store.CommitResult{}, err
		}
		if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO controller_changes (revision, value, created_at) VALUES (?, ?, ?)"), newRev, string(data), record.CreatedAt); err != nil {
			return store.CommitResult{}, fmt.Errorf("failed to insert change history: %w", err)
		}
	}
	if keyHash != "" {
		if _, err := tx.ExecContext(ctx, s.rebind("INSERT INTO controller_idempotency (key_hash, fingerprint, revision, changed, created_at) VALUES (?, ?, ?, ?, ?)"), keyHash, fingerprint, newRev, changed, time.Now().UTC()); err != nil {
			return store.CommitResult{}, fmt.Errorf("failed to insert idempotency record: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return store.CommitResult{}, fmt.Errorf("failed to commit SQL transaction: %w", err)
	}
	committed = true
	return store.CommitResult{Revision: newRev, Changed: changed}, nil
}

func appendAppliedConfig(applied *store.ChangeSet, configType string, put, del any) {
	switch configType {
	case "targetPut":
		applied.TargetsPut = append(applied.TargetsPut, put.(store.DeploymentTarget))
	case "targetDel":
		applied.TargetsDelete = append(applied.TargetsDelete, del.(string))
	case "clusterPut":
		applied.ClustersPut = append(applied.ClustersPut, put.(store.LBCluster))
	case "clusterDel":
		applied.ClustersDelete = append(applied.ClustersDelete, del.(string))
	case "vipPut":
		applied.VIPsPut = append(applied.VIPsPut, put.(store.VirtualIP))
	case "vipDel":
		applied.VIPsDelete = append(applied.VIPsDelete, del.(store.VIPKey))
	}
}

func (s *Store) ListChanges(ctx context.Context, afterRevision int64, limit int) ([]store.ChangeRecord, error) {
	if afterRevision < 0 {
		return nil, fmt.Errorf("%w: afterRevision must be non-negative", store.ErrInvalidInput)
	}
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	currentRev, err := s.GetRevision(ctx)
	if err != nil {
		return nil, err
	}
	if afterRevision > currentRev {
		return nil, fmt.Errorf("%w: afterRevision %d is ahead of current revision %d", store.ErrInvalidInput, afterRevision, currentRev)
	}
	if afterRevision == currentRev {
		return []store.ChangeRecord{}, nil
	}
	rows, err := s.db.QueryContext(ctx, s.rebind("SELECT value FROM controller_changes WHERE revision > ? ORDER BY revision ASC LIMIT ?"), afterRevision, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query change history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]store.ChangeRecord, 0)
	expected := afterRevision + 1
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		var record store.ChangeRecord
		if err := json.Unmarshal([]byte(value), &record); err != nil {
			return nil, fmt.Errorf("failed to decode change record: %w", err)
		}
		if record.Revision != expected {
			return nil, fmt.Errorf("%w: expected revision %d, found %d", store.ErrHistoryLost, expected, record.Revision)
		}
		out = append(out, record)
		expected++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no history after revision %d", store.ErrHistoryLost, afterRevision)
	}
	if len(out) < limit && out[len(out)-1].Revision < currentRev {
		return nil, fmt.Errorf("%w: history ends at revision %d before current %d", store.ErrHistoryLost, out[len(out)-1].Revision, currentRev)
	}
	return out, nil
}

func (s *Store) PruneChanges(ctx context.Context, upToRevision int64) error {
	if upToRevision < 0 {
		return fmt.Errorf("%w: upToRevision must be non-negative", store.ErrInvalidInput)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind("DELETE FROM controller_changes WHERE revision <= ?"), upToRevision); err != nil {
		return fmt.Errorf("failed to prune change history: %w", err)
	}
	return nil
}

func (s *Store) Watch(ctx context.Context) (<-chan store.ChangeEvent, error) {
	out := make(chan store.ChangeEvent, 16)
	lastRevision, err := s.GetRevision(ctx)
	if err != nil {
		close(out)
		return nil, err
	}
	go func() {
		defer close(out)
		ticker := time.NewTicker(s.watchPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				records, err := s.ListChanges(ctx, lastRevision, 100)
				if errors.Is(err, store.ErrHistoryLost) {
					current, revErr := s.GetRevision(ctx)
					if revErr == nil {
						lastRevision = current
					}
					select {
					case out <- store.ChangeEvent{Err: store.ErrHistoryLost}:
					case <-ctx.Done():
						return
					}
					continue
				}
				if err != nil {
					select {
					case out <- store.ChangeEvent{Err: err}:
					case <-ctx.Done():
					}
					return
				}
				for _, record := range records {
					select {
					case out <- store.ChangeEvent{Revision: record.Revision}:
					case <-ctx.Done():
						return
					}
					lastRevision = record.Revision
				}
			}
		}
	}()
	return out, nil
}
