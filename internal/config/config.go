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
	// PollInterval is how often a hold re-polls tasks/get while blocked.
	// Default 2s (PRD §5.2).
	PollInterval time.Duration
	// TerminalRetention is how long a terminal task stays in memory after its
	// last activity, so callers can still read the final snapshot. Past it the
	// task (with subscription and waiter) is reclaimed. Default 10m (PRD §4.6).
	TerminalRetention time.Duration
	// TombstoneTTL is how long a deleted agent's id stays reserved. Default 24h
	// (PRD §3.3).
	TombstoneTTL time.Duration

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
	// SearchMinScore drops decision-model candidates whose probability is at or
	// below this value before top-k truncation. 0 disables the filter
	// (PRD §4.1).
	SearchMinScore float64

	// RegistryAddr is the listen address for the registration REST API.
	RegistryAddr string
	// MCPAddr is the listen address for the MCP streamable HTTP server.
	MCPAddr string
	// PushAddr is the listen address for the A2A push callback listener, kept
	// separate from the unauthenticated admin API (PRD §5.4).
	PushAddr string
	// CallbackBaseURL is the base URL A2A servers push task updates to (e.g.
	// http://registry:8091). When empty, push is not requested. The full
	// callback URL is CallbackBaseURL + "/push/" + task_id.
	CallbackBaseURL string
}

// fileConfig mirrors Config with JSON tags and string durations so the on-disk
// format stays human-friendly (e.g. "10m", "30s", "3h").
type fileConfig struct {
	CardCacheTTL       string  `json:"card_cache_ttl"`
	SearchTopK         int     `json:"search_top_k"`
	SearchMinScore     float64 `json:"search_min_score"`
	SysoneTimeout      string  `json:"sysone_timeout"`
	MaxTaskLifetime    string  `json:"max_task_lifetime"`
	IdleTimeout        string  `json:"idle_timeout"`
	TerminalRetention  string  `json:"terminal_retention"`
	TombstoneTTL       string  `json:"tombstone_ttl"`
	MaxBlockTime       string  `json:"max_block_time"`
	PollInterval       string  `json:"poll_interval"`
	SysoneBaseURL      string  `json:"sysone_base_url"`
	SysoneAPIKey       string  `json:"sysone_api_key"`
	SysoneModel        string  `json:"sysone_model"`
	StaleFailThreshold int     `json:"stale_fail_threshold"`
	RegistryAddr       string  `json:"registry_addr"`
	MCPAddr            string  `json:"mcp_addr"`
	PushAddr           string  `json:"push_addr"`
	CallbackBaseURL    string  `json:"callback_base_url"`
}

