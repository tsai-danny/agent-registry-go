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
- **tombstone 有 TTL**（configable `tombstone_ttl`，default 24 小時）：超過後清除，避免已刪 agent 的 ID 永久佔用；
  TTL 之後 ID reuse 的風險（§3.2）由部署方自行拿捏。清除 tombstone 同時清掉該 agent 的 RR cursor。

### 3.4 Card Cache TTL

- Cache 供 decision choice（`search_agents`）使用。
- 每次被查詢時若 cache 超時（configable，**default 10 分鐘**）→ **fork async task 更新**（stale-while-revalidate），查詢本身不阻塞。
- 採 **lazy-only**（被查詢才更新），不跑背景 cron；`invoke_agent` 前走同一 `ensureFreshCard(id)`。
- per-ID single-flight，避免 thundering herd。
- choice 結果附 `card_age`；超過 2×TTL 的候選降權或排除。
- refresh 失敗記 `stale=true` + `refresh_fail_count`，達門檻 → 從候選移除並回 `agent_stale`。
  `search_agents` 必須把被移除的 agent 以 `stale_agents` 如實列出（不靜默丟棄）；
  `invoke_agent` 對 stale agent 直接回 `agent_stale` + `retryable`，不建立 task。
- **card refresh 依 endpoint 順序逐一嘗試**（endpoints 同質可互換，§3.3）；全部失敗才算一次 refresh 失敗。
  此為 card 取回的容錯，與 §4.3「task 建立不換 endpoint、不重試」無關。
- `update_agent` 覆寫 endpoint 列表後**強制刷新 card**（無視 TTL，同步等待），失敗回
  `endpoint_unavailable` + `retryable`（endpoint 已覆寫，呼叫端可再 `update_agent` 修正）。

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
- **門檻語意**：decision 回傳的機率一律過濾 —— 機率 <= 0 的選項永遠排除（模型未給支持訊號）；
  低於 `search_min_score`（configable，default 0 = 不啟用）的選項同樣排除。
  過濾後才截 top-k（先過濾再截斷，避免把 2×TTL 外／零機率的選項補進 top-k）。
- decision 回傳的 key 若不是已註冊 agent，一律丟棄（不列入 candidates）。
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
- **錯誤不得被 collapse**：只有「連不上／transport 失敗」才歸 `endpoint_unavailable` + `retryable=true`。
  A2A 層 error 依語意對應（見 §6.3、§13.3）：`TaskNotFound`→`task_not_found`、`TaskNotCancelable`→`already_terminal`、
  `Unauthenticated`/`Unauthorized`/`UnsupportedOperation`/`VersionNotSupported`/`ExtensionSupportRequired`/
  `PushNotificationNotSupported`/`InvalidAgentResponse` 等**不得**標成 retryable 的
  `endpoint_unavailable`；自訂 `error_code` 帶原 A2A code，`message` 帶原訊息。
- 錯誤 envelope 帶 `error_code`（如 `endpoint_unavailable`）+ `retryable`，由呼叫端 LLM 自行判斷後續（可再呼叫 `search_agents` 換 choice）。
- task record 存 `bound_endpoint`，RR 不再參與後續路由。

### 4.4 `input_prompt`

- desc 標註：當 task state 為 `input-required` 時，按其 message 提供（傳入）指示與 task id，轉送給對應 A2A task 回覆其 input-required。
- 路由回 `bound_endpoint`。
- task id 與 MCP session 無綁定（stateless），**不驗證 owner**；**接受任意 client 可操作任意 task**（見 §7.2）。
- **不得捏造 state**：agent 以 Message（非 Task）回應 input 時，registry **不**回 `working` 等推測值；
  保留 store 中最後觀測到的 state（下次 read 的 poll 會帶回真實 state），並以 `is_message=true` + 內嵌 message
  如實回報（與 §13.4 的 message-only 取捨一致）。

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
- **terminal task 回收**：已 terminal（completed/failed/canceled/rejected）的 task 不再被 GC cancel，但**仍須回收**，
  否則 task／subscription／waiter 永久洩漏。terminal 後保留 `terminal_retention`（configable，default 10 分鐘，
  自 `last_activity_at` 起算）讓呼叫端仍能 read 到最終 snapshot；超過即從記憶體移除（含 subscription），
  後續 read 回 `task_not_found`。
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
- **notify 來源**：A2A push 為狀態變更的**主要偵測通道**；polling `tasks/get` 為**補償通道**
  （push 未送達／agent 不支援 push 時兜底）與**資料權威來源**（push payload 不直接入庫，
  喚醒後一律以 `tasks/get` 為準）。
