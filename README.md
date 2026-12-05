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
go run ./cmd/registry

# MCP over streamable HTTP
MCP_TRANSPORT=http MCP_ADDR=:8082 go run ./cmd/registry

# 指定 config 檔 (預設讀同目錄 config.json)
go run ./cmd/registry --config /path/to/config.json
```

## 設定

優先序（低 → 高）：**struct 預設 < config 檔 < 環境變數**。

- 程式啟動時預設讀取 **同目錄下的 `config.json`**（不存在則忽略，用預設）。
- 可用 `--config <path>` 指定檔案位置與檔名。
- 環境變數永遠優先，secret（如 `SYSTEMONE_API_KEY`）不必進檔案。
- 範例檔見 [config_example.json](config_example.json)；local decision model 的 `sysone_api_key` 可為空。

| config key | Env | 預設 | 說明 |
|------------|-----|------|------|
| `sysone_base_url` | `SYSTEMONE_URL` | `http://localhost:8080/v1/systemone` | decision model 端點 |
| `sysone_api_key` | `SYSTEMONE_API_KEY` | 空 | bearer token（不落日誌；local model 可空） |
| `sysone_model` | `SYSTEMONE_MODEL` | — | router 模式才用 |
| `card_cache_ttl` | `CARD_CACHE_TTL` | `10m` | card cache 逾時觸發 async refresh |
| `search_top_k` | `SEARCH_TOP_K` | `3` | search_agents 候選數 |
| `sysone_timeout` | `SYSONE_TIMEOUT` | `30s` | sysone client timeout |
| `max_block_time` | `MAX_BLOCK_TIME` | `30s` | resource read hold 最長時間 |
| `idle_timeout` | `IDLE_TIMEOUT` | `30m` | task 無活動 GC 門檻 |
| `max_task_lifetime` | `MAX_TASK_LIFETIME` | `3h` | task 最長生命期 |
| `stale_fail_threshold` | — | `3` | card refresh 連續失敗達門檻 → agent_stale |
| `registry_addr` | `REGISTRY_ADDR` | `:8081` | 註冊 API listen |
| `mcp_transport` | `MCP_TRANSPORT` | `stdio` | `stdio` 或 `http` |
| `mcp_addr` | `MCP_ADDR` | `:8082` | MCP http listen |

duration 欄位（如 `card_cache_ttl`）在 config 檔用 Go duration 字串（`"10m"`、`"30s"`、`"3h"`）。

## 測試

測試以 `net/http/httptest` mock sysone 後端，並以注入的 A2A client factory 保持
deterministic（不依賴真實 A2A endpoint）。