// Package mysql opens the Controller Store on MySQL.
package mysql

import (
	"context"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store/sqlstore"
	_ "github.com/go-sql-driver/mysql"
)

// Config configures the MySQL backend.
type Config struct {
	DSN               string
	WatchPollInterval time.Duration
	MaxOpenConns      int
	MaxIdleConns      int
	ConnMaxLifetime   time.Duration
}

// New opens MySQL, applies migrations and returns the Controller Store.
func New(ctx context.Context, cfg Config) (*sqlstore.Store, error) {
	return sqlstore.New(ctx, sqlstore.Config{
		DriverName: "mysql", Dialect: "mysql", DSN: cfg.DSN,
		WatchPollInterval: cfg.WatchPollInterval,
		MaxOpenConns:      cfg.MaxOpenConns, MaxIdleConns: cfg.MaxIdleConns, ConnMaxLifetime: cfg.ConnMaxLifetime,
	})
}