- **poll 間距**：configable `poll_interval`（default 2 秒）；hold 期間每次喚醒（timer 或 push notify）才 poll 一次，
  避免 hold 對 endpoint 造成 request storm。hold 進入時先 poll 一次取得最新 snapshot。
- **transient poll 錯誤**：poll 失敗（endpoint 暫時不可用）不立即中斷 hold；記錄後於剩餘 block 時間內續 poll，
  直到 deadline 回最後已知 snapshot（其 `error` 欄帶最後一次 poll 錯誤）。若 agent 被刪除／endpoint 被移除
  （`task_not_found`／`endpoint_gone`，非 retryable）則立即回錯。
- hold 迴圈比對 `last_seen (state, updated_at)`，兩者皆未變續等（防 spurious wake）。
- hold 必 listen `request.Context().Done()`，client 斷線時取消 hold。
- **unknown state**：A2A 回傳非預期的 state 字串時，registry 不回空 state，而以 `internal_error`
  （retryable=false）如實回報該值，避免呼叫端把空字串誤判為可繼續等待。

### 5.3 Max Block 時間

- hold 最長 **max block 時間 = 30 秒**（configable `max_block_time`，default 30s）；超過回 still-working snapshot，讓 runtime 決定再 read。

### 5.4 Push Notification Callback

- **實作 push notification callback**：task 建立時可註冊 callback URL；A2A push（`tasks/pushNotificationConfig`）設定為**主要喚醒通道**。
- **資料權威來源仍為 polling `tasks/get`**；push 用來即時喚醒 hold（notify），push 失敗不影響正確性（fallback 到 polling + max block 逾時回 snapshot）。
- **push 驗證**：registry 對每個 task 產生一把 crypto-random 回呼 token，經 A2A 標準
  `PushNotificationConfig.authentication`（scheme `Bearer`、credentials = 該 token）交給 agent；
  agent 回呼時自帶 `Authorization: Bearer <token>`，registry 以 constant-time compare 核對該 task 的 token，
  不符 → `401`。**不使用非標準自訂 header**（A2A spec 未定義，agent 不會送出，驗證永遠失敗）。
- **push listener 與 admin API 分流**：回呼端點（`POST /push/{task_id}`）綁在獨立 listener（configable `push_addr`），
  不掛在無認證的 admin listener 上；admin 端點仍依 §13.4 假設內網可信。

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

> 表外補充碼（`agent_not_found`、`auth_required`、`request_canceled`、`invalid_agent_id` 及傳輸層碼）見 §13.3。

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
| `push_token` | string? | per-task crypto-random 回呼 token（§5.4），不落日誌 |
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
- Push 送達率最佳化（送達確認、重試策略）；目前以 polling 補償通道兜底，正確性不受影響。

---

## 12. 配置項目彙總

| 設定 | 預設 | 說明 |
|------|------|------|
| `card_cache_ttl` | 10 分鐘 | card cache 逾時觸發 async refresh |
| `search_top_k` | 3 | `search_agents` 回傳候選數 |
| `search_min_score` | 0（停用） | choice 機率低於此門檻的候選一律排除（§4.1） |
| `sysone_timeout` | 30 秒 | sysone client timeout |
| `max_task_lifetime` | 3 小時 | 單一 task 最長生命期 |
| `idle_timeout` | 30 分鐘 | task 無活動 GC 門檻 |
| `terminal_retention` | 10 分鐘 | terminal task 的回收保留窗（§4.6） |
| `tombstone_ttl` | 24 小時 | agent tombstone 保留時間（§3.3） |
| `max_block_time` | 30 秒 | resource read hold 最長時間 |
| `poll_interval` | 2 秒 | hold 期間對 endpoint 的 poll 間距（§5.2） |
| `push_addr` | `:8091` | push callback listener（§5.4） |

> **POC 階段可延後（deferrable）**：`poll_interval`、`tombstone_ttl`、`search_min_score` 三項在 POC 直接使用上表預設值即可，不作為驗收條件；實作已提供但**不保證微調語意穩定**，除非 POC 實測證明需要，否則不展開調整。
>
> **未列入上表的實作參數**（如 `stale_fail_threshold`，見 README）：同屬 deferrable，POC 期間沿用預設值，不展開調校。

---

## 13. SDK 責任邊界與實作註記

本系統組裝自既有協議 SDK（a2a-go、modelcontextprotocol/go-sdk、sysone）。
為避免 review/實作時把 SDK 已處理的事再包一層、或漏掉自負的責任，明確切分：

