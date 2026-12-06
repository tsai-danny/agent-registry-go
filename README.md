# Agent Registry

A hub that lets authorized agents **dynamically discover and invoke remote A2A agents**.

Agent Registry packages "register, discover, and invoke A2A agents" into MCP tools / resources and
registers them with the MCP Gateway. As a result, any agent authorized by the Gateway can, at runtime
and according to its own RBAC and the current request, obtain information about which A2A agents are
available, which one to pick, and how to call them — gaining dynamic orchestration with near-zero
intrusion.

> 中文版：[readme_tw.md](readme_tw.md)

---

## Background: dynamic capability

Traditionally, an agent must hardcode the peer's address, interface, and credentials into its own
configuration before it can use an external capability. This breaks down quickly when peers change and
when different requests / different agents are allowed to use different capabilities.

This project hands that dynamic layer to the **MCP Gateway**:

- The Gateway decides, per **agent and request user RBAC**, "who can use which MCP capability right now".
- Agent Registry's MCP tools are registered with the Gateway, so an **authorized agent** naturally gains
  the ability to dynamically discover and invoke remote A2A agents — without changing the agent's code or
  configuration.

```mermaid
flowchart LR
  RU[Request User] -->|delegation on-behalf-of| A[Agent Runtime]
  A -->|MCP client| GW[MCP Gateway]
  GW -->|RBAC: agent × request user| REG[Agent Registry]
  REG -->|discover/invoke| A2A[A2A Agents]
```

In this chain, Registry only implements "discovery and invocation of A2A agents" as an MCP interface;
authentication, authorization, and routing are the Gateway's responsibility. Registry does not redo NLP
and does not rewrite A2A state/error.

---

## What it provides

To an LLM / agent runtime, Registry exposes four tools and one resource:

| Capability | MCP interface | One-liner |
|------------|---------------|-----------|
| Discover | `search_agents` | Natural-language need → ranked candidate A2A agents |
| Invoke | `invoke_agent` | Create an A2A task on the chosen agent, get a task id |
| Supply | `input_prompt` | Provide input when a task is stuck in `input-required` |
| Cancel | `cancel_task` | Proactively terminate a task (timing decided by the caller) |
| Track | `agent://{task_id}` | Poll task state until terminal |

Details (parameters, error codes, state machine, data model) live in [PRD.md](PRD.md) and are not
repeated here. For "why it is designed this way" read the PRD; for "how to run it" read below.

---

## Architecture

```mermaid
flowchart LR
  RU[Request User] -->|delegation| A[Agent Runtime]
  A -->|completions| LLMGW[LLM Gateway]
  LLMGW -->|provider routing| LLM[LLM Provider]
  A -->|MCP client| MCPGW[MCP Gateway]
  MCPGW -->|RBAC| REG[Agent Registry]
  REG -->|sysone API| DM[Local Decision Model]
  REG -->|A2A client| EP[A2A Agent Endpoint]
```

The Agent Runtime connects to both the **LLM Gateway** (inference plane, picks the LLM provider) and the
**MCP Gateway** (tool plane). Registry is a backend MCP server of the MCP Gateway, and the decision model
is called directly by Registry.

Registry is layered by responsibility, each layer mapping to a PRD section:

| Layer | Package | Responsibility |
|-------|---------|----------------|
| Interface | `internal/mcpserver`, `internal/registryapi` | MCP tools/resource, registration REST API |
| Orchestration | `internal/service` | Wire discover/invoke/track, resource hold |
| State | `internal/store` | Single-point in-memory: RR, card cache, task, subscription |
| Dependencies | `internal/sysone`, `internal/a2a` | Decision model, A2A client |
| Other | `internal/config`, `internal/domain`, `internal/gc` | Config, data model/error codes, background GC |

---

## Configuration

Config precedence (low → high): **program defaults < config file < environment variables**.
On startup it reads `config.json` from the same directory by default (falls back to defaults if absent);
use `--config <path>` for another location. Environment variables always win, so secrets (e.g.
`SYSTEMONE_API_KEY`) need not live in a file. The local decision model's API key may be empty.
See [config_example.json](config_example.json).

