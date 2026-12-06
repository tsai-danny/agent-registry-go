# Agent Registry

讓被授權的 agent 能**動態發現並呼叫遠端 A2A agent** 的中樞服務。

Agent Registry 本身把「註冊、發現、呼叫 A2A agent」這段能力包成 MCP tools / resource，
註冊進 MCP Gateway。於是任何被 Gateway 授權的 agent，不必事先知道對端位址或能力，
就能在執行期依當前 request 與自身 RBAC，動態取得「有哪些 A2A agent 可用、該找誰、怎麼呼叫」的資訊，
以近乎零侵入的方式獲得動態編排能力。

> English: [README.md](README.md)

---

## 背景：能力的動態性

傳統上，agent 要使用外部能力，得先把對端的位址、介面、憑證寫死在自己的設定裡。
這在「對端會變動、且不同 request / 不同 agent 能用的能力不同」時會很快失效。

本專案的切入點是把這層動態性交給 **MCP Gateway**：

- Gateway 依 **agent 與 request user 的 RBAC** 決定「誰現在能用哪些 MCP 能力」。
- Agent Registry 的 MCP tools 也註冊在 Gateway 中，因此**被授權的 agent** 自然取得
  「動態發現、呼叫遠端 A2A agent」的能力——不需要改 agent 的程式碼或設定。

```mermaid
flowchart LR
  RU[Request User] -->|身分委派 on-behalf-of| A[Agent Runtime]
  A -->|MCP client| GW[MCP Gateway]
  GW -->|RBAC: agent × request user| REG[Agent Registry]
  REG -->|發現/呼叫| A2A[A2A Agents]
```

Registry 在這條鏈路中只負責「把 A2A agent 的發現與呼叫」實作成 MCP 介面；
認證、授權、路由由 MCP Gateway 負責，Registry 不重做 NLP、不改寫 A2A state/error。

---

## 它提供什麼

對 LLM / agent runtime 而言，Registry 暴露四個 tool 與一個 resource：

| 能力 | MCP 介面 | 一句話說明 |
|------|----------|------------|
| 發現 | `search_agents` | 自然語言需求 → 排序候選 A2A agent |
| 呼叫 | `invoke_agent` | 對選定 agent 建立 A2A task，取得 task id |
| 補充 | `input_prompt` | task 卡在 `input-required` 時補上指示 |
| 中止 | `cancel_task` | 主動終止 task（由呼叫端自行判斷時機） |
| 追蹤 | `agent://{task_id}` | 輪詢 task state 直到 terminal |

細節（參數、錯誤碼、狀態機、資料模型）都在 [PRD.md](PRD.md)，這裡不重複；
想知道「為什麼這樣設計」看 PRD，想知道「怎麼跑起來」看下面。

---

## 架構

```mermaid
flowchart LR
  RU[Request User] -->|身分委派| A[Agent Runtime]
  A -->|completions| LLMGW[LLM Gateway]
  LLMGW -->|provider 路由| LLM[LLM Provider]
  A -->|MCP client| MCPGW[MCP Gateway]
  MCPGW -->|RBAC| REG[Agent Registry]
  REG -->|sysone API| DM[Local Decision Model]
  REG -->|A2A client| EP[A2A Agent Endpoint]
```

Agent Runtime 同時連 **LLM Gateway**（推論平面，決定走哪個 LLM provider）與
**MCP Gateway**（工具平面）；Registry 是 MCP Gateway 的後端 MCP server，
decision model 由 Registry 直接呼叫。

Registry 內部依責任分層，每層對應 PRD 的章節：

| 層 | 套件 | 責任 |
|----|------|------|
| 介面 | `internal/mcpserver`、`internal/registryapi` | MCP tools/resource、註冊 REST API |
| 編排 | `internal/service` | 串接發現/呼叫/追蹤，resource hold |
| 狀態 | `internal/store` | 單點 in-memory：RR、card cache、task、subscription |
| 依賴 | `internal/sysone`、`internal/a2a` | decision model、A2A client |
| 其他 | `internal/config`、`internal/domain`、`internal/gc` | 設定、資料模型/錯誤碼、背景回收 |

---

## 設定

設定來源優先序（低 → 高）：**程式預設 < config 檔 < 環境變數**。
啟動時預設讀同目錄的 `config.json`（不存在則用預設），可用 `--config <path>` 指定其他路徑；
環境變數永遠優先，因此 secret（如 `SYSTEMONE_API_KEY`）不必進檔案。
local decision model 的 api key 可為空。範例見 [config_example.json](config_example.json)。

