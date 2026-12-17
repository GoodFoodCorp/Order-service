package postgres

import "testing"

const testURL = "postgres://u:p@localhost:5432/db"

func TestPoolConfigAppliesMaxConns(t *testing.T) {
	cfg, err := PoolConfig(testURL, 10)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != 10 {
		t.Errorf("MaxConns = %d, want 10", cfg.MaxConns)
	}
}

func TestPoolConfigZeroKeepsLibraryDefault(t *testing.T) {
	def, err := PoolConfig(testURL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if def.MaxConns < 4 {
		t.Errorf("default MaxConns = %d, want the pgxpool default (>= 4)", def.MaxConns)
	}
}

func TestPoolConfigKeepsURLParameterWhenUnset(t *testing.T) {
	cfg, err := PoolConfig(testURL+"?pool_max_conns=7", 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != 7 {
		t.Errorf("MaxConns = %d, want 7 from the URL", cfg.MaxConns)
	}
}

func TestPoolConfigEnvOverridesURLParameter(t *testing.T) {
	cfg, err := PoolConfig(testURL+"?pool_max_conns=7", 12)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != 12 {
		t.Errorf("MaxConns = %d, want 12", cfg.MaxConns)
	}
}

func TestPoolConfigRejectsInvalidURL(t *testing.T) {
	if _, err := PoolConfig("://nope", 10); err == nil {
		t.Fatal("expected an error for an invalid URL")
	}
}

func TestHealthPoolConfigUsesASingleConnection(t *testing.T) {
	cfg, err := HealthPoolConfig(testURL + "?pool_max_conns=7")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != 1 {
		t.Errorf("MaxConns = %d, want 1 (dedicated readiness connection)", cfg.MaxConns)
	}
}
