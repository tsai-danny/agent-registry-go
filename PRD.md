# Agent Registry — 產品需求文件 (PRD)

> 版本：v1.0（正式版）
> 狀態：定稿
> 本文件由 `PRD_draft2.md` 的定稿決策整理而成，作為實作的正式依據。

---

## 1. 概述

以 Golang 開發一個 **Agent Registry** 系統，作為 A2A agent 的註冊、發現與任務編排中樞。系統以 MCP (Model Context Protocol) 對 LLM 暴露工具與 resource，讓 LLM 能動態發現 agent、提交任務、輪詢任務狀態。

### 1.1 設計思路

- 透過 MCP 讓 LLM 動態發現 agent：用本地 decision model（choice type）以自然語言匹配合用的 agent。
- 讓 LLM 的 function calling 能力動態編排任務：呼叫 agent 提交 prompt，取得 task id。
- MCP resource（表示 A2A task state）讓 LLM 主動輪詢 task state 直到 terminal state。

### 1.2 參考

- A2A protocol: https://a2a-protocol.org/latest/ ; a2a-go: https://github.com/a2aproject/a2a-go
- MCP: https://modelcontextprotocol.io/ ; go-sdk: https://github.com/modelcontextprotocol/go-sdk
- ACP: https://agentclientprotocol.com/ ; acp-go-sdk: https://github.com/coder/acp-go-sdk
- Decision models in llama.cpp: https://huggingface.co/blog/ggml-org/decision-models-in-llamacpp
- sysone: https://github.com/tsai-danny/sysone

---

## 2. 系統架構與責任邊界

```mermaid
flowchart LR
  RU[Request User] -->|身分委派 on-behalf-of| A[Agent Runtime]
  A -->|completions| LLMGW[LLM Gateway]
  LLMGW -->|provider 路由| LLM[LLM Provider]
  A -->|MCP client| MCPGW[MCP Gateway]
  MCPGW -->|RBAC: agent × request user| REG[Agent Registry]
  REG -->|sysone API| DM[Local Decision Model]
  REG -->|A2A client| EP[A2A Agent Endpoint]
```

> Agent Runtime 同時是 **LLM Gateway**（推論平面，決定走哪個 LLM provider）與
> **MCP Gateway**（工具平面，認證與 RBAC）的 client。Agent Registry 是掛在
> MCP Gateway 後端的 MCP server；request user 為被 agent 代表（on-behalf-of）的
> 身分主體，RBAC 依 `agent 身分 × request user` 判定。

### 2.1 責任切分

| 元件 | 責任 | 不負責 |
|------|------|--------|
| **LLM Gateway** | 推論平面：認證、路由到 LLM provider | 工具發現/編排 |
| **MCP Gateway** | 工具平面：認證、RBAC（agent × request user）、把工具請求路由到後端 MCP server | 重做 NLP；改寫 A2A state/error |
| **Agent Registry**（本系統） | agent 註冊、card cache、task 編排、MCP tools/resource；直接呼叫 decision model | 重做 NLP；改寫 A2A state/error |
| **Local Decision Model** | 本地 choice-type model，對 choice 問題打分 | 不對外暴露、非跨信任邊界 |
| **Agent Gateway Endpoint** | A2A agent 實際所在；agent id 對應的 endpoint 通常在此 | — |

- Registry 只把 decision model 的 choice 結果轉成 `agent id + description`，不自行做自然語言理解。
- decision model 由 **Registry 直接呼叫**（見 §4.2），非掛於 Gateway 之後。

---

## 3. Agent 註冊與 Card Cache

### 3.1 註冊

- 以 **註冊 API（REST/gRPC）** 提供 A2A agent endpoint（agent-card）註冊。SPA 若需要為獨立前端層，非本系統範圍。
- 註冊時設定 **agent id**（手動輸入）、存儲其 endpoint(s)，並 cache agent-card 資訊（保留最後刷新時間 `last_refreshed_at`）。

### 3.2 Agent ID 規則