| config key | 環境變數 | 預設 | 說明 |
|------------|----------|------|------|
| `sysone_base_url` | `SYSTEMONE_URL` | `http://localhost:8080/v1/systemone` | decision model 端點 |
| `sysone_api_key` | `SYSTEMONE_API_KEY` | 空 | bearer token（不落日誌；local model 可空） |
| `sysone_model` | `SYSTEMONE_MODEL` | — | router 模式才用 |
| `sysone_timeout` | `SYSONE_TIMEOUT` | `30s` | sysone client timeout |
| `search_top_k` | `SEARCH_TOP_K` | `3` | `search_agents` 候選數 |
| `card_cache_ttl` | `CARD_CACHE_TTL` | `10m` | card cache 逾時觸發 async refresh |
| `stale_fail_threshold` | — | `3` | card refresh 連續失敗達門檻 → `agent_stale` |
| `max_block_time` | `MAX_BLOCK_TIME` | `30s` | resource read hold 最長時間 |
| `poll_interval` | `POLL_INTERVAL` | `2s` | hold 期間 poll `tasks/get` 的間距 |
| `idle_timeout` | `IDLE_TIMEOUT` | `30m` | task 無活動 GC 門檻 |
| `max_task_lifetime` | `MAX_TASK_LIFETIME` | `3h` | task 最長生命期 |
| `terminal_retention` | `TERMINAL_RETENTION` | `10m` | terminal task 回收前的保留窗 |
| `tombstone_ttl` | `TOMBSTONE_TTL` | `24h` | 已刪除 agent 的 tombstone 保留時間 |
| `search_min_score` | `SEARCH_MIN_SCORE` | `0`（停用） | `search_agents` 的 choice 機率門檻 |
| `registry_addr` | `REGISTRY_ADDR` | `:8081` | 註冊 API listen |
| `mcp_addr` | `MCP_ADDR` | `:8082` | MCP streamable HTTP listen |
| `push_addr` | `PUSH_ADDR` | `:8091` | A2A push callback 專用 listener |
| `callback_base_url` | `CALLBACK_BASE_URL` | — | A2A server push 的 base URL；設了才啟用 push（URL = base + `/push/{task_id}`） |

duration 欄位在 config 檔用 Go duration 字串（`"10m"`、`"30s"`、`"3h"`）。

---

## 安全與部署

- **必須置於 trust boundary 後方**：註冊 API（`registry_addr`，含 `DELETE /agents/{id}`）與
  push callback 端點（`/push/{task_id}`）**沒有內建認證**。請把 registry 部署在 trust boundary
  之後（MCP Gateway、帶認證的 reverse proxy，或僅限內網），切勿把這些 port 直接暴露於不受信任的網路。
- **Push token**：push callback 以 per-task crypto-random token（經 A2A 標準 `PushConfig.authentication`
  交付，回呼時自帶 `Authorization: Bearer <token>`）驗證來源，constant-time compare 核對，不符回 401。
  token 不落日誌；洩漏影響僅限於「提前 re-poll」，因為資料權威來源仍為 polling `tasks/get`。
- **Task id 為 capability token**：任何持有 task id 的 client 都能 read/input/cancel（不綁 owner，刻意取捨，見 PRD §7.2）。
- **Graceful shutdown**：shutdown 視窗（5s）短於 `max_block_time`（30s）；shutdown 時 in-flight 的
  resource read 會被取消並回 `request_canceled`，這是刻意取捨。
- SDK 責任邊界與已文件化的實作取捨見 PRD §13。

---

## 開發

```bash
go build ./...     # 建置
go test ./...      # 測試（httptest mock，deterministic）
gofmt -w .         # 格式化
go vet ./...       # 靜態檢查
```

給 coding agent 的開發慣例（不可跨越的責任邊界、核心不變量、PRD 章節對應）見 [AGENTS.md](AGENTS.md)。

---

## 執行

```bash
# MCP (streamable HTTP) + 註冊 API
go run ./cmd/registry

# 自訂 listen 位址
MCP_ADDR=:8082 REGISTRY_ADDR=:8081 go run ./cmd/registry

# 指定 config 檔
go run ./cmd/registry --config /path/to/config.json

# Windows：測試服務啟動範例
run_test_service.bat
```

---

## 參考

- A2A protocol: <https://a2a-protocol.org/latest/> ; a2a-go: <https://github.com/a2aproject/a2a-go>
- MCP: <https://modelcontextprotocol.io/> ; go-sdk: <https://github.com/modelcontextprotocol/go-sdk>
- Decision models in llama.cpp: <https://huggingface.co/blog/ggml-org/decision-models-in-llamacpp>
- sysone: <https://github.com/tsai-danny/sysone>
- 規格：[PRD.md](PRD.md)｜開發慣例：[AGENTS.md](AGENTS.md)