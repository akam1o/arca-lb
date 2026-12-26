// Package postgres opens the Controller Store on PostgreSQL.
package postgres

import (
	"context"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store/sqlstore"
	_ "github.com/lib/pq"
)

// Config configures the PostgreSQL backend.
type Config struct {
	DSN               string
	WatchPollInterval time.Duration
	MaxOpenConns      int
	MaxIdleConns      int
	ConnMaxLifetime   time.Duration
}

// New opens PostgreSQL, applies migrations and returns the Controller Store.
func New(ctx context.Context, cfg Config) (*sqlstore.Store, error) {
	return sqlstore.New(ctx, sqlstore.Config{
		DriverName: "postgres", Dialect: "postgres", DSN: cfg.DSN,
		WatchPollInterval: cfg.WatchPollInterval,
		MaxOpenConns:      cfg.MaxOpenConns, MaxIdleConns: cfg.MaxIdleConns, ConnMaxLifetime: cfg.ConnMaxLifetime,
	})
}