- 手動輸入，**不可含空格**，**case-sensitive**（`Agent-1` ≠ `agent-1`）。
- Charset 限制為 URL-safe unreserved：`[A-Za-z0-9._-]`；註冊時拒絕 `/ ? # % +` 與空白。
- ID 通常內嵌於 endpoint URL；註冊時驗證 endpoint URL 與 ID 的一致性（`contains` 不一致為 warning 級，不阻擋）。
- 衝突時直接回報 `already_exists`（不覆寫、不版本化），並帶既有 agent 的 endpoint 數與 `last_refreshed_at`，以及 case-insensitive 近似 ID 供提示。
- `delete` 採 tombstone：保留 ID 一段時間拒絕 reuse（因 ID 嵌入 URL，reuse 會讓舊 URL 指向新 agent）。

### 3.3 Endpoint 模型

- ID 對應的 endpoint 通常只有**單一**，或**多 endpoint round-robin**（同質、可互換）。
- **RR 僅作用於 invoke/建立 task 那一刻**；task 建立後 endpoint 已綁定（`bound_endpoint`），後續 read / input_prompt / cancel 都路由回同一 endpoint。
- 單 endpoint 為單點，建立 task 失敗回 `endpoint_unavailable` + `retryable`。
- `update_agent` 刷新 card 並覆寫 endpoint 列表；既有 task 仍尊重原 `bound_endpoint`，新 task 才用新 endpoint。
- endpoint 被移除時，對仍 bound 的 task 回 `endpoint_gone`（或保留舊 endpoint 直到該 task terminal）。

### 3.4 Card Cache TTL

- Cache 供 decision choice（`search_agents`）使用。
- 每次被查詢時若 cache 超時（configable，**default 10 分鐘**）→ **fork async task 更新**（stale-while-revalidate），查詢本身不阻塞。
- 採 **lazy-only**（被查詢才更新），不跑背景 cron；`invoke_agent` 前走同一 `ensureFreshCard(id)`。
- per-ID single-flight，避免 thundering herd。
- choice 結果附 `card_age`；超過 2×TTL 的候選降權或排除。
- refresh 失敗記 `stale=true` + `refresh_fail_count`，達門檻 → 從候選移除並回 `agent_stale`。

### 3.5 Card Cache 持久化

- Card cache **不需 disk 持久化**，純 in-memory。
- 單點重啟後 card cache 全空；首次查詢/呼叫視為 miss，觸發同步或 async refresh 重建。
- 理由：card 為可重建的衍生資料；task 才是不可重建的狀態（task 本就不持久，見 §7.1）。

---

## 4. MCP Tools

### 4.1 `search_agents`

- 輸入自然語言 prompt，透過 sysone API 調用本地 decision model（choice type）找尋合用的 agent。
- choice 設定：`Instructions: Which agent should handle this?`；`Options: [{key: agent id, Description: agent card 的 desc 與 skills}, ...]`。
- 回傳 **top-k candidates**（configable，**default 3**），**有序列表（index 0 最佳）**，可選帶 `card_age`；**不暴露 confidence**。
- 候選數 < k 或低於內部門檻 → 回 `no_good_match` / 空 candidates，不硬湊 k 個。
- decision model 過載/不可用 → 回 `decision_unavailable` + `retryable`。
- 由呼叫端 LLM 自行判斷回傳的 agent id 與 desc 是否合用。
- 提供 mock sysone fixture 供 deterministic 測試。

### 4.2 sysone API Contract

參考 https://github.com/tsai-danny/sysone （Go client module，`POST /v1/systemone`，TypeSafe/Jev-compatible）。

- **Endpoint**：`POST {BaseURL}`，`BaseURL` default `http://localhost:8080/v1/systemone`（bare host 自動補 `/v1/systemone`）；env fallback `SYSTEMONE_URL` / `SYSTEMONE_API_KEY` / `SYSTEMONE_MODEL`。
- **Auth**：`Authorization: Bearer <key>`（server 設 `--api-key` 時）。
- **Request**：
  ```json
  {
    "model": "router 模式才用",
    "state": "字串 | 物件 | 陣列（chat messages）",
    "images": ["data:image/png;base64,..."],
    "questions": { "qid": { "type": "choice|score|noul", "instructions": "...", "criteria": "..." } }
  }
  ```
  - `state` 必填非空。
  - `questions` 必填非空；`search_agents` 只用 `choice` 型：`criteria` 為 `{optionKey: description}`，空物件 → 400。
