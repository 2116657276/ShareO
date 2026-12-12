package config

import (
	"slices"
	"strings"
	"testing"
)

func TestLoadServerModeOverride(t *testing.T) {
	t.Setenv("SHAREO_JWT_SECRET", "test-secret")
	tests := []struct {
		name string
		env  string
		want string
	}{
		{name: "debug", env: "DEBUG", want: "debug"},
		{name: "release", env: "  ReLeAsE\t", want: "release"},
		{name: "test", env: "Test", want: "test"},
		{name: "empty", want: "debug"},
		{name: "whitespace", env: " \t", want: "debug"},
		{name: "invalid", env: "production"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHAREO_SERVER_MODE", tc.env)
			cfg, err := Load("../../deploy/config.orbstack.yaml")
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "server.mode") {
					t.Fatalf("Load() error = %v, want server.mode validation error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.Server.Mode != tc.want {
				t.Fatalf("server mode = %q, want %q", cfg.Server.Mode, tc.want)
			}
		})
	}
}

func TestLoadTrustedOriginsOverride(t *testing.T) {
	t.Setenv("SHAREO_JWT_SECRET", "test-secret")
	tests := []struct {
		name string
		env  string
		want []string
	}{
		{name: "empty"},
		{name: "whitespace", env: " \t"},
		{name: "blank entries", env: ", ,\t,"},
		{
			name: "origins with blank entries",
			env:  " https://example.com/ , , http://localhost:18080, ",
			want: []string{"https://example.com", "http://localhost:18080"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHAREO_TRUSTED_ORIGINS", tc.env)
			cfg, err := Load("../../deploy/config.orbstack.yaml")
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if !slices.Equal(cfg.Server.TrustedOrigins, tc.want) {
				t.Fatalf("trusted origins = %q, want %q", cfg.Server.TrustedOrigins, tc.want)
			}
		})
	}
}

func TestLoadTrustedProxiesOverride(t *testing.T) {
	t.Setenv("SHAREO_JWT_SECRET", "test-secret")
	tests := []struct {
		name    string
		env     string
		want    []string
		wantErr bool
	}{
		{name: "empty"},
		{name: "blank entries", env: ", ,\t,"},
		{
			name: "IPs and CIDRs",
			env:  " 127.0.0.1, , ::1, 172.16.0.0/12, 2001:db8::/32 ",
			want: []string{"127.0.0.1", "::1", "172.16.0.0/12", "2001:db8::/32"},
		},
		{name: "invalid CIDR", env: "127.0.0.1, 172.16.0.0/33", wantErr: true},
		{name: "invalid IP", env: "proxy.example.com", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHAREO_TRUSTED_PROXIES", tc.env)
			cfg, err := Load("../../deploy/config.orbstack.yaml")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "server.trusted_proxies") {
					t.Fatalf("Load() error = %v, want server.trusted_proxies validation error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if !slices.Equal(cfg.Server.TrustedProxies, tc.want) {
				t.Fatalf("trusted proxies = %q, want %q", cfg.Server.TrustedProxies, tc.want)
			}
		})
	}
}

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
