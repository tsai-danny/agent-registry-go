// Package config holds the Agent Registry runtime configuration.
//
// Defaults are fixed by PRD §12 and must not be changed arbitrarily. Every
// field can be overridden through environment variables or explicit options so
// tests stay deterministic while production keeps the documented defaults.
package config

import (
	"os"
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
	// SysoneAPIKey is sent as a bearer token; never logged.
	SysoneAPIKey string
	// SysoneModel is only used in router mode.
	SysoneModel string

	// StaleFailThreshold is the consecutive refresh failures after which an
	// agent is dropped from candidates (agent_stale). Default 3.
	StaleFailThreshold int

	// RegistryAddr is the listen address for the registration REST API.
	RegistryAddr string
	// MCPTransport selects "stdio" (default) or "http" for the MCP server.
	MCPTransport string
	// MCPAddr is the listen address when MCPTransport is "http".
	MCPAddr string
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
		MCPTransport:       envOr("MCP_TRANSPORT", "stdio"),
		MCPAddr:            envOr("MCP_ADDR", ":8082"),
	}
}

// withEnv applies environment overrides on top of a base config. Callers that
// need deterministic values (tests) should construct Config directly instead.
func (c Config) withEnv() Config {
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
	return c
}

// Load returns the default config with environment overrides applied.
func Load() Config {
	return Default().withEnv()
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
