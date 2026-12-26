package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
	"gopkg.in/yaml.v3"
)

func TestObservabilityConfigDefaultsAndV8Validation(t *testing.T) {
	raw := `config-version: 8
server:
  port: 8317
observability:
  enabled: true
  clickhouse:
    endpoint: "http://127.0.0.1:8123"
    database: "cliproxy_obs"
    username: "cliproxy_obs"
    password: "synthetic-password"
    batch-size: 64
    flush-interval-ms: 1500
    max-queue-items: 1024
    max-queue-bytes: 67108864
    max-disk-bytes: 17179869184
    min-free-disk-bytes: 10737418240
    max-body-bytes: 4194304
  logs:
    debug: false
    request-log: false
  usage:
    usage-statistics-enabled: false
  pprof:
    enable: false
    addr: "127.0.0.1:8316"
`
	if err := ValidateV8Config([]byte(raw)); err != nil {
		t.Fatalf("ValidateV8Config rejected valid observability config: %v", err)
	}

	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Observability.Enabled {
		t.Fatal("expected observability.enabled=true")
	}
	if !cfg.Observability.ClickHouse.ShouldCaptureBodies() {
		t.Fatal("expected capture-bodies default true")
	}
	if cfg.Observability.ClickHouse.MaxDiskBytes != observability.DefaultMaxDiskBytes {
		t.Fatalf("max-disk-bytes = %d, want %d", cfg.Observability.ClickHouse.MaxDiskBytes, observability.DefaultMaxDiskBytes)
	}
	if cfg.Observability.ClickHouse.MinFreeDiskBytes != observability.DefaultMinFreeDiskBytes {
		t.Fatalf("min-free-disk-bytes = %d, want %d", cfg.Observability.ClickHouse.MinFreeDiskBytes, observability.DefaultMinFreeDiskBytes)
	}

	if got := cfg.Observability.ToRuntimeConfig().ClickHouse.MaxQueueBytes; got != 64<<20 {
		t.Fatalf("max-queue-bytes = %d, want %d", got, 64<<20)
	}

	cloned := cfg.CloneForRuntime()
	f := false
	cloned.Observability.ClickHouse.CaptureBodies = &f
	if !cfg.Observability.ClickHouse.ShouldCaptureBodies() {
		t.Fatal("CloneForRuntime shared CaptureBodies pointer")
	}
}

func TestObservabilityConfigDefaultsDisabledAndValidationRejectsBadDB(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("port: 8317\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Observability.Enabled {
		t.Fatal("expected observability disabled by default")
	}
	if cfg.Observability.ToRuntimeConfig().ClickHouse.Database != observability.DefaultClickHouseDatabase {
		t.Fatalf("database = %q", cfg.Observability.ToRuntimeConfig().ClickHouse.Database)
	}

	if got := cfg.Observability.ToRuntimeConfig().ClickHouse.MaxQueueBytes; got != observability.DefaultMaxQueueBytes {
		t.Fatalf("default max-queue-bytes = %d, want %d", got, observability.DefaultMaxQueueBytes)
	}

	badFile := filepath.Join(t.TempDir(), "bad.yaml")
	badYAML := "port: 8317\nobservability:\n  enabled: true\n  clickhouse:\n    database: \"bad; DROP TABLE x\"\n"
	if err := os.WriteFile(badFile, []byte(badYAML), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badFile); err == nil {
		t.Fatal("expected invalid clickhouse database name to fail validation")
	}
}

func TestObservabilityStorageOptions(t *testing.T) {
	load := func(t *testing.T, clickhouse string) (*Config, error) {
		t.Helper()
		raw := "config-version: 8\nserver:\n  port: 8317\nobservability:\n  enabled: true\n  clickhouse:\n    database: \"cliproxy_obs\"\n" + clickhouse
		if err := ValidateV8Config([]byte(raw)); err != nil {
			return nil, err
		}
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(file)
	}

	for _, tc := range []struct {
		name, yaml, mode string
		strip, delta     bool
	}{
		{"defaults", "", observability.CaptureBodiesErrors, true, true},
		{"capture disabled", "    capture-bodies: false\n", observability.CaptureBodiesNone, true, true},
		{"explicit", "    capture-bodies-mode: all\n    strip-base64-media: false\n    delta-messages: false\n", observability.CaptureBodiesAll, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(t, tc.yaml)
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Observability.ToRuntimeConfig().ClickHouse
			if got.CaptureBodiesMode != tc.mode || got.StripBase64Media != tc.strip || got.DeltaMessages != tc.delta {
				t.Fatalf("mode %q strip %v delta %v", got.CaptureBodiesMode, got.StripBase64Media, got.DeltaMessages)
			}
		})
	}

	if _, err := load(t, "    capture-bodies-mode: sometimes\n"); err == nil {
		t.Fatal("expected invalid capture-bodies-mode to fail validation")
	}

	out, err := yaml.Marshal(ObservabilityConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "enabled: true\n" {
		t.Fatalf("unset options were serialized: %s", out)
	}
}
