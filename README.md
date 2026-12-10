# lark-remote-mcp-proxy

一个用 Go（零外部依赖）实现的飞书 / Lark 远程 MCP（`https://mcp.feishu.cn/mcp`）本地 `stdio` 代理桥接器。

飞书官方远程 MCP 提供了面向 AI 文档场景的高阶工具（如 `search-doc`、`fetch-doc`、`create-doc`、`update-doc`、`list-docs`），但开发者模式通过 `X-Lark-MCP-UAT` 请求头鉴权时，`user_access_token` 存在过期续期问题，且部分客户端更习惯以本地 `stdio` 命令方式接入。`lark-remote-mcp-proxy` 在本地完成 OAuth 授权与自动续期，并将 JSON-RPC 2.0 请求透传至飞书远程 MCP 服务端。

## 核心特性

- **自动续期 User Access Token**：临近过期自动调用飞书 OAuth 刷新接口换取新 Token，并持久化到本地凭证文件（`0600` 权限）。
- **多会话并发安全**：结合进程内互斥锁与跨进程文件锁（`flock`）及“拿锁后二次读盘检查”与原子替换写盘，避免多会话并发刷新导致 `refresh_token` 冲突。
- **标准 `stdio` 桥接**：适配 MCP 客户端的本地进程接入方式，流式读取长文档内容不截断，过滤无 `id` 通知的空响应，诊断日志严格输出到 `stderr` 不污染 `stdout`。
- **单二进制零依赖**：基于 Go 标准库构建，便于 `go install` 安装与跨设备复用。