### 13.1 SDK 保證（registry 不重做）

- **A2A transport**：JSON-RPC 連線、request/response 匹配、task 模型型別（a2a-go `a2aclient`）。
- **Agent card 解析**：`agentcard.Resolver`（registry 只負責 cache 與 TTL 語意）。
- **MCP 協定層**：tool/resource schema 序列化、streamable HTTP transport、session 管理（go-sdk）。
- **sysone 請求組裝**：Step Builder、wire 格式、`APIError` 分類（`IsLoading`/`IsContract`）。

### 13.2 Registry 自負（SDK 不處理，改動時必須自行驗證）

- **Task 生命週期**：in-memory task map、GC（lifetime/idle）、重啟語意（§4.6、§7.1）。
- **`bound_endpoint` 綁定與 tombstone**：endpoint 移除/agent 刪除的錯誤分類（§3.2–3.3）。
- **Bounded hold + polling**：hold 迴圈、spurious-wake 防護、notify channel 生命週期（§5.2–5.4）。
- **錯誤契約**：所有 error code 必列於 §6.3 表（含 §13.3 補充碼）；`domain.KnownCodes` 為程式碼側的單一事實來源，有測試強制。
- **時間語意**：envelope `updated_at` 為 A2A status timestamp（上游狀態最後變更時間），**不因 registry read 前移**；GC 用 `last_activity_at` 與之分離。

### 13.3 錯誤碼補充（§6.3 表之外，已文件化）

| error_code | 意義 | retryable |
|------------|------|-----------|
| `agent_not_found` | agent 不存在或已 tombstone（REST/MCP 層） | ✗ |
| `agent_error` | agent 回 A2A 層錯誤（非 `task_not_found`／`not_cancelable`）；`message` 帶原 A2A code 與訊息（§4.3） | ✗ |
| `auth_required` | `auth-required` task snapshot 的錯誤標記（§6.2） | ✗ |
| `request_canceled` | resource read hold 因 client 斷線取消（§5.2） | ✓ |
| `invalid_agent_id` | 註冊 ID charset 驗證失敗（§3.2） | ✗ |
| `internal_error` / `bad_request` / `method_not_allowed` / `unauthorized` | 註冊 API / MCP 傳輸層錯誤 | 見各 handler |

### 13.4 其他實作取捨（文件化）

- **Message-only 回應**：agent 直接回 Message（非 Task）時，`invoke_agent` 回 `is_message=true` 與內嵌訊息，**不建立 task record**（避免無法 read 的殭屍 task）。`input_prompt` 遇 Message 回應同樣回 `is_message=true`，但**保留** task 最後觀測 state，不捏造 `working`（§4.4）。
- **Push 驗證**：per-task crypto-random token 經 A2A 標準 `PushNotificationConfig.authentication`（Bearer）交付，回呼時以 `Authorization` header + constant-time compare 核對（§5.4）。token 不落日誌；洩漏僅讓攻擊者提前 kick 一次 re-poll（polling 仍為 source of truth）。
- **Push listener 分流**：`/push/{task_id}` 綁在獨立 `push_addr` listener，與無認證 admin API 分開（§5.4）；admin API 仍假設內網可信。
- **Shutdown**：graceful shutdown 視窗（5s）短於 `max_block_time`（30s）；shutdown 時 in-flight hold 被取消回 `request_canceled`，為刻意取捨。
- **註冊 API 無認證**：registration API 無內建認證，**必須部署於 trust boundary 後**（MCP Gateway / 內網），見 README。

### 13.5 範圍控管規則（雪球上限）

為防止 review 循環導致需求持續擴張，POC 階段遵守以下上限規則：

1. **封存項目不展開**：本文件與 review 記錄中標記為「封存／未來 evolution」的項目（HA、多副本、持久化、認證強化等），在 POC 期間**不實作、不細化、不新增子章節**；只有在 POC 實測證明骨幹受阻時才可解封，且解封需先修訂本 PRD 並說明理由。
2. **新 finding 的處理上限**：review 發現的問題若屬於「骨幹功能錯誤或偏離本 PRD」，直接修復；若屬於「細節優化或防御性增強」，一律記為封存，**不進入本輪實作**。每輪 review 的修復範圍以骨幹偏差為限。
3. **設定面凍結**：§12 表中新增設定需附「POC 不加此設定會失敗」的具體理由；預設值一經定稿，POC 期間不調整（AGENTS.md 同步約束）。
4. **文件與實作同步收斂**：PRD 章節只允許「修正偏差」與「記錄既有取捨」兩類變更；不為假想需求預寫規格。