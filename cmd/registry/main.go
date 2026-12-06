// Command registry runs the Agent Registry: an MCP server (streamable HTTP),
// a registration REST API, a separate A2A push callback listener, and a
// background GC loop.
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
	// One A2A connection cache for the whole process: the service uses it for
	// task traffic, the GC canceller reuses it, and the store evicts entries for
	// endpoints that disappear.
	shared := a2aclient.NewClients()
	st := store.New(fetcher, store.StoreConfig{
		CardCacheTTL:       cfg.CardCacheTTL,
		StaleFailThreshold: cfg.StaleFailThreshold,
		TombstoneTTL:       cfg.TombstoneTTL,
		EndpointRetired:    shared.Evict,
	})

	dec, err := decider.New(cfg.SysoneBaseURL, cfg.SysoneAPIKey, cfg.SysoneModel, cfg.SysoneTimeout)
	if err != nil {
		log.Fatalf("sysone client: %v", err)
	}
	svc := service.New(st, cfg, dec)

	// Background GC. Terminal tasks are reclaimed after terminal_retention so
	// their final snapshot stays readable (PRD §4.6). The canceller shares the
	// service's A2A connection cache instead of re-dialing per task.
	gcRunner := gc.New(st, gcCanceller(svc.A2AClients()), cfg.MaxTaskLifetime, cfg.IdleTimeout, time.Minute, cfg.TerminalRetention)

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

	// MCP server: streamable HTTP (the only supported transport).
	mcpSrv := mcpserver.New(svc)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return mcpSrv.MCPServer()
	}, nil)
	httpSrv := &http.Server{
		Addr:              cfg.MCPAddr,
		Handler:           mcpHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("MCP (streamable http) listening on %s; registry API on %s", cfg.MCPAddr, cfg.RegistryAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("MCP http: %v", err)
		}
	}()

	// A2A push callback listener: kept on its own address so the unauthenticated
	// admin API never serves the (token-verified) callback route (PRD §5.4).
	pushSrv := &http.Server{
		Addr:              cfg.PushAddr,
		Handler:           registryapi.NewPush(st).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("push callback listener listening on %s", cfg.PushAddr)
		if err := pushSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("push listener: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	_ = regSrv.Shutdown(shutdownCtx)
	_ = pushSrv.Shutdown(shutdownCtx)
	svc.Close()
}

// gcCanceller is the GC best-effort cancel at a task's bound endpoint, reusing
// the shared A2A connection cache when one exists.
func gcCanceller(shared *a2aclient.Clients) gc.Canceller {
	return func(ctx context.Context, t *domain.Task) {
		var cli *a2aclient.Client
		if shared != nil {
			cli = a2aclient.NewShared(t.BoundEndpoint, shared)
		} else {
			cli = a2aclient.New(t.BoundEndpoint)
		}
		_, _ = cli.Cancel(ctx, t.A2ATaskID)
	}
}

// resolveCard fetches an agent card from an endpoint via the A2A resolver.
func resolveCard(ctx context.Context, endpoint string) (*a2a.AgentCard, error) {
	resolver := agentcard.NewResolver(nil)
	return resolver.Resolve(ctx, endpoint)
}
