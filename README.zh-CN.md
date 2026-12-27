# Antigravity Quota Guard（反重力额度守卫）

[English](./README.md) | [简体中文](./README.zh-CN.md)

专为 **EasyCLIProxyAPI (ECPA) / CLIProxyAPI v8** 设计的零空转、纯 429 事件驱动反重力额度自动禁用与自动恢复插件。

## 核心特性

- **零空转 / 纯 429 事件驱动**：平时空闲 0 网络请求，仅在反重力请求收到 `429` 时对该账号发 1 次防抖 `retrieveUserQuotaSummary` 确认，区分真实限额与瞬时并发限流。
- **默认专注 Gemini 池**：默认 `watch_groups: gemini`，完全忽略 Claude/GPT 池（也可按需切换 `all` 或 `claude_gpt`）。
- **5 小时 + 周限额双重联动**：优先识别周限额归零（解决周限额耗尽时 5h 仍返回 100% 假满额的问题）；5h 与周同时耗尽时取较晚的重置时间。
- **真正禁用 + 到点零请求自动启用**：通过宿主 `host.auth.save` 局部修改 `"disabled": true/false`（保留原有 token/proxy/priority 等字段），ECPA 凭据页实时可见；到点不发探测请求，直接本地定时启用并调用 `host.routing.reset_cooldown` 清理冷却，由 CPA 核心自动按需刷新过期 `access_token`。
- **严格隔离手动禁用**：托管状态持久化在本地 JSON 文件，重启不丢失；绝不误启用你手动禁用的账号。
- **可选活跃流量懒探测**：`active_lazy_probe` 默认 `false`，开启后仅在账号有真实流量且超过冷却分钟数时单号顺手查 1 次，空闲时依然 0 请求。
- **风控熔断**：遇到 `403 VALIDATION_REQUIRED` / `TOS_VIOLATION` 立即熔断停止探测，不反复重试。
- **自动预热（v0.3.0）**：面板内置两个独立开关并即时持久化生效：
  - **上班前 5h 自动预热**：默认 `05:00`（`Asia/Shanghai`、工作日 `mon-fri`），支持选择 **仅预热 1 个号 (`single`) / 指定数量 (`count`) / 全部参与号 (`all`)**，多号自动错峰并支持 5h 运行中智能跳过。
  - **周限刷新自动预热**：支持周限耗尽自动启用后预热，以及可用账号本地快照 `weekly.reset_at` 到期后自动预热（零轮询）。
  - 支持在账号行单独「立即预热」或「暂停/恢复预热」。

- **完整双语（v0.3.1）**：看板自动识别浏览器语言并提供 中文/EN 切换按钮；插件配置项说明为中英双语。

## 管理页面与安全说明

- 静态页面入口：`/v0/resource/plugins/antigravity-quota-guard/status`（仅静态前端壳，不含动态数据，不读取父窗口或本地存储密钥）。
- 受管理密钥保护的接口：
  - `GET /v0/management/plugins/antigravity-quota-guard/status`
  - `POST /v0/management/plugins/antigravity-quota-guard/check`
  - `POST /v0/management/plugins/antigravity-quota-guard/check-all`
  - `POST /v0/management/plugins/antigravity-quota-guard/enable`
  - `POST /v0/management/plugins/antigravity-quota-guard/warmup-settings`
  - `POST /v0/management/plugins/antigravity-quota-guard/warmup`
  - `POST /v0/management/plugins/antigravity-quota-guard/warmup-account`
- 绝不在状态接口或日志中输出 `access_token`、`refresh_token` 或原始凭据 JSON。

## 安装方式

### 方式 1：插件商店安装
- 官方插件库合并后可直接在 CPA / ECPA 插件商店搜索 `antigravity-quota-guard` 一键安装；
- 也可在 `config.yaml` 的 `plugins.store-sources` 中直接添加自定义源：
  `https://raw.githubusercontent.com/thly918/antigravity-quota-guard/main/registry.json`

### 方式 2：本地安装 / 源码编译
```bash
./build.sh
```
编译产物位于 `dist/<os>/<arch>/antigravity-quota-guard.{so,dylib,dll}`，在 ECPA「插件」→「本地安装」选择该文件并启用即可。