// Default returns a Config populated with the PRD §12 defaults.
func Default() Config {
	return Config{
		CardCacheTTL:       10 * time.Minute,
		SearchTopK:         3,
		SysoneTimeout:      30 * time.Second,
		MaxTaskLifetime:    3 * time.Hour,
		IdleTimeout:        30 * time.Minute,
		TerminalRetention:  10 * time.Minute,
		TombstoneTTL:       24 * time.Hour,
		MaxBlockTime:       30 * time.Second,
		PollInterval:       2 * time.Second,
		SysoneBaseURL:      envOr("SYSTEMONE_URL", "http://localhost:8080/v1/systemone"),
		SysoneAPIKey:       os.Getenv("SYSTEMONE_API_KEY"),
		SysoneModel:        os.Getenv("SYSTEMONE_MODEL"),
		StaleFailThreshold: 3,
		SearchMinScore:     0,
		RegistryAddr:       envOr("REGISTRY_ADDR", ":8081"),
		MCPAddr:            envOr("MCP_ADDR", ":8082"),
		PushAddr:           envOr("PUSH_ADDR", ":8091"),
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
	if err := cfg.applyEnv(); err != nil {
		return cfg, err
	}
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
	if err := fc.applyTo(c); err != nil {
		return fmt.Errorf("invalid config file %s: %w", path, err)
	}
	return nil
}

// applyTo overlays the file values that were actually set (non-empty) onto c.
// A malformed or non-positive value is an error: silently keeping the default
// hides config mistakes from operators and from the agent-friendly error path.
func (fc fileConfig) applyTo(c *Config) error {
	if err := setDur(&c.CardCacheTTL, fc.CardCacheTTL, "card_cache_ttl"); err != nil {
		return err
	}
	if fc.SearchTopK > 0 {
		c.SearchTopK = fc.SearchTopK
	}
	if fc.SearchMinScore > 0 {
		c.SearchMinScore = fc.SearchMinScore
	}
	if err := setDur(&c.SysoneTimeout, fc.SysoneTimeout, "sysone_timeout"); err != nil {
		return err
	}
	if err := setDur(&c.MaxTaskLifetime, fc.MaxTaskLifetime, "max_task_lifetime"); err != nil {
		return err
	}
	if err := setDur(&c.IdleTimeout, fc.IdleTimeout, "idle_timeout"); err != nil {
		return err
	}
	if err := setDur(&c.TerminalRetention, fc.TerminalRetention, "terminal_retention"); err != nil {
		return err
	}
	if err := setDur(&c.TombstoneTTL, fc.TombstoneTTL, "tombstone_ttl"); err != nil {
		return err
	}
	if err := setDur(&c.MaxBlockTime, fc.MaxBlockTime, "max_block_time"); err != nil {
		return err
	}
	if err := setDur(&c.PollInterval, fc.PollInterval, "poll_interval"); err != nil {
		return err
	}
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
	if fc.PushAddr != "" {
		c.PushAddr = fc.PushAddr
	}
	if fc.CallbackBaseURL != "" {
		c.CallbackBaseURL = fc.CallbackBaseURL
	}
	return nil
}

// applyEnv overlays environment variables (highest precedence). Bad values are
// reported instead of ignored.
func (c *Config) applyEnv() error {
	for _, e := range []struct {
		key string
		dst *time.Duration
	}{
		{"CARD_CACHE_TTL", &c.CardCacheTTL},
		{"SYSONE_TIMEOUT", &c.SysoneTimeout},
		{"MAX_BLOCK_TIME", &c.MaxBlockTime},
		{"POLL_INTERVAL", &c.PollInterval},
		{"IDLE_TIMEOUT", &c.IdleTimeout},
		{"TERMINAL_RETENTION", &c.TerminalRetention},
		{"TOMBSTONE_TTL", &c.TombstoneTTL},
		{"MAX_TASK_LIFETIME", &c.MaxTaskLifetime},
	} {
		if err := setDur(e.dst, os.Getenv(e.key), e.key); err != nil {
			return err
		}
	}
	if v := os.Getenv("SEARCH_TOP_K"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("invalid %s=%q: expected a positive integer", "SEARCH_TOP_K", v)
		}
		c.SearchTopK = n
	}
	if v := os.Getenv("SEARCH_MIN_SCORE"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 {
			return fmt.Errorf("invalid SEARCH_MIN_SCORE=%q: expected a number >= 0", v)
		}
		c.SearchMinScore = f
	}
	for _, e := range []struct {
		key string
		dst *string
	}{
		{"SYSTEMONE_URL", &c.SysoneBaseURL},
		{"SYSTEMONE_API_KEY", &c.SysoneAPIKey},
		{"SYSTEMONE_MODEL", &c.SysoneModel},
		{"REGISTRY_ADDR", &c.RegistryAddr},
		{"MCP_ADDR", &c.MCPAddr},
		{"PUSH_ADDR", &c.PushAddr},
		{"CALLBACK_BASE_URL", &c.CallbackBaseURL},
	} {
		if v := os.Getenv(e.key); v != "" {
			*e.dst = v
		}
	}
	return nil
}

// setDur parses a Go duration string (e.g. "10m") into dst. Empty input keeps
// the current value; anything unparseable or non-positive is an error.
func setDur(dst *time.Duration, s, name string) error {
	if s == "" {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid %s=%q: expected a Go duration such as \"30s\" or \"10m\"", name, s)
	}
	if d <= 0 {
		return fmt.Errorf("invalid %s=%q: must be greater than 0", name, s)
	}
	*dst = d
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
