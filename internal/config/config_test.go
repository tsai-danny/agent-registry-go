package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadMissingFileUsesDefaults(t *testing.T) {
	t.Setenv("CARD_CACHE_TTL", "")
	t.Setenv("SEARCH_TOP_K", "")
	cfg, err := Load(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}
	if cfg.CardCacheTTL != 10*time.Minute || cfg.SearchTopK != 3 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
}

func TestLoadFile(t *testing.T) {
	t.Setenv("CARD_CACHE_TTL", "")
	t.Setenv("SEARCH_TOP_K", "")
	t.Setenv("MAX_BLOCK_TIME", "")
	t.Setenv("REGISTRY_ADDR", "")
	t.Setenv("MCP_ADDR", "")
	t.Setenv("SYSTEMONE_URL", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{
		"card_cache_ttl":"5m","search_top_k":7,"max_block_time":"1s",
		"sysone_base_url":"http://x/v1/systemone","registry_addr":":9999",
		"mcp_addr":":9998"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CardCacheTTL != 5*time.Minute || cfg.SearchTopK != 7 || cfg.MaxBlockTime != time.Second {
		t.Fatalf("file not applied: %+v", cfg)
	}
	if cfg.SysoneBaseURL != "http://x/v1/systemone" || cfg.RegistryAddr != ":9999" {
		t.Fatalf("strings not applied: %+v", cfg)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"search_top_k":7,"registry_addr":":9999"}`), 0o644)

	t.Setenv("SEARCH_TOP_K", "2")
	t.Setenv("REGISTRY_ADDR", ":1234")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SearchTopK != 2 || cfg.RegistryAddr != ":1234" {
		t.Fatalf("env should win: %+v", cfg)
	}
}

func TestMalformedFileErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{not json`), 0o644)
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}

func TestUnknownFieldErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"search_top_k":3,"mcp_transport":"http"}`), 0o644)
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for unknown config key")
	}
}

func TestEmptyAPIKeyAllowed(t *testing.T) {
	t.Setenv("SYSTEMONE_API_KEY", "")
	cfg := Default()
	if cfg.SysoneAPIKey != "" {
		t.Fatalf("api key should default empty, got %q", cfg.SysoneAPIKey)
	}
}