| config key | Env var | Default | Description |
|------------|---------|---------|-------------|
| `sysone_base_url` | `SYSTEMONE_URL` | `http://localhost:8080/v1/systemone` | Decision model endpoint |
| `sysone_api_key` | `SYSTEMONE_API_KEY` | empty | Bearer token (not logged; may be empty for local model) |
| `sysone_model` | `SYSTEMONE_MODEL` | — | Used only in router mode |
| `sysone_timeout` | `SYSONE_TIMEOUT` | `30s` | sysone client timeout |
| `search_top_k` | `SEARCH_TOP_K` | `3` | `search_agents` candidate count |
| `card_cache_ttl` | `CARD_CACHE_TTL` | `10m` | Card cache TTL before async refresh |
| `stale_fail_threshold` | — | `3` | Consecutive refresh failures → `agent_stale` |
| `max_block_time` | `MAX_BLOCK_TIME` | `30s` | Max resource read hold |
| `poll_interval` | `POLL_INTERVAL` | `2s` | `tasks/get` interval while holding a resource read |
| `idle_timeout` | `IDLE_TIMEOUT` | `30m` | Task idle GC threshold |
| `max_task_lifetime` | `MAX_TASK_LIFETIME` | `3h` | Max task lifetime |
| `terminal_retention` | `TERMINAL_RETENTION` | `10m` | How long a terminal task stays readable before GC |
| `tombstone_ttl` | `TOMBSTONE_TTL` | `24h` | How long a deleted agent's tombstone is kept |
| `search_min_score` | `SEARCH_MIN_SCORE` | `0` (disabled) | Minimum choice probability for `search_agents` |
| `registry_addr` | `REGISTRY_ADDR` | `:8081` | Registration API listen |
| `mcp_addr` | `MCP_ADDR` | `:8082` | MCP streamable HTTP listen |
| `push_addr` | `PUSH_ADDR` | `:8091` | A2A push callback listener (separate port) |
| `callback_base_url` | `CALLBACK_BASE_URL` | — | Base URL A2A servers push to; enables push (URL = base + `/push/{task_id}`) |

Duration fields use Go duration strings in the config file (`"10m"`, `"30s"`, `"3h"`).

---

## Security & deployment

- **Trust boundary required**: the registration API (`registry_addr`, including `DELETE /agents/{id}`)
  and the push callback listener (`push_addr`) have **no built-in authentication**. Deploy the
  registry behind a trust boundary (MCP Gateway, reverse proxy with auth, or private network only).
  Never expose these ports directly to untrusted networks.
- **Push callback listener**: push notifications arrive on a dedicated listener (`push_addr`, default
  `:8091`) so the internal registration API is not exposed on a publicly reachable port. Each task
  registers its push config with a per-task random token (`push_token`) as A2A `authentication`
  credentials; the listener requires `Authorization: Bearer <push_token>` and rejects mismatches with
  HTTP 401. A push is the primary wake-up channel; polling `tasks/get` stays the authoritative data source.
- **Task ids are capability tokens**: any client holding a task id may read/input/cancel it (no
  owner binding, by design — see PRD §7.2).
- **Graceful shutdown**: the shutdown window (5s) is shorter than `max_block_time` (30s); in-flight
  resource reads are canceled with `request_canceled` on shutdown. This is intentional.
- See PRD §13 for the SDK responsibility boundary and documented implementation tradeoffs.

---

## Development

```bash
go build ./...     # build
go test ./...      # test (httptest mocks, deterministic)
gofmt -w .         # format
go vet ./...       # static checks
```

For coding-agent conventions (responsibility boundaries that must not be crossed, core invariants, PRD
section mapping) see [AGENTS.md](AGENTS.md).

---

## Run

```bash
# MCP (streamable HTTP) + registration API
go run ./cmd/registry

# Custom listen addresses
MCP_ADDR=:8082 REGISTRY_ADDR=:8081 go run ./cmd/registry

# Specify a config file
go run ./cmd/registry --config /path/to/config.json

# Windows: test service startup example
run_test_service.bat
```

---

## References

- A2A protocol: <https://a2a-protocol.org/latest/> ; a2a-go: <https://github.com/a2aproject/a2a-go>
- MCP: <https://modelcontextprotocol.io/> ; go-sdk: <https://github.com/modelcontextprotocol/go-sdk>
- Decision models in llama.cpp: <https://huggingface.co/blog/ggml-org/decision-models-in-llamacpp>
- sysone: <https://github.com/tsai-danny/sysone>
- Spec: [PRD.md](PRD.md) | Conventions: [AGENTS.md](AGENTS.md)