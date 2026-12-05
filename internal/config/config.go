// Package config holds the Agent Registry runtime configuration.
//
// Precedence (low → high): struct defaults < config file < environment.
// The config file defaults to "config.json" next to the executable and can be
// overridden with --config <path>. Environment variables always win so secrets
// (e.g. the sysone API key) never need to live in a file. Tests should build
// Config directly to stay deterministic.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Config is the full runtime configuration for the registry.
type Config struct {
	// CardCacheTTL is how long a cached agent card stays fresh before a query
	// triggers an async refresh (stale-while-revalidate). Default 10m.
	CardCacheTTL time.Duration
	// SearchTopK is the number of candidates search_agents returns. Default 3.
	SearchTopK int
	// SysoneTimeout is the sysone client timeout. Default 30s.
	SysoneTimeout time.Duration
	// MaxTaskLifetime caps a single task's wall-clock life. Default 3h.
	MaxTaskLifetime time.Duration
	// IdleTimeout GCs tasks with no activity beyond this threshold. Default 30m.
	IdleTimeout time.Duration
	// MaxBlockTime caps how long a resource read holds before returning a
	// still-working snapshot. Default 30s.
	MaxBlockTime time.Duration

	// SysoneBaseURL is the full POST endpoint for the decision model.
	SysoneBaseURL string
	// SysoneAPIKey is sent as a bearer token; never logged. May be empty for a
	// local decision model.
	SysoneAPIKey string
	// SysoneModel is only used in router mode.
	SysoneModel string

	// StaleFailThreshold is the consecutive refresh failures after which an
	// agent is dropped from candidates (agent_stale). Default 3.
	StaleFailThreshold int

	// RegistryAddr is the listen address for the registration REST API.
	RegistryAddr string
	// MCPAddr is the listen address for the MCP streamable HTTP server.
	MCPAddr string
	// CallbackBaseURL is the base URL A2A servers push task updates to (e.g.
	// http://registry:8081). When empty, push is not requested. The full
	// callback URL is CallbackBaseURL + "/push/" + task_id.
	CallbackBaseURL string
}

// fileConfig mirrors Config with JSON tags and string durations so the on-disk
// format stays human-friendly (e.g. "10m", "30s", "3h").
type fileConfig struct {
	CardCacheTTL       string `json:"card_cache_ttl"`
	SearchTopK         int    `json:"search_top_k"`
	SysoneTimeout      string `json:"sysone_timeout"`
	MaxTaskLifetime    string `json:"max_task_lifetime"`
	IdleTimeout        string `json:"idle_timeout"`
	MaxBlockTime       string `json:"max_block_time"`
	SysoneBaseURL      string `json:"sysone_base_url"`
	SysoneAPIKey       string `json:"sysone_api_key"`
	SysoneModel        string `json:"sysone_model"`
	StaleFailThreshold int    `json:"stale_fail_threshold"`
	RegistryAddr       string `json:"registry_addr"`
	MCPAddr            string `json:"mcp_addr"`
	CallbackBaseURL    string `json:"callback_base_url"`
}

// Default returns a Config populated with the PRD §12 defaults.
func Default() Config {
	return Config{
		CardCacheTTL:       10 * time.Minute,
		SearchTopK:         3,
		SysoneTimeout:      30 * time.Second,
		MaxTaskLifetime:    3 * time.Hour,
		IdleTimeout:        30 * time.Minute,
		MaxBlockTime:       30 * time.Second,
		SysoneBaseURL:      envOr("SYSTEMONE_URL", "http://localhost:8080/v1/systemone"),
		SysoneAPIKey:       os.Getenv("SYSTEMONE_API_KEY"),
		SysoneModel:        os.Getenv("SYSTEMONE_MODEL"),
		StaleFailThreshold: 3,
		RegistryAddr:       envOr("REGISTRY_ADDR", ":8081"),
		MCPAddr:            envOr("MCP_ADDR", ":8082"),
		CallbackBaseURL:    os.Getenv("CALLBACK_BASE_URL"),
	}
}

