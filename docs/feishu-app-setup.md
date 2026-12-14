# 飞书自建应用创建与配置教程

本文档介绍如何在飞书开放平台创建企业自建应用、开通用户身份权限、配置回调地址并发布生效。

## 1. 创建企业自建应用

打开 [飞书开放平台](https://open.feishu.cn/app?lang=zh-CN)，点击「创建企业自建应用」，填写应用名称和描述后点击 **创建**。

![创建企业自建应用](./images/01-create-app.png)

## 2. 开通用户身份权限

进入应用左侧 **开发配置 -> 权限管理**，点击 **开通权限**，务必切换到 **用户身份权限 `user_access_token`** 标签页，搜索并勾选所需权限后点击 **确认开通权限**。

![开通用户身份权限](./images/02-permissions-add.png)

按需开通云文档、知识库、搜索、评论、画板、通讯录等用户权限（登录时会自动继承应用已开通的全部用户权限）。开通后在列表中确认权限类型为 **用户身份** 且状态为 **已开通**：

![已开通权限列表](./images/03-permissions-enabled.png)

## 3. 配置重定向 URL

进入左侧 **开发配置 -> 安全设置 -> 重定向 URL**，填入 `http://127.0.0.1:3000/callback` 并点击 **添加**。

> 如需使用 `http://localhost:3000/callback`，登录时通过 `--redirect-uri http://localhost:3000/callback` 保持一致即可。

![配置重定向 URL](./images/04-redirect-uri.png)

## 4. 获取 App ID 与 App Secret

进入左侧 **基础信息 -> 凭证与基础信息**，复制 **App ID** 和 **App Secret**，供后续执行 `lark-remote-mcp-proxy login` 使用。

![获取应用凭证](./images/05-credentials.png)

## 5. 创建版本并发布

所有权限与安全设置必须发布新版本后才能生效。点击页面顶部提示条中的 **创建版本**（或进入左侧 **应用发布 -> 版本管理与发布**）：

![点击创建版本](./images/06-create-version.png)

填写版本号与更新说明，确认 **可用范围** 包含自己后点击 **保存**：

![保存版本配置](./images/07-save-version.png)

点击 **确认发布** 提交线上发布（若企业开启了审批，需管理员审批通过后生效）：

![确认发布版本](./images/08-publish-confirm.png)

发布完成后，返回 [README.md](../README.md#1-登录授权) 执行 `lark-remote-mcp-proxy login` 与 `setup` 即可。
