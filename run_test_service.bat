@echo off
REM 啟動 Agent Registry 測試服務 (MCP over HTTP + 註冊 REST API)
REM 執行前先建置: go build ./...

setlocal

REM --- 服務位址 ---
set REGISTRY_ADDR=:8081
set MCP_ADDR=:8082
set PUSH_ADDR=:8091

REM --- Local Decision Model (sysone) ---
set SYSTEMONE_URL=http://localhost:8080/v1/systemone
REM local decision model 的 api key 可為空
set SYSTEMONE_API_KEY=
set SYSTEMONE_MODEL=

REM --- 行為 knobs (PRD 預設值，可依需要覆寫) ---
set CARD_CACHE_TTL=10m
set SEARCH_TOP_K=3
set MAX_BLOCK_TIME=30s
set POLL_INTERVAL=2s
set IDLE_TIMEOUT=30m
set MAX_TASK_LIFETIME=3h
set TERMINAL_RETENTION=10m
set TOMBSTONE_TTL=24h
set SEARCH_MIN_SCORE=0

REM --- 指定 config 檔 (省略則讀同目錄 config.json) ---
set CONFIG_FILE=

echo Starting Agent Registry...
echo   Registration API      : %REGISTRY_ADDR%
echo   MCP (streamable http) : %MCP_ADDR%
echo   Push callback         : %PUSH_ADDR%
echo   sysone                : %SYSTEMONE_URL%
echo.

if "%CONFIG_FILE%"=="" (
  go run ./cmd/registry
) else (
  go run ./cmd/registry --config "%CONFIG_FILE%"
)

endlocal