# Agent Registry (Go)

A2A agent 的**註冊、發現與任務編排中樞**。對 LLM 以 MCP 暴露 tools / resource，
讓 LLM 能動態發現 A2A agent、提交任務、輪詢任務狀態，再以 function calling 編排多個 A2A agent 協作。

> 本專案所稱的「agent」**特指實作 A2A protocol、有 agent-card、可透過 A2A client 連線的远端 A2A agent**；
> 呼叫端 LLM / Agent Runtime（跑 MCP client 者）與 Agent Registry 本身都**不**算在這個「agent」範疇內。

> 這是給**人**讀的專案說明。給 coding agent 的開發慣例見 [AGENTS.md](AGENTS.md)；
> 完整規格見 [PRD.md](PRD.md)（v1.0，定稿）。

---

## 目錄

- [這是什麼 / 解決什麼問題](#這是什麼--解決什麼問題)
- [架構](#架構)
- [MCP 介面](#mcp-介面)
- [註冊 REST API](#註冊-rest-api)
- [核心行為](#核心行為)
- [錯誤契約](#錯誤契約)
- [資料模型](#資料模型)
- [設定](#設定)
- [Build / Test / Run](#build--test--run)
- [安全與取捨](#安全與取捨)
- [參考](#參考)

---

## 這是什麼 / 解決什麼問題

LLM 要使用外部能力時，需要「先知道有哪些 agent、哪個 agent 適合、把任務交給誰、任務何時完成」。
Agent Registry 把這整段流程封裝成 MCP 介面：

- **發現**：LLM 用自然語言描述需求 → registry 以本地 decision model 找出合適的 agent（`search_agents`）。
- **編排**：LLM 呼叫 agent 建立任務、取得 task id（`invoke_agent`）。
- **追蹤**：LLM 輪詢 `agent://{task_id}` resource 直到 terminal state。
- **補充/中止**：任務卡在 `input-required` 時補上指示（`input_prompt`），或主動中止（`cancel_task`）。

Registry **不重做 NLP**（只把 decision model 的 choice 結果轉成 `agent id + description`），
**不攔截/不改寫 A2A state 或 error**（如實轉發，讓呼叫端 LLM 自行判斷後續）。

---

## 架構

```mermaid
flowchart LR
  LLM[LLM / Agent Runtime] -->|MCP| GW[LLM Gateway]
  GW --> REG[Agent Registry]
  REG -->|sysone API| DM[Local Decision Model]
  REG -->|A2A client| EP[Agent Gateway Endpoint]
```

| 元件 | 責任 | 不負責 |
|------|------|--------|
| **LLM Gateway** | 認證、路由；decision model 掛於其後 | — |
| **Agent Registry**（本系統） | agent 註冊、card cache、task 編排、MCP tools/resource | 重做 NLP；改寫 A2A state/error |
| **Local Decision Model** | 本地 choice-type model，對 choice 問題打分 | 不對外暴露、非跨信任邊界 |
| **Agent Gateway Endpoint** | A2A agent 實際所在 | — |

### 套件結構

```
cmd/registry/        entrypoint（MCP stdio/http + 註冊 API + GC）
internal/config/    設定（config 檔 < env 優先序）
internal/domain/    資料模型 + 錯誤碼
internal/store/     單點 in-memory（RR、tombstone、card cache、task、subscription）
internal/service/   編排核心（search/invoke/input/cancel + resource hold）
internal/sysone/    decision model client
internal/a2a/       A2A client wrapper
internal/mcpserver/ MCP tools + resource
internal/registryapi/ 註冊 REST API
internal/gc/        idle/lifetime 背景回收
```

---

## MCP 介面

### Tools

| Tool | 用途 | 重點 |
|------|------|------|
| `search_agents` | 自然語言 → 排序候選 agent | 回 top-k（預設 3）有序候選；不暴露 confidence；無合適者回 `no_good_match` |
| `invoke_agent` | agent id + prompt → 建立 A2A task | 回傳 `agent://{task_id}` resource；失敗如實回傳錯誤，不自動切 endpoint / 重試 |
| `input_prompt` | task 為 `input-required` 時補指示 | 路由回建立時綁定的 endpoint；不驗證 owner |
| `cancel_task` | 主動中止任務 | **須由 LLM 自行判斷時機主動呼叫**；對 terminal task 冪等回 `already_terminal` |

### Resource

- URI：`agent://{task_id}`，MIME `application/json`
- Schema：`{state, artifacts[], messages[], updated_at}`
- `submitted` / `working` → **hold 等待變更**（最長 `max_block_time`，預設 30s）後回 snapshot；
  其餘 state（`input-required` / `completed` / `canceled` / `rejected` / `failed` / `auth-required`）→ 立刻回傳。
- terminal state 表示 task 已完成（或被終止）。

### 錯誤 envelope

統一外殼 `{state, message, artifacts, error?}`；錯誤帶 `error_code` + `retryable`。

---

## 註冊 REST API

| Method | Path | 說明 |
|--------|------|------|
| `POST` | `/agents` | 註冊（body：`{"id","endpoints"}`）→ 201；衝突回 409 `already_exists` |
| `GET` | `/agents` | 列出 active agents |
| `GET` | `/agents/{id}` | 取得單一 agent |
| `PUT`/`PATCH` | `/agents/{id}` | 更新 endpoint 列表並刷新 card |
| `DELETE` | `/agents/{id}` | tombstone 刪除（保留 id 拒 reuse） |

- Agent id：手動輸入、case-sensitive、charset `[A-Za-z0-9._-]`（不可含空白、`/?#%+`）。
- 衝突回 `already_exists`（不覆寫、不版本化），tombstone 後拒 reuse。

---

## 核心行為

- **單點、記憶體**：task state、subscription、`bound_endpoint` 放 in-memory map；重啟即 session 結束。
- **Card cache 不持久化**：純 in-memory，重啟後空 cache 重建；lazy-only（被查詢才更新），
  per-ID single-flight，stale-while-revalidate。
- **RR 僅在建立 task 那一刻**：建立後綁定 `bound_endpoint`，後續 read/input/cancel 一律路由回同一 endpoint。
- **Task id 為 capability token**：與 MCP session 無綁定、無 owner 驗證；id 不可枚舉（UUIDv7）。
- **如實回傳錯誤**：invoke 等失敗原樣轉發 A2A/transport error，不自動切 endpoint、不重試、不硬湊 choice。
- **`auth-required` 視為錯誤**：呼叫端只跑 agent-in-loop，不實作 `provide_auth`。
- **不疊加額外 task state**：直接用 A2A state + `error_code`。
- **Resource read 為同步 hold**：registry 不 fork goroutine；hold 最長 `max_block_time` 回 snapshot。
- **Push notification**：可註冊 callback 加速喚醒 hold，但 source of truth 仍為 polling `tasks/get`。
- **Idle-timeout GC**：`last_activity_at` 逾 `idle_timeout`（預設 30m）或 `max_task_lifetime`（預設 3h）→ best-effort cancel 並移除；後續 read 回 `task_not_found`。

---

## 錯誤契約

| error_code | 意義 | retryable |
|------------|------|-----------|
| `endpoint_unavailable` | endpoint 無法連線 / 建立 task 失敗 | ✓ |
| `endpoint_gone` | bound endpoint 已被移除 | ✗ |
| `agent_stale` | card 刷新連續失敗達門檻 | ✓（刷新後） |
| `task_not_found` | task 不存在（重啟 / GC 後） | ✗ |
| `already_terminal` | 對 terminal task 操作（冪等） | ✗ |
| `decision_unavailable` | decision model 503 / 載入中 / 契約錯誤 | 503→✓；400/501→✗ |
| `no_good_match` | choice 無合適候選 | ✓（換 prompt） |
| `already_exists` | 註冊 ID 衝突 | ✗ |

---

## 資料模型

- **Agent**：`id`、`endpoints[]`、`card`、`last_refreshed_at`、`stale`、`refresh_fail_count`、`deleted_at?`（tombstone）。
- **Task**：`id`、`agent_id`、`bound_endpoint`、`state`、`artifacts[]`、`messages[]`、`last_activity_at`、`created_at`、`push_config?`、`creator_hint?`。
- **Subscription**：`task_id`、`callback_url?`、`last_seen_state`、`last_seen_updated_at`。

完整欄位定義見 PRD §9。

---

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

---

## Build / Test / Run

```bash
# 建置 / 測試 / 靜態檢查
go build ./...
go test ./...
gofmt -w .
go vet ./...

# MCP over stdio (預設) + 註冊 API
go run ./cmd/registry

# MCP over streamable HTTP
MCP_TRANSPORT=http MCP_ADDR=:8082 go run ./cmd/registry

# 指定 config 檔 (預設讀同目錄 config.json)
go run ./cmd/registry --config /path/to/config.json

# Windows 測試服務啟動範例
run_test_service.bat
```

測試以 `net/http/httptest` mock sysone 後端，並以注入的 A2A client factory 保持
deterministic（不依賴真實 A2A endpoint）。

---

## 安全與取捨

- **Task id 熵**：不可枚舉（UUIDv7），禁止流水號。
- **Stateless 取捨**：task id 即能力，無 owner 綁定；任何 client 持有即可操作（刻意取捨）。
- **Auth 處理**：`auth-required` 視為錯誤如實回傳，registry 不介入。
- **API key**：sysone API key 不落日誌。
- **Transport**：A2A / sysone 端點建議 TLS；registry 不存明文憑證。

---

## 參考

- A2A protocol: <https://a2a-protocol.org/latest/> ; a2a-go: <https://github.com/a2aproject/a2a-go>
- MCP: <https://modelcontextprotocol.io/> ; go-sdk: <https://github.com/modelcontextprotocol/go-sdk>
- Decision models in llama.cpp: <https://huggingface.co/blog/ggml-org/decision-models-in-llamacpp>
- sysone: <https://github.com/tsai-danny/sysone>