//go:build integration

package mysql

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/store/testsuite"
	_ "github.com/go-sql-driver/mysql"
)

const defaultMySQLDSN = "root:root@tcp(127.0.0.1:3306)/arcalb_test?parseTime=true"

func mysqlDSN() string {
	if value := os.Getenv("MYSQL_DSN"); value != "" {
		return value
	}
	return defaultMySQLDSN
}

var mysqlTables = []string{
	"controller_agent_sessions", "controller_idempotency", "controller_changes", "controller_reports", "controller_agents",
	"controller_vips", "controller_clusters", "controller_targets", "controller_revision", "schema_migrations",
}

func resetMySQL(t *testing.T) {
	t.Helper()
	db, err := sql.Open("mysql", mysqlDSN())
	if err != nil {
		t.Skipf("mysql unavailable: %v", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Skipf("mysql unavailable at %s: %v", mysqlDSN(), err)
	}
	for _, table := range mysqlTables {
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Fatalf("drop table %s: %v", table, err)
		}
	}
}

func newMySQLTestStore(t *testing.T) store.Store {
	t.Helper()
	resetMySQL(t)
	st, err := New(context.Background(), Config{DSN: mysqlDSN(), WatchPollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New MySQL store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestMySQLStoreSharedSuite(t *testing.T) {
	// Verify availability once so the suite skips cleanly without MySQL.
	probe, err := sql.Open("mysql", mysqlDSN())
	if err != nil {
		t.Skipf("mysql unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := probe.PingContext(ctx); err != nil {
		_ = probe.Close()
		t.Skipf("mysql unavailable: %v", err)
	}
	_ = probe.Close()
	testsuite.Run(t, func(t *testing.T) store.Store { return newMySQLTestStore(t) })
}

func TestMySQLStoreReopenPersistsConfigurationAndHistory(t *testing.T) {
	probe, err := sql.Open("mysql", mysqlDSN())
	if err != nil {
		t.Skipf("mysql unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := probe.PingContext(ctx); err != nil {
		_ = probe.Close()
		t.Skipf("mysql unavailable: %v", err)
	}
	_ = probe.Close()

	resetMySQL(t)
	st, err := New(context.Background(), Config{DSN: mysqlDSN(), WatchPollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := store.UpsertTarget(context.Background(), st, store.DeploymentTarget{Name: "k8s-a", Type: store.TargetTypeKubernetes}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := New(context.Background(), Config{DSN: mysqlDSN(), WatchPollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("reopen New: %v", err)
	}
	defer reopened.Close()
	rev, err := reopened.GetRevision(context.Background())
	if err != nil || rev != 1 {
		t.Fatalf("revision after reopen = %d err=%v, want 1", rev, err)
	}
	if _, err := reopened.GetTarget(context.Background(), "k8s-a"); err != nil {
		t.Fatalf("target after reopen: %v", err)
	}
	changes, err := reopened.ListChanges(context.Background(), 0, 10)
	if err != nil || len(changes) != 1 || changes[0].Revision != 1 {
		t.Fatalf("history after reopen = %+v err=%v", changes, err)
	}
}

func TestMySQLStoreConcurrentMigration(t *testing.T) {
	probe, err := sql.Open("mysql", mysqlDSN())
	if err != nil {
		t.Skipf("mysql unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := probe.PingContext(ctx); err != nil {
		_ = probe.Close()
		t.Skipf("mysql unavailable: %v", err)
	}
	_ = probe.Close()

	resetMySQL(t)
	const replicas = 4
	stores := make(chan store.Store, replicas)
	errs := make(chan error, replicas)
	var wg sync.WaitGroup
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := New(context.Background(), Config{DSN: mysqlDSN(), WatchPollInterval: 10 * time.Millisecond})
			if err != nil {
				errs <- err
				return
			}
			stores <- st
		}()
	}
	wg.Wait()
	close(stores)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent New: %v", err)
	}
	count := 0
	for st := range stores {
		count++
		defer st.Close()
	}
	if count != replicas {
		t.Fatalf("concurrent stores = %d, want %d", count, replicas)
	}
}
