# lark-remote-mcp-proxy

[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE)

飞书 / Lark 官方远程 MCP 服务 [mcp.feishu.cn](https://mcp.feishu.cn/mcp) 的本地 `stdio` 代理。适用于在本机 `agy` / `claude` / `codex` 等 AI 客户端中，以 **个人用户身份**（UAT）直接搜索、读取和编辑自己可见的飞书云文档与知识库，并由本地自动维护和续期用户 Token。

## 与官方 `lark-openapi-mcp` 的区别

官方本地 [larksuite/lark-openapi-mcp](https://github.com/larksuite/lark-openapi-mcp) 是对飞书底层 OpenAPI 的直接封装，而面向 AI 深度优化的高阶云文档工具（如直接 Markdown 读写的 `fetch-doc` / `create-doc` / `update-doc`，以及 `search-doc` / `list-docs`）仅在飞书官方远程 MCP 上提供。本项目用于将官方远程 MCP 无缝桥接到本地客户端，并自动完成用户 Token 的登录与续期。

| 对比项 | 官方本地 `lark-openapi-mcp` | 本项目（代理飞书官方远程 MCP） |
| :--- | :--- | :--- |
| **工具抽象** | 底层 OpenAPI 直接封装，读写文档需大模型自行拆解与拼装复杂 Block JSON，并串行调用多个接口 | 官方面向 AI 封装的高阶文档工具，原生支持 Markdown 读写、超长文档分段读取与搜索 |
| **文档读写效果** | 易因块结构复杂出错，上下文消耗高 | 交互步骤少，生成与编辑成功率明显更高 |
| **适用场景** | 需要调用多维表格、审批、日历、群消息等通用 OpenAPI 时 | 以飞书云文档 / 知识库协作为主的日常 AI 编程与写作场景 |

## 安装

1. 安装 Go 1.25 或更高版本（下载地址：[go.dev/dl](https://go.dev/dl/)），并确保 Go 可执行目录已加入系统 `PATH`（按自己使用的 Shell 将下面这行写入 `~/.zshrc` / `~/.bashrc` / `~/.profile` 并重新加载）：

   ```bash
   export PATH="$(go env GOPATH)/bin:$PATH"
   ```

2. 通过 `go install` 安装：

   ```bash
   go install github.com/zdz1715/lark-remote-mcp-proxy@latest
   ```

## 使用教程

### 前置准备：配置飞书自建应用

在飞书开放平台创建一个企业自建应用，完成以下配置后 **发布新版本** 使其生效：

| 配置项 | 说明 |
| :--- | :--- |
| 安全设置 -> 重定向 URL | 添加 `http://127.0.0.1:3000/callback` ，也可配置 `http://localhost:3000/callback` 并在登录时通过 `--redirect-uri` 保持一致 |
| 权限管理 -> 用户身份权限 | 按需开通云文档、知识库、搜索、通讯录等权限，登录时会自动继承应用已开通的全部用户权限 |

### 1. 登录授权

```bash
lark-remote-mcp-proxy login
```

- 首次运行会交互引导输入 `App ID` 与 `App Secret`（隐藏输入），并自动打开浏览器完成飞书授权。
- 本机已有凭证时再次运行，可选择 **复用已有凭证**（默认）或 **重置重新输入**。
- 也支持直接通过命令行参数传入（例如使用 `localhost` 回调地址）：

  ```bash
  lark-remote-mcp-proxy login \
    --app-id <APP_ID> \
    --app-secret <APP_SECRET> \
    --redirect-uri http://localhost:3000/callback
  ```

### 2. 配置本机客户端

```bash
lark-remote-mcp-proxy setup
```

`setup` 会直接扫描本机已安装的客户端并展示当前状态： `✓ [已安装]` 或 `○ [未安装]` 。使用空格勾选安装或更新、取消勾选即可移除（保留原有其他服务与注释，且不删除本地登录凭证），回车应用后重启对应客户端生效。

| 客户端 | 配置文件 | 配置节点 |
| :--- | :--- | :--- |
| `agy` | `~/.gemini/config/mcp_config.json` | `mcpServers.lark-remote-mcp-proxy` |
| `claude` | `~/.claude.json` | `mcpServers.lark-remote-mcp-proxy` |
| `codex` | `~/.codex/config.toml` | `[mcp_servers.lark-remote-mcp-proxy]` |

代理默认内置飞书远程 MCP 全部官方工具，随程序升级自动更新，无需手动配置：

`get-user` · `search-user` · `search-doc` · `fetch-doc` · `create-doc` · `update-doc` · `list-docs` · `fetch-file` · `get-comments` · `add-comments`

### 参数说明

| 参数 | 适用命令 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--app-id` | `login` | - | 飞书应用 App ID |
| `--app-secret` | `login` | - | 飞书应用 App Secret |
| `--redirect-uri` | `login` | `http://127.0.0.1:3000/callback` | 本地 OAuth 回调地址（支持 `localhost` / `127.0.0.1`） |

## 日志调试

代理运行期会将结构化日志写入轮转文件 `~/.config/lark-remote-mcp-proxy/proxy.log`，记录调用方客户端、进程信息、工具名、参数摘要、耗时与错误摘要（不含任何密钥或 Token）。排查问题时可实时查看：

```bash
tail -f ~/.config/lark-remote-mcp-proxy/proxy.log
```

## 卸载与清理

1. 运行 `lark-remote-mcp-proxy setup`，取消勾选全部客户端并回车应用，移除各客户端中的 MCP 配置。
2. 删除本地鉴权与日志目录（包含 auth.json、auth.lock 与 proxy.log）：

   ```bash
   rm -rf ~/.config/lark-remote-mcp-proxy
   ```

3. 删除可执行文件：

   ```bash
   rm -f "$(which lark-remote-mcp-proxy)"
   ```

## 参考文档

- [飞书开放平台：开发者调用远程 MCP 服务](https://open.feishu.cn/document/mcp_open_tools/developers-call-remote-mcp-server#6d744fe3)
- [飞书开放平台：获取访问凭证（user_access_token）](https://open.larkoffice.com/document/server-docs/api-call-guide/calling-process/get-access-token?#4d916fe0)
