https://a2a-protocol.org/latest/
https://github.com/a2aproject/a2a-go
https://modelcontextprotocol.io/
https://github.com/modelcontextprotocol/go-sdk
https://agentclientprotocol.com/
https://github.com/coder/acp-go-sdk
https://huggingface.co/blog/ggml-org/decision-models-in-llamacpp
https://github.com/tsai-danny/sysone

以golang 開發一個agent registry 系統，

以SPA方式提供A2A agent endpoint (agent-card) 註冊: 設定agent id，存儲其endpoint(s) 並cache 其agent-card 資訊 (保留最後被刷新時間)。

以MCP tools 方式提供以下功能:
- search_agents: 輸入自然語言prompt，透過 sysone api 調用本地jev-like systemone api 找尋合用的agent id；以輸入prompt 為state，用choice type 查找適合的agent id --> id: agent, Instructions: Which agent should handle this?; Options: [{key:agent id, Description: agent card 的desc 與 skills},...]
回傳 agent id 與其 description
- invoke_agent: 輸入agent id 與prompt (需要執行的task)，建立a2a client 連線 agent id 指向的 endpoint，提交任務生成task，回傳 MCP resource template (base on task id)
- 建立 MCP resource: 對應 A2A task；每次read 時 只要狀態還不是 terminal state (such as completed, canceled, rejected, or failed) 就先block 等待 state 變更(被 notify時) 再unlock 回傳 (state, artifacts, message)
resurce 的desc 要註明 terminal state 表示該task 已完成(或被終止)
- input_prompt: desc 標註 當task state 為 input-required 時，按照其message 提供(傳入)指示 與 task id，轉送給對應a2a task 回覆該task的 input-required 
- cancel_task: 傳入task id，將對應task 調用cancel

整體的設計思路 是
- 透過MCP 讓llm 動態發現可用的a2a agent: 透過 decision model (choice type) 用自然語言方式找到合用的agents
- 讓 llm 的function calling 能力 動態編排任務: 調用agents 提交 prompt 給對應 agent id，回傳task id
- MCP resource (表示a2a task id state) 讓llm 的function calling 能力 主動輪詢 task state 直到 terminal state

