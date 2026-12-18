package postgres

import (
	"context"
	"embed"
	"errors"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5" // pgx5:// migrate driver
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// PoolConfig parses the database URL and applies maxConns when positive; 0
// keeps the URL's pool_max_conns or, failing that, the pgxpool default.
// The pool size is set here, not in the URL: Migrate reuses the same URL and
// golang-migrate would send an unknown pool_max_conns to PostgreSQL.
func PoolConfig(databaseURL string, maxConns int) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = int32(maxConns) //nolint:gosec // taille de pool lue de la configuration, bien en deçà de MaxInt32
	}
	return cfg, nil
}

// Connect opens the pgx pool and pings the database.
func Connect(ctx context.Context, databaseURL string, maxConns int) (*pgxpool.Pool, error) {
	cfg, err := PoolConfig(databaseURL, maxConns)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// HealthPoolConfig is PoolConfig for the readiness connection: a single
// connection, whatever the URL says.
func HealthPoolConfig(databaseURL string) (*pgxpool.Config, error) {
	return PoolConfig(databaseURL, 1)
}

// NewHealthCheck returns a readiness check backed by its own one-connection
// pool, so it does not queue behind requests when the application pool is
// busy: a loaded replica must stay in the Service, only a database that does
// not answer makes it unready. The connection opens lazily on the first check.
func NewHealthCheck(ctx context.Context, databaseURL string) (check func(context.Context) error, closeFn func(), err error) {
	cfg, err := HealthPoolConfig(databaseURL)
	if err != nil {
		return nil, nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return pool.Ping, pool.Close, nil
}

// Migrate applies embedded SQL migrations (golang-migrate).
func Migrate(databaseURL string) error {
	src, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return err
	}
	// golang-migrate's pgx/v5 driver registers the "pgx5" URL scheme.
	url := strings.Replace(databaseURL, "postgres://", "pgx5://", 1)
	m, err := migrate.NewWithSourceInstance("iofs", src, url)
	if err != nil {
		return err
	}
	defer m.Close()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}