// DefaultPath returns the default config file location: "config.json" next to
// the running executable.
func DefaultPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "config.json"
	}
	return filepath.Join(filepath.Dir(exe), "config.json")
}

// Load builds the config using path (or the default location when path is
// empty), then applies environment overrides. A missing file is not an error;
// malformed JSON or an unreadable file returns an error.
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		path = DefaultPath()
	}
	if err := cfg.applyFile(path); err != nil {
		return cfg, err
	}
	cfg.applyEnv()
	return cfg, nil
}

// applyFile overlays a JSON config file onto the config. A missing file is
// ignored (defaults + env still apply).
func (c *Config) applyFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var fc fileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fc); err != nil {
		// Surface unknown/misspelled keys as an error so config mistakes are
		// not silently ignored.
		return fmt.Errorf("invalid config file %s: %w", path, err)
	}
	fc.applyTo(c)
	return nil
}

// applyTo overlays the file values that were actually set (non-empty) onto c.
func (fc fileConfig) applyTo(c *Config) {
	setDur(&c.CardCacheTTL, fc.CardCacheTTL)
	if fc.SearchTopK > 0 {
		c.SearchTopK = fc.SearchTopK
	}
	setDur(&c.SysoneTimeout, fc.SysoneTimeout)
	setDur(&c.MaxTaskLifetime, fc.MaxTaskLifetime)
	setDur(&c.IdleTimeout, fc.IdleTimeout)
	setDur(&c.MaxBlockTime, fc.MaxBlockTime)
	if fc.SysoneBaseURL != "" {
		c.SysoneBaseURL = fc.SysoneBaseURL
	}
	if fc.SysoneAPIKey != "" {
		c.SysoneAPIKey = fc.SysoneAPIKey
	}
	if fc.SysoneModel != "" {
		c.SysoneModel = fc.SysoneModel
	}
	if fc.StaleFailThreshold > 0 {
		c.StaleFailThreshold = fc.StaleFailThreshold
	}
	if fc.RegistryAddr != "" {
		c.RegistryAddr = fc.RegistryAddr
	}
	if fc.MCPAddr != "" {
		c.MCPAddr = fc.MCPAddr
	}
	if fc.CallbackBaseURL != "" {
		c.CallbackBaseURL = fc.CallbackBaseURL
	}
}

// applyEnv overlays environment variables (highest precedence).
func (c *Config) applyEnv() {
	if v := os.Getenv("CARD_CACHE_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.CardCacheTTL = d
		}
	}
	if v := os.Getenv("SEARCH_TOP_K"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.SearchTopK = n
		}
	}
	if v := os.Getenv("SYSONE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.SysoneTimeout = d
		}
	}
	if v := os.Getenv("MAX_BLOCK_TIME"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.MaxBlockTime = d
		}
	}
	if v := os.Getenv("IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.IdleTimeout = d
		}
	}
	if v := os.Getenv("MAX_TASK_LIFETIME"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.MaxTaskLifetime = d
		}
	}
	if v := os.Getenv("SYSTEMONE_URL"); v != "" {
		c.SysoneBaseURL = v
	}
	if v := os.Getenv("SYSTEMONE_API_KEY"); v != "" {
		c.SysoneAPIKey = v
	}
	if v := os.Getenv("SYSTEMONE_MODEL"); v != "" {
		c.SysoneModel = v
	}
	if v := os.Getenv("REGISTRY_ADDR"); v != "" {
		c.RegistryAddr = v
	}
	if v := os.Getenv("MCP_ADDR"); v != "" {
		c.MCPAddr = v
	}
	if v := os.Getenv("CALLBACK_BASE_URL"); v != "" {
		c.CallbackBaseURL = v
	}
}

func setDur(dst *time.Duration, s string) {
	if s == "" {
		return
	}
	if d, err := time.ParseDuration(s); err == nil {
		*dst = d
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