- **Response (200)**：`answers.<qid>` = `{type, choice, probabilities{sum=1}, confidence}`；`usage` = `{input_tokens, output_tokens: 0}`。
- **Errors**：OAI 格式 `{"error":{code,message,type}}`；400 invalid_request / 501 not_supported / 503 載入中（`IsLoading()`）。
- **Probes**：`GET /health`、`GET /v1/models`、`GET /props`。
- **Timeout / retry / degrade**：
  - client timeout default **30s**（`sysone.DefaultTimeout`）。
  - **不自動 retry**（契約為同步單次 forward，deterministic）；失敗即回 `decision_unavailable` + `retryable=true`，由呼叫端 LLM 決定重試。
  - 503（載入中）→ `decision_unavailable` + `retryable=true`；400/501 → `decision_unavailable` + `retryable=false`（契約錯誤，重試無效）。
- **Registry 用法**：`client.Decide().WithTextState(prompt).AddChoice(sysone.ChoiceQ{ID, Instructions, Options: []Option{{Key: agentID, Description: card desc + skills}}}).Execute(ctx)`；`ans.Choice(id)` 取勝出 key，`ans.Answers[id].Probabilities` 排序得 top-k（不對外暴露 confidence）。

### 4.3 `invoke_agent`

- 輸入 agent id 與 prompt（要執行的 task）。
- 建立 A2A client 連線該 id 指向的 endpoint（RR 在此刻選 endpoint），提交任務生成 task。
- 回傳 MCP resource template（base on task id）。
- 失敗時**直接如實回傳錯誤**（原樣轉發 A2A / transport error），registry **不多事**：不自動切 endpoint、不自動重試、不硬湊替代 choice。
- 錯誤 envelope 帶 `error_code`（如 `endpoint_unavailable`）+ `retryable`，由呼叫端 LLM 自行判斷後續（可再呼叫 `search_agents` 換 choice）。
- task record 存 `bound_endpoint`，RR 不再參與後續路由。

### 4.4 `input_prompt`

- desc 標註：當 task state 為 `input-required` 時，按其 message 提供（傳入）指示與 task id，轉送給對應 A2A task 回覆其 input-required。
- 路由回 `bound_endpoint`。
- task id 與 MCP session 無綁定（stateless），**不驗證 owner**；**接受任意 client 可操作任意 task**（見 §7.2）。

### 4.5 `cancel_task`

- 輸入 task id，對應 task 調用 cancel。
- **desc 必須明寫：要終止任務時「須主動」調用 cancel，由 LLM 自行判斷時機。**
- desc 明列觸發時機：任務不再需要、agent 回 input-required 但決定放棄、endpoint 錯誤無法恢復。
- 對已 terminal 的 task 回 `already_terminal`（冪等），而非錯誤。
- Registry 不自動 terminate；termination 完全交給 LLM 的 function calling 判斷。
- 路由回 `bound_endpoint`。

### 4.6 Idle-timeout GC

- **實作 idle-timeout GC**：每個 task 有 `last_activity_at`（建立、每次 read / input_prompt / cancel 路由時更新）。
- 單一 task **最長生命期 3 小時**（configable `max_task_lifetime`，default 3h）；超過即強制終止（best-effort A2A cancel）並標 `expired`。
- **idle-timeout**（configable `idle_timeout`，default 30 分鐘）：無活動超過門檻 → 同上 GC。
- GC 為背景資源回收，非主動 cancel；正常流程仍由 LLM 自行 `cancel_task`。
- 被 GC 的 task，後續 read 回 `task_not_found`。

---

## 5. MCP Resource（A2A Task）

### 5.1 定義

- 對應 A2A task；每次 read 時：
  - state 為 `submitted` / `working` → **hold 等待 state 變更（被 notify）後 unlock 回傳**。
  - state 為 `input-required` / `completed` / `canceled` / `rejected` / `failed` / `auth-required` → **立刻回傳**。
- 回傳 `(state, artifacts, message)`。
- resource desc 註明：terminal state 表示 task 已完成（或被終止）。

### 5.2 執行模型

