//go:build integration

package postgres

import (
	"context"
	"os"
	"testing"
	"time"
)

// Run with: TEST_DATABASE_URL=postgres://... go test -tags integration ./internal/adapter/postgres/
//
// Readiness must not depend on the application pool: a replica whose pool is
// fully busy is loaded, not broken, and must stay in the Service.
func TestHealthCheckSurvivesAnExhaustedPool(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := Connect(ctx, url, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	check, closeHealth, err := NewHealthCheck(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHealth)

	// Exhaust the application pool.
	for i := 0; i < 2; i++ {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Release)
	}

	busyCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := pool.Ping(busyCtx); err == nil {
		t.Fatal("precondition: the exhausted application pool should not answer a Ping")
	}

	healthCtx, cancel2 := context.WithTimeout(ctx, time.Second)
	defer cancel2()
	if err := check(healthCtx); err != nil {
		t.Fatalf("readiness check failed while the pool is exhausted: %v", err)
	}
}

func TestHealthCheckFailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	check, closeHealth, err := NewHealthCheck(ctx, "postgres://u:p@127.0.0.1:1/db?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer closeHealth()
	if err := check(ctx); err == nil {
		t.Fatal("expected an error when the database is unreachable")
	}
}
