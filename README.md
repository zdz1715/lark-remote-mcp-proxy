# lark-remote-mcp-proxy

[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Platform-macOS%20%7C%20Linux%20%7C%20Windows-blue)](#安装)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

飞书官方远程 MCP 服务（[mcp.feishu.cn/mcp](https://mcp.feishu.cn/mcp)）的本地 `stdio` 代理，支持 **macOS / Linux / Windows**。在 `agy` / `claude` / `codex` 中以个人用户身份（UAT）读写飞书云文档与知识库，并自动续期 Token。

## 与官方方案的区别

| 对比项 | 官方「[个人使用飞书 MCP](https://open.feishu.cn/document/mcp_open_tools/end-user-use-remote-mcp-server)」 | 官方本地 [`lark-openapi-mcp`](https://github.com/larksuite/lark-openapi-mcp) | 本项目（`lark-remote-mcp-proxy`） |
| :--- | :--- | :--- | :--- |
| **接入方式** | 远程 Streamable HTTP + OAuth 直连 | 本地 `stdio`，底层 OpenAPI 封装 | 本地 `stdio` 代理官方远程 MCP |
| **前置要求** | 客户端需支持 MCP OAuth，且需**企业管理员**安装并开通官方「飞书 MCP」应用 | 创建企业自建应用 | 创建企业自建应用（个人小范围发布通常免审） |
| **文档读写** | 高阶 Markdown 文档工具 | 底层 Block JSON，易出错 | 高阶 Markdown 文档工具 |
| **适用场景** | 客户端支持 OAuth 且企业已开通官方飞书 MCP | 多维表格、审批、日历、群消息等通用 OpenAPI | 客户端不支持远程 OAuth，或企业未开通官方飞书 MCP，需本地自动续期 UAT |

## 安装

### 方式一：一键安装（推荐）

```bash
# macOS / Linux（默认安装到 ~/.local/bin，支持 -d <路径> / -v <版本>）
curl -fsSL https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.sh | bash
```

```powershell
# Windows PowerShell（默认安装到 %LOCALAPPDATA%\Programs\lark-remote-mcp-proxy 并加入用户 Path，重开终端生效）
irm https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.ps1 | iex
```

```cmd
:: Windows CMD
curl -fsSL https://raw.githubusercontent.com/zdz1715/lark-remote-mcp-proxy/main/scripts/install.cmd -o install.cmd && install.cmd && del install.cmd
```

### 方式二：手动下载二进制

前往 [GitHub Releases](https://github.com/zdz1715/lark-remote-mcp-proxy/releases) 下载对应平台压缩包并解压：

- **直接使用绝对路径**：放到固定目录后，用绝对路径运行 `login` 和 `setup`（`setup` 会自动写入该绝对路径；配置后勿移动文件，移动后需重跑 `setup`）。

  ```bash
  # macOS / Linux
  chmod +x /path/to/lark-remote-mcp-proxy
  # 如 macOS 提示“无法验证开发者”，可执行一次：xattr -d com.apple.quarantine /path/to/lark-remote-mcp-proxy
  /path/to/lark-remote-mcp-proxy login
  /path/to/lark-remote-mcp-proxy setup
  ```

  ```powershell
  # Windows PowerShell
  C:\Tools\lark-remote-mcp-proxy\lark-remote-mcp-proxy.exe login
  C:\Tools\lark-remote-mcp-proxy\lark-remote-mcp-proxy.exe setup
  ```

- **添加到 `PATH`**：macOS/Linux 移至 `/usr/local/bin` 或 `~/.local/bin`；Windows 将目录加入「用户环境变量 -> Path」并重开终端。

## 快速上手

> 如使用绝对路径，将下文 `lark-remote-mcp-proxy` 替换为对应绝对路径即可。

### 1. 创建并发布飞书自建应用

在 [飞书开放平台](https://open.feishu.cn/app?lang=zh-CN) 创建企业自建应用，完成以下配置并 **发布新版本**（完整图文步骤见 [飞书自建应用创建与配置教程](./docs/feishu-app-setup.md)）：

- **权限管理 -> 用户身份权限**：按需开通云文档、知识库、搜索、通讯录等权限。
- **安全设置 -> 重定向 URL**：添加 `http://127.0.0.1:3000/callback`（如用 `localhost`，登录时通过 `--redirect-uri` 保持一致）。
- **版本管理与发布**：创建版本并发布生效。

### 2. 登录授权

```bash
lark-remote-mcp-proxy login
```

按提示输入 `App ID` 与 `App Secret`，在浏览器中完成授权。也支持命令行传参：

```bash
lark-remote-mcp-proxy login \
  --app-id <APP_ID> \
  --app-secret <APP_SECRET> \
  --redirect-uri http://localhost:3000/callback
```

### 3. 配置本机客户端

```bash
lark-remote-mcp-proxy setup
```

空格勾选安装/更新、取消勾选移除，回车应用后重启客户端生效。支持的客户端：

| 客户端 | macOS / Linux | Windows | 配置节点 |
| :--- | :--- | :--- | :--- |
| `agy` | `~/.gemini/config/mcp_config.json` | `%USERPROFILE%\.gemini\config\mcp_config.json` | `mcpServers.lark-remote-mcp-proxy` |
| `claude` | `~/.claude.json` | `%USERPROFILE%\.claude.json` | `mcpServers.lark-remote-mcp-proxy` |
| `codex` | `~/.codex/config.toml` | `%USERPROFILE%\.codex\config.toml` | `[mcp_servers.lark-remote-mcp-proxy]` |

内置工具：`get-user` · `search-user` · `search-doc` · `fetch-doc` · `create-doc` · `update-doc` · `list-docs` · `fetch-file` · `get-comments` · `add-comments`

## 日志调试

```bash
# macOS / Linux
tail -f ~/.config/lark-remote-mcp-proxy/proxy.log
```

```powershell
# Windows PowerShell
Get-Content "$env:USERPROFILE\.config\lark-remote-mcp-proxy\proxy.log" -Wait
```

## 卸载与清理

1. 运行 `lark-remote-mcp-proxy setup`，取消勾选全部客户端并回车应用。
2. 删除本地凭证与日志目录：

   ```bash
   # macOS / Linux
   rm -rf ~/.config/lark-remote-mcp-proxy
   ```

   ```powershell
   # Windows PowerShell
   Remove-Item -Recurse -Force "$env:USERPROFILE\.config\lark-remote-mcp-proxy"
   ```

3. 删除可执行文件（macOS/Linux：`rm -f "$(which lark-remote-mcp-proxy)"`；Windows：删除对应的 `lark-remote-mcp-proxy.exe`）。

## 参考文档

- [飞书开放平台：个人使用飞书 MCP](https://open.feishu.cn/document/mcp_open_tools/end-user-use-remote-mcp-server)
- [飞书开放平台：开发者调用远程 MCP 服务](https://open.feishu.cn/document/mcp_open_tools/developers-call-remote-mcp-server#6d744fe3)
- [飞书开放平台：获取访问凭证（user_access_token）](https://open.larkoffice.com/document/server-docs/api-call-guide/calling-process/get-access-token?#4d916fe0)