- Agent runtime read MCP resource 時為同步等待；**registry 不 fork thread/goroutine**。
- 每個 read 為一個 in-flight request，由 runtime 的單一等待驅動。
- **bounded wait**：hold 最長 30 秒（見 §5.3）後回 still-working snapshot，讓 runtime 決定再 read（避免單一請求無限 hold）。
- **notify 來源**：以 polling `tasks/get` 為 source of truth，A2A push 當加速 hint（NAT/反代下 push 脆弱）。
- hold 迴圈比對 `last_seen state + updated_at`，未變續等（防 spurious wake）。
- hold 必 listen `request.Context().Done()`，client 斷線時取消 hold。

### 5.3 Max Block 時間

- hold 最長 **max block 時間 = 30 秒**（configable `max_block_time`，default 30s）；超過回 still-working snapshot，讓 runtime 決定再 read。

### 5.4 Push Notification Callback

- **實作 push notification callback**：task 建立時可註冊 callback URL；A2A push（`tasks/pushNotificationConfig`）設定為加速 hint。
- **source of truth 仍為 polling `tasks/get`**；push 只用來即時喚醒 hold（notify），NAT/反代下 push 失敗不影響正確性（fallback 到 polling + max block 逾時回 snapshot）。

### 5.5 URI / MIME / Schema

- URI: `agent://{task_id}`；MIME: `application/json`。
- Schema: `{state, artifacts[], messages[], updated_at}`。

---

## 6. 錯誤與 Auth 契約

### 6.1 如實回傳

- `auth-required` 與錯誤都**如實回傳**（原樣轉發 A2A state / error），由呼叫端 LLM 自行判斷編排後續。
- Registry 不攔截、不改寫、不代為處理 auth。
- 回傳外殼 envelope 統一：`{state, message, artifacts, error?}`（內容如實，外殼結構一致）。
- 錯誤帶 `retryable` + `error_code`（見 §6.3）。

### 6.2 `auth-required` 視為錯誤

- 呼叫端為 agent，只跑 **agent-in-loop**（`input-required`），**不跑 human-in-loop**，故 `auth-required` 無法被處理 → **等同錯誤如實回傳**。
- Registry **不提供 `provide_auth` / 重新 auth 的 tool**；`auth-required` 視為 terminal-style 錯誤，由上層/人工另行處理。
- A2A 若於後續版本支援補 auth，再另行評估。

### 6.3 錯誤碼表與 Retry 政策

| error_code | 意義 | retryable |
|------------|------|-----------|
| `endpoint_unavailable` | endpoint 無法連線/建立 task 失敗 | ✓ |
| `endpoint_gone` | bound endpoint 已被移除 | ✗ |
| `agent_stale` | card 刷新連續失敗達門檻 | ✓（刷新後） |
| `task_not_found` | task 不存在（含重啟後/GC 後） | ✗ |
| `already_terminal` | 對 terminal task 操作（冪等） | ✗ |
| `decision_unavailable` | decision model 503/載入中/契约錯誤 | 503→✓；400/501→✗ |
| `no_good_match` | choice 無合適候選 | ✓（換 prompt） |
| `already_exists` | 註冊 ID 衝突 | ✗ |

---

## 7. 一致性、擴展與狀態

### 7.1 單點設計

- **先不考慮 HA，以單點服務設計。**
- Task state、subscription、task→endpoint 綁定（`bound_endpoint`）可放**記憶體**（in-memory map），不需外部化 Redis/DB，不需 pub/sub。
- 單點重啟視為 session 結束；重啟後 in-flight task 的 read 回 `task_not_found`。
- card cache **不持久化**（見 §3.5），重啟後空 cache 重建。
- 未來 HA 的 evolution path：外部化 task store + pub/sub。

### 7.2 Task ID 為 Capability Token

- Task id 與 MCP session **無綁定**；MCP 標準朝 stateless 發展。
- Task id 即能力，持有即可 read / input / cancel。
- **接受「無 owner 綁定」的安全取捨**：任何 client 持有 task id 即可操作該 task。
- 主要防護：task id 須**不可枚舉**（UUIDv7 / ULID / 加密隨機），禁止流水號。
- 可選記 `creator_hint`（不強制驗證）供事後審計/配額。

