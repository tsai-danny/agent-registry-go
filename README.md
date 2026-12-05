# Agent Registry (Go)

A2A agent 的註冊、發現與任務編排中樞，對 LLM 以 MCP 暴露 tools/resource。
規格見 [PRD.md](PRD.md)；開發慣例見 [AGENTS.md](AGENTS.md)。

## 元件

- **MCP server**：`search_agents`、`invoke_agent`、`input_prompt`、`cancel_task` 四個 tool，
  以及 resource template `agent://{task_id}`（`application/json`）。
- **Registration REST API**：`POST/GET/PUT/DELETE /agents`。
- **Background GC**：idle-timeout / max-lifetime 資源回收。

## Build / Test

```bash
go build ./...
go test ./...
gofmt -w .
go vet ./...
```

## Run

```bash
# MCP over stdio (預設) + 註冊 API
REGISTRY_ADDR=:8081 go run ./cmd/registry

# MCP over streamable HTTP
MCP_TRANSPORT=http MCP_ADDR=:8082 REGISTRY_ADDR=:8081 go run ./cmd/registry
```

## 設定

| Env | 預設 | 說明 |
|-----|------|------|
| `SYSTEMONE_URL` | `http://localhost:8080/v1/systemone` | decision model 端點 |
| `SYSTEMONE_API_KEY` | — | bearer token（不落日誌） |
| `CARD_CACHE_TTL` | `10m` | card cache 逾時觸發 async refresh |
| `SEARCH_TOP_K` | `3` | search_agents 候選數 |
| `MAX_BLOCK_TIME` | `30s` | resource read hold 最長時間 |
| `IDLE_TIMEOUT` | `30m` | task 無活動 GC 門檻 |
| `MAX_TASK_LIFETIME` | `3h` | task 最長生命期 |
| `REGISTRY_ADDR` | `:8081` | 註冊 API listen |
| `MCP_TRANSPORT` | `stdio` | `stdio` 或 `http` |
| `MCP_ADDR` | `:8082` | MCP http listen |

## 測試

測試以 `net/http/httptest` mock sysone 後端，並以注入的 A2A client factory 保持
deterministic（不依賴真實 A2A endpoint）。