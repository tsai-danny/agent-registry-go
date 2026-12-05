// Command registry runs the Agent Registry: an MCP server (stdio or HTTP) for
// LLM runtimes plus a registration REST API and a background GC loop.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	a2aclient "github.com/tsai-danny/agent-registry-go/internal/a2a"
	"github.com/tsai-danny/agent-registry-go/internal/config"
	"github.com/tsai-danny/agent-registry-go/internal/domain"
	"github.com/tsai-danny/agent-registry-go/internal/gc"
	"github.com/tsai-danny/agent-registry-go/internal/mcpserver"
	"github.com/tsai-danny/agent-registry-go/internal/registryapi"
	"github.com/tsai-danny/agent-registry-go/internal/service"
	"github.com/tsai-danny/agent-registry-go/internal/store"
	decider "github.com/tsai-danny/agent-registry-go/internal/sysone"
)

func main() {
	configPath := flag.String("config", "", "path to config.json (default: config.json next to the executable)")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// Card fetcher: resolve the agent card from the first endpoint.
	fetcher := func(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
		return resolveCard(ctx, endpoint)
	}
	st := store.New(fetcher, store.StoreConfig{
		CardCacheTTL:       cfg.CardCacheTTL,
		StaleFailThreshold: cfg.StaleFailThreshold,
	})

	dec, err := decider.New(cfg.SysoneBaseURL, cfg.SysoneAPIKey, cfg.SysoneModel, cfg.SysoneTimeout)
	if err != nil {
		log.Fatalf("sysone client: %v", err)
	}
	svc := service.New(st, cfg, dec)

	// Background GC.
	gcRunner := gc.New(st, cancelTask, cfg.MaxTaskLifetime, cfg.IdleTimeout, time.Minute)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go gcRunner.Run(ctx)

	// Registration REST API.
	regSrv := &http.Server{
		Addr:              cfg.RegistryAddr,
		Handler:           registryapi.New(st).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("registration API listening on %s", cfg.RegistryAddr)
		if err := regSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("registration API: %v", err)
		}
	}()

	// MCP server.
	mcpSrv := mcpserver.New(svc)
	switch cfg.MCPTransport {
	case "http":
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return mcpSrv.MCPServer()
		}, nil)
		httpSrv := &http.Server{
			Addr:              cfg.MCPAddr,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("MCP (http) listening on %s", cfg.MCPAddr)
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("MCP http: %v", err)
			}
		}()
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	default:
		log.Printf("MCP (stdio) serving; registry API on %s", cfg.RegistryAddr)
		if err := mcpSrv.MCPServer().Run(ctx, &mcp.StdioTransport{}); err != nil {
			log.Printf("MCP stdio: %v", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = regSrv.Shutdown(shutdownCtx)
}

// cancelTask is the GC best-effort cancel at a task's bound endpoint.
func cancelTask(ctx context.Context, t *domain.Task) {
	cli := a2aclient.New(t.BoundEndpoint)
	_, _ = cli.Cancel(ctx, t.A2ATaskID)
}

// resolveCard fetches an agent card from an endpoint via the A2A resolver.
func resolveCard(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
	resolver := agentcard.NewResolver(nil)
	return resolver.Resolve(ctx, endpoint)
}