---

## 8. 狀態機

### 8.1 A2A Task State（如實轉發）

```mermaid
stateDiagram-v2
  [*] --> submitted
  submitted --> working
  working --> input-required
  input-required --> working
  working --> completed
  working --> failed
  working --> canceled
  working --> rejected
  working --> auth-required
  auth-required --> working
  completed --> [*]
  failed --> [*]
  canceled --> [*]
  rejected --> [*]
```

### 8.2 Registry 對 read 的處理

```mermaid
stateDiagram-v2
  [*] --> CheckState
  CheckState --> Hold: submitted / working
  CheckState --> ReturnNow: input-required / completed / canceled / rejected / failed / auth-required
  Hold --> ReturnNow: state changed (notify/poll)
  Hold --> ReturnSnapshot: max wait exceeded
  ReturnNow --> [*]
  ReturnSnapshot --> [*]
```

- Registry **不疊加額外 `registry_task_state`**（如 `dispatching` / `dispatch_failed` / `expired`）；**直接用 A2A state + `error_code`** 表達。

---

## 9. Data Model

### 9.1 Agent

| 欄位 | 型別 | 說明 |
|------|------|------|
| `id` | string | 手動輸入，case-sensitive，`[A-Za-z0-9._-]` |
| `endpoints` | []string | 同質可互換，供 RR |
| `card` | AgentCard | 快取的 A2A agent-card |
| `last_refreshed_at` | time | 最後刷新時間 |
| `stale` | bool | refresh 連續失敗標記 |
| `refresh_fail_count` | int | 連續失敗次數 |
| `deleted_at` | time? | tombstone；非空表示已刪除、拒絕 reuse |

### 9.2 Task

| 欄位 | 型別 | 說明 |
|------|------|------|
| `id` | string | 不可枚舉（UUIDv7 / ULID） |
| `agent_id` | string | 對應 agent |
| `bound_endpoint` | string | 建立 task 時綁定的 endpoint |
| `state` | A2AState | 如實轉發的 A2A state |
| `artifacts` | []Artifact | A2A artifacts |
| `messages` | []Message | 最近訊息 |
| `last_activity_at` | time | GC 用；每次 read/input/cancel 更新 |
| `created_at` | time | GC 用；max 生命期起算 |
| `push_config` | PushConfig? | 可選 push callback URL |
| `creator_hint` | string? | 不驗證，供審計/配額 |

### 9.3 Subscription

| 欄位 | 型別 | 說明 |
|------|------|------|
| `task_id` | string | 對應 task |
| `callback_url` | string? | push callback（可選） |
| `last_seen_state` | A2AState | 防 spurious wake |
| `last_seen_updated_at` | time | 防 spurious wake |

---

## 10. 安全

- **Task id 熵**：不可枚舉（UUIDv7 / ULID / 加密隨機），禁止流水號。
- **Stateless 取捨**：task id 即能力，無 owner 綁定；任何 client 持有即可操作（見 §7.2）。
- **Auth 處理**：`auth-required` 視為錯誤如實回傳，registry 不介入（見 §6.2）。
- **API key**：sysone API key 不落日誌。
- **Transport**：A2A / sysone 端點建議 TLS；registry 不存明文憑證。

---

## 11. 未來 HA Evolution Path

- 外部化 task store（Redis/DB）與 pub/sub，將 in-memory map 替換為共享儲存。
- Task state、subscription、`bound_endpoint` 改為外部化；card cache 可選持久化。
- 於單點設計階段先隔離好儲存介面，降低未來遷移成本。

---

## 12. 配置項目彙總

| 設定 | 預設 | 說明 |
|------|------|------|
| `card_cache_ttl` | 10 分鐘 | card cache 逾時觸發 async refresh |
| `search_top_k` | 3 | `search_agents` 回傳候選數 |
| `sysone_timeout` | 30 秒 | sysone client timeout |
| `max_task_lifetime` | 3 小時 | 單一 task 最長生命期 |
| `idle_timeout` | 30 分鐘 | task 無活動 GC 門檻 |
| `max_block_time` | 30 秒 | resource read hold 最長時間 |