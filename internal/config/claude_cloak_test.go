package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeClaudeCloakCacheTTL(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"5m", ClaudeCloakCacheTTL5m, true},
		{" 5M ", ClaudeCloakCacheTTL5m, true},
		{"1h", ClaudeCloakCacheTTL1h, true},
		{" 1H ", ClaudeCloakCacheTTL1h, true},
		{"30m", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeClaudeCloakCacheTTL(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizeClaudeCloakCacheTTL(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
		err := ValidateClaudeCloakCacheTTL(tc.in)
		if tc.wantOK && err != nil {
			t.Errorf("ValidateClaudeCloakCacheTTL(%q) unexpected error: %v", tc.in, err)
		}
		if !tc.wantOK && err == nil {
			t.Errorf("ValidateClaudeCloakCacheTTL(%q) expected error, got nil", tc.in)
		}
	}
}

func TestLoadConfig_ClaudeKeyCloakCacheTTLNormalization(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlBody := "" +
		"claude-api-key:\n" +
		"  - api-key: \"sk-ant-key\"\n" +
		"    base-url: \"https://api.anthropic.com\"\n" +
		"    cloak:\n" +
		"      mode: \"always\"\n" +
		"      cache-ttl: \" 1H \"\n"
	if errWrite := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	cfg, errLoad := LoadConfig(cfgPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].Cloak == nil {
		t.Fatalf("expected 1 ClaudeKey with Cloak config, got %+v", cfg.ClaudeKey)
	}
	if cfg.ClaudeKey[0].Cloak.CacheTTL != ClaudeCloakCacheTTL1h {
		t.Errorf("key cloak.CacheTTL = %q, want %q", cfg.ClaudeKey[0].Cloak.CacheTTL, ClaudeCloakCacheTTL1h)
	}
}
