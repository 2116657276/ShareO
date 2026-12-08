package config

import "testing"

func TestApplyEnvOverridesR2Storage(t *testing.T) {
	for _, test := range []struct {
		name     string
		endpoint string
		bucket   string
		wantErr  bool
	}{
		{name: "local"},
		{name: "r2", endpoint: "account.r2.cloudflarestorage.com", bucket: "shareo-test"},
		{name: "missing bucket", endpoint: "account.r2.cloudflarestorage.com", wantErr: true},
		{name: "missing endpoint", bucket: "shareo-test", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SHAREO_R2_ENDPOINT", test.endpoint)
			t.Setenv("SHAREO_R2_BUCKET", test.bucket)
			local := MinIOConfig{Endpoint: "minio:9000", Bucket: "shareo"}
			cfg := &Config{MinIO: local}

			err := applyEnvOverrides(cfg)
			if (err != nil) != test.wantErr {
				t.Fatalf("applyEnvOverrides() error = %v, want error: %v", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			want := local
			if test.endpoint != "" {
				want.Endpoint, want.Bucket, want.R2 = test.endpoint, test.bucket, true
			}
			if cfg.MinIO.Endpoint != want.Endpoint || cfg.MinIO.Bucket != want.Bucket || cfg.MinIO.R2 != want.R2 {
				t.Fatal("unexpected object storage configuration")
			}
		})
	}
}
