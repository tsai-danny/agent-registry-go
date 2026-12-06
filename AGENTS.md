# AGENTS.md — Agent Registry

本文件提供給 AI coding agents 的專案指引，依 [PRD.md](PRD.md)（v1.0，定稿）撰寫。任何實作變更若偏離本文件或 PRD，必須先更新 PRD 並说明理由，避免開發跑偏。

---

## 專案概要

以 Golang 開發 **Agent Registry**：A2A agent 的註冊、發現與任務編排中樞。對 LLM 以 MCP 暴露 tools/resource，讓 LLM 動態發現 agent、提交任務、輪詢任務狀態。

- 單一 Golang module。
- 對外介面：MCP（tools + resource）、註冊 API（REST/gRPC）。
- 對內依賴：A2A client（連 agent endpoint）、sysone client（連本地 decision model）。

---

## Setup / Build / Test 指令

> 專案已落地，套件結構：`cmd/registry`（entrypoint）、`internal/{config,domain,store,service,sysone,a2a,mcpserver,registryapi,gc}`。

```bash
# 下載依賴
go mod download

# 建置
go build ./...

# 執行測試
go test ./...

# 單一套件測試 / 指定測試
go test ./internal/registryapi/... -run TestName -v

# 格式與靜態檢查
gofmt -w .
go vet ./...
```

---

## 架構與責任邊界（不可任意跨越）

```mermaid
flowchart LR
  LLM[LLM / Agent Runtime] -->|MCP| GW[LLM Gateway]
  GW --> REG[Agent Registry]
  REG -->|sysone API| DM[Local Decision Model]
  REG -->|A2A client| EP[Agent Gateway Endpoint]
```

- **Registry 不重做 NLP**：只把 decision model 的 choice 結果轉成 `agent id + description`。
- **Registry 不攔截/不改寫 A2A state 或 error**：如實轉發（見 PRD §6）。
- **Local Decision Model 不對外暴露**、非跨信任邊界。
- 責任切分表見 PRD §2.1。

---

## 核心不變量（實作時必須遵守）

1. **單點、記憶體**：task state、subscription、`bound_endpoint` 放 in-memory map；不引入 Redis/DB/pub/sub（HA 為未來 evolution，見 PRD §11）。
2. **Card cache 不持久化**：純 in-memory，重啟後空 cache 重建（PRD §3.5）。
3. **RR 僅在建立 task 那一刻**：task 建立後綁定 `bound_endpoint`，後續 read/input/cancel 一律路由回同一 endpoint（PRD §3.3）。
4. **Task id 為 capability token**：與 MCP session 無綁定、無 owner 驗證；任何 client 持有即可操作。id 必須不可枚舉（UUIDv7 / ULID / 加密隨機），禁止流水號（PRD §7.2）。
5. **如實回傳錯誤**：`invoke_agent` 等失敗直接原樣轉發 A2A/transport error，registry 不多事（不自動切 endpoint、不重試、不硬湊 choice）（PRD §4.3）。
6. **`auth-required` 視為錯誤**：呼叫端只跑 agent-in-loop，不跑 human-in-loop；不實作 `provide_auth`（PRD §6.2）。
7. **不疊加額外 task state**：直接用 A2A state + `error_code`，不新增 `registry_task_state`（PRD §8.2）。
8. **MCP resource read 為同步 hold**：registry 不 fork goroutine 處理單一 read；hold 最長 `max_block_time`（default 30s）回 snapshot（PRD §5.2–5.3）。

---

## MCP 介面契約

### Tools

- `search_agents`：自然語言 → sysone choice → top-k（default 3）有序候選；不暴露 confidence；無合適候選回 `no_good_match`（PRD §4.1）。
- `invoke_agent`：agent id + prompt → 建立 A2A task → 回傳 resource template（PRD §4.3）。
- `input_prompt`：task 為 `input-required` 時轉送指示，路由回 `bound_endpoint`（PRD §4.4）。
- `cancel_task`：主動取消；desc 必須明寫「須主動呼叫、由 LLM 自行判斷時機」；對 terminal task 回 `already_terminal`（冪等）（PRD §4.5）。

### Resource

- URI `agent://{task_id}`，MIME `application/json`，schema `{state, artifacts[], messages[], updated_at}`（PRD §5.5）。
- `submitted`/`working` → hold；其餘 state → 立刻回傳（PRD §5.1）。

### 錯誤 envelope

- 統一 `{state, message, artifacts, error?}`；錯誤帶 `error_code` + `retryable`，代碼表見 PRD §6.3。

---

## sysone / A2A 依賴

- **sysone**：`POST /v1/systemone`（TypeSafe/Jev-compatible），client timeout default 30s，**不自動 retry**；503→`decision_unavailable`+retryable，400/501→retryable=false。用法見 PRD §4.2。
- **A2A**：client 連 agent endpoint；RR 在建立 task 時選 endpoint；push notification 為狀態變更的主要偵測通道，polling `tasks/get` 為補償通道與資料權威來源（PRD §5.2、§5.4）。

---

## 設定值（不得任意更動預設）

| 設定 | 預設 | 出處 |
|------|------|------|
| `card_cache_ttl` | 10 分鐘 | PRD §3.4 |
| `search_top_k` | 3 | PRD §4.1 |
| `sysone_timeout` | 30 秒 | PRD §4.2 |
| `max_task_lifetime` | 3 小時 | PRD §4.6 |
| `idle_timeout` | 30 分鐘 | PRD §4.6 |
| `max_block_time` | 30 秒 | PRD §5.3 |
| `terminal_retention` | 10 分鐘 | PRD §4.6（terminal task 回收保留窗） |
| `tombstone_ttl` | 24 小時 | PRD §3.3（tombstone 保留時間） |
| `poll_interval` | 2 秒 | PRD §5.2（hold 期間 poll 間距） |
| `search_min_score` | 0（停用） | PRD §4.1（choice 機率門檻） |
| `push_addr` | `:8091` | PRD §5.4（push callback listener） |

---

## 資料模型（摘要）

- **Agent**：`id`、`endpoints[]`、`card`、`last_refreshed_at`、`stale`、`refresh_fail_count`、`deleted_at?`（tombstone）。
- **Task**：`id`、`agent_id`、`bound_endpoint`、`state`、`artifacts[]`、`messages[]`、`last_activity_at`、`created_at`、`push_config?`、`creator_hint?`。
- **Subscription**：`task_id`、`callback_url?`、`last_seen_state`、`last_seen_updated_at`。
- 完整欄位定義見 PRD §9。

---

## 安全

- Task id 不可枚舉；API key 不落日誌；建議端點 TLS；stateless、無 owner 綁定為刻意取捨（PRD §10）。

---

## 開發慣例

- 依 `gofmt` / `go vet` 保持乾淨；錯誤訊息應含可執行修正提示（agent 友善）。
- 新增/修改行為必須對應 PRD 章節；若 PRD 未涵蓋，先補 PRD 再改碼。
- 測試以 `net/http/httptest` mock A2A endpoint 與 sysone 後端，保持 deterministic。
- 不要引入 PRD 未列出的外部儲存（Redis/DB）或 pub/sub。