package config

import "testing"

func TestApplyEnvOverridesPoolAndLogging(t *testing.T) {
	t.Setenv("SHAREO_DB_MAX_OPEN_CONNS", "10")
	t.Setenv("SHAREO_REDIS_POOL_SIZE", "8")
	t.Setenv("SHAREO_LOG_LEVEL", "info")
	t.Setenv("SHAREO_DISABLE_ACCESS_LOG", "true")

	cfg := &Config{}
	if err := applyEnvOverrides(cfg); err != nil {
		t.Fatalf("applyEnvOverrides error: %v", err)
	}
	if cfg.Database.MaxOpenConns != 10 {
		t.Fatalf("MaxOpenConns = %d, want 10", cfg.Database.MaxOpenConns)
	}
	if cfg.Redis.PoolSize != 8 {
		t.Fatalf("PoolSize = %d, want 8", cfg.Redis.PoolSize)
	}
	if cfg.Server.LogLevel != "info" {
		t.Fatalf("LogLevel = %q, want info", cfg.Server.LogLevel)
	}
	if !cfg.Server.DisableAccessLog {
		t.Fatal("expected DisableAccessLog = true")
	}
}

func TestApplyEnvOverridesRejectsInvalidPoolSizes(t *testing.T) {
	t.Run("invalid db max open conns", func(t *testing.T) {
		t.Setenv("SHAREO_DB_MAX_OPEN_CONNS", "0")
		if err := applyEnvOverrides(&Config{}); err == nil {
			t.Fatal("expected error for SHAREO_DB_MAX_OPEN_CONNS=0")
		}
	})
	t.Run("invalid redis pool size", func(t *testing.T) {
		t.Setenv("SHAREO_REDIS_POOL_SIZE", "abc")
		if err := applyEnvOverrides(&Config{}); err == nil {
			t.Fatal("expected error for SHAREO_REDIS_POOL_SIZE=abc")
		}
	})
}
