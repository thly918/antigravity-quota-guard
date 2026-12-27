package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"antigravity-quota-guard/cpasdk"
)

const managementPrefix = "/plugins/" + pluginID

func managementRoutes() cpasdk.ManagementRegisterResponse {
	return cpasdk.ManagementRegisterResponse{
		Routes: []cpasdk.ManagementRouteDescriptor{
			{
				Method:      http.MethodGet,
				Path:        managementPrefix + "/status",
				Description: "Return sanitized Antigravity quota guard status and audit log.",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPrefix + "/check",
				Description: "Run a single-account manual Antigravity quota probe.",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPrefix + "/check-all",
				Description: "Run a staggered quota probe across all currently enabled Antigravity accounts.",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPrefix + "/enable",
				Description: "Manually enable an auto-disabled or manually-disabled Antigravity credential.",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPrefix + "/warmup-settings",
				Description: "Update and persist automatic pre-work 5h and weekly-reset warmup settings.",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPrefix + "/warmup",
				Description: "Manually trigger warmup for a single account or run the pre-work batch strategy now.",
			},
			{
				Method:      http.MethodPost,
				Path:        managementPrefix + "/warmup-account",
				Description: "Toggle whether an account participates in automatic warmup schedules.",
			},
		},
		Resources: []cpasdk.ResourceRouteDescriptor{
			{
				Path:        "/status",
				Menu:        "Antigravity Quota Guard",
				Description: "Monitor auto-disabled Antigravity accounts, reset timers, and audit events.",
			},
		},
	}
}

type accountStatusItem struct {
	AuthID          string                 `json:"auth_id"`
	Source          string                 `json:"source"` // "ecpa-acp", "agy-relay", "antigravity"
	AuthIndex       string                 `json:"auth_index,omitempty"`
	FileName        string                 `json:"file_name"`
	Label           string                 `json:"label,omitempty"`
	Email           string                 `json:"email,omitempty"`
	Disabled        bool                   `json:"disabled"`
	ManagedDisabled *ManagedDisabledRecord `json:"managed_disabled,omitempty"`
	Runtime         *AccountRuntimeState   `json:"runtime,omitempty"`
	Warmup          *AccountWarmupState    `json:"warmup,omitempty"`
}

type statusResponse struct {
	PluginID           string              `json:"plugin_id"`
	Version            string              `json:"version"`
	Config             Config              `json:"config"`
	Warmup             warmupStatusSummary `json:"warmup"`
	HostError          string              `json:"host_error,omitempty"`
	ACPRoot            string              `json:"acp_root,omitempty"`
	ACPError           string              `json:"acp_error,omitempty"`
	ACPPoolEnabled     bool                `json:"acp_pool_enabled,omitempty"`
	AgyBinary          string              `json:"agy_binary,omitempty"`
	AgyVersion         string              `json:"agy_version,omitempty"`
	AgyError           string              `json:"agy_error,omitempty"`
	TotalAuthFiles     int                 `json:"total_auth_files"`
	SkippedRuntimeOnly int                 `json:"skipped_runtime_only,omitempty"`
	ProvidersSummary   map[string]int      `json:"providers_summary,omitempty"`
	Accounts           []accountStatusItem `json:"accounts"`
	Events             []AuditEvent        `json:"events"`
}

func isResourceShellPath(path string) bool {
	p := strings.TrimRight(strings.TrimSpace(path), "/")
	return p == "" ||
		p == "/status" ||
		p == "/index.html" ||
		strings.HasPrefix(p, "/v0/resource/plugins/"+pluginID) ||
		strings.HasPrefix(p, "/v8/resource/plugins/"+pluginID)
}

func matchesManagementSubpath(path, suffix string) bool {
	p := strings.TrimRight(strings.TrimSpace(path), "/")
	if strings.HasPrefix(p, "/v0/resource/") || strings.HasPrefix(p, "/v8/resource/") {
		return false
	}
	return p == managementPrefix+suffix ||
		p == "/v0/management"+managementPrefix+suffix ||
		p == "/v8/management"+managementPrefix+suffix ||
		p == "/v8/management/plugins/"+pluginID+suffix
}

func handleManagement(engine *GuardEngine, req cpasdk.ManagementRequest) cpasdk.ManagementResponse {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	if method == http.MethodGet && matchesManagementSubpath(req.Path, "/status") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		return jsonResp(http.StatusOK, engine.buildStatusResponse())
	}

	if method == http.MethodPost && matchesManagementSubpath(req.Path, "/check") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		var body struct {
			AuthID    string `json:"auth_id"`
			AuthIndex string `json:"auth_index"`
		}
		_ = json.Unmarshal(req.Body, &body)
		if strings.TrimSpace(body.AuthID) == "" && strings.TrimSpace(body.AuthIndex) == "" {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": "auth_id or auth_index is required"})
		}
		snap, err := engine.ProbeOne(engine.rootCtx, body.AuthID, body.AuthIndex, "manual")
		if err != nil {
			return jsonResp(http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true, "snapshot": snap})
	}

	if method == http.MethodPost && matchesManagementSubpath(req.Path, "/check-all") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		summary, err := engine.ProbeAllEnabled(engine.rootCtx, "manual_all", 1500*time.Millisecond)
		if err != nil {
			return jsonResp(http.StatusBadGateway, map[string]any{"error": err.Error(), "summary": summary})
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true, "summary": summary})
	}

	if method == http.MethodPost && matchesManagementSubpath(req.Path, "/enable") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		var body struct {
			AuthID string `json:"auth_id"`
		}
		_ = json.Unmarshal(req.Body, &body)
		if strings.TrimSpace(body.AuthID) == "" {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": "auth_id is required"})
		}
		if err := engine.ManualEnable(engine.rootCtx, body.AuthID); err != nil {
			return jsonResp(http.StatusBadGateway, map[string]string{"error": err.Error()})
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true})
	}

	if method == http.MethodPost && matchesManagementSubpath(req.Path, "/warmup-settings") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		var body WarmupSettings
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": "invalid warmup settings JSON: " + err.Error()})
		}
		saved, err := engine.UpdateWarmupSettings(body)
		if err != nil {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true, "settings": saved})
	}

	if method == http.MethodPost && matchesManagementSubpath(req.Path, "/warmup") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		var body struct {
			AuthID string `json:"auth_id"`
			Mode   string `json:"mode"`
		}
		_ = json.Unmarshal(req.Body, &body)
		if strings.EqualFold(strings.TrimSpace(body.Mode), "prework_now") {
			if err := engine.TriggerPreworkBatchNow(); err != nil {
				return jsonResp(http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return jsonResp(http.StatusOK, map[string]any{"ok": true, "mode": "prework_now"})
		}
		if strings.TrimSpace(body.AuthID) == "" {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": "auth_id or mode=prework_now is required"})
		}
		res, err := engine.ManualWarmupAccount(engine.rootCtx, body.AuthID)
		if err != nil {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true, "result": res})
	}

	if method == http.MethodPost && matchesManagementSubpath(req.Path, "/warmup-account") {
		if engine == nil {
			return jsonResp(http.StatusServiceUnavailable, map[string]string{"error": "plugin not initialized"})
		}
		var body struct {
			AuthID string `json:"auth_id"`
			Paused bool   `json:"paused"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": "invalid request JSON"})
		}
		if strings.TrimSpace(body.AuthID) == "" {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": "auth_id is required"})
		}
		if err := engine.SetAccountWarmupPaused(body.AuthID, body.Paused); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true, "paused": body.Paused})
	}

	if method == http.MethodGet && isResourceShellPath(req.Path) {
		return cpasdk.ManagementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":            {"text/html; charset=utf-8"},
				"X-Content-Type-Options":  {"nosniff"},
				"Content-Security-Policy": {"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'"},
			},
			Body: []byte(dashboardHTML),
		}
	}

	return jsonResp(http.StatusNotFound, map[string]string{"error": "not found"})
}

func (e *GuardEngine) buildStatusResponse() statusResponse {
	var list cpasdk.HostAuthListResponse
	var hostErr string
	if e.call != nil {
		if err := e.call(cpasdk.MethodHostAuthList, struct{}{}, &list); err != nil {
			hostErr = err.Error()
		}
	}

	e.mu.Lock()
	rtCopy := make(map[string]AccountRuntimeState, len(e.runtime))
	for k, v := range e.runtime {
		if v != nil {
			rtCopy[k] = *v
		}
	}
	e.mu.Unlock()
	warmupMap := e.store.WarmupAccountsSnapshot()

	providers := make(map[string]int)
	skippedRuntime := 0
	accounts := make([]accountStatusItem, 0)

	// 1. ECPA ACP accounts from <core_base_dir>/acp/antigravity/accounts.json.
	acpRoot := e.discoverACPRoot(list.Files)
	var acpErr string
	var acpPool bool
	if acpRoot != "" {
		bridge := readACPBridgeConfig(acpRoot)
		acpPool = bridge.poolEnabled()
		reg, _, err := readACPRegistry(acpRoot)
		if err != nil {
			acpErr = err.Error()
		} else {
			for _, acc := range reg.Accounts {
				if !acc.isSaved() {
					continue
				}
				stateKey := acpAccountKey(acc.ID)
				item := accountStatusItem{
					AuthID:   stateKey,
					Source:   sourceECPAACP,
					FileName: "acp/" + acc.ID,
					Label:    acc.Label,
					Email:    acc.Email,
					Disabled: !acc.isEnabled(),
				}
				if rec, ok := e.store.GetDisabled(stateKey); ok {
					recCopy := rec
					item.ManagedDisabled = &recCopy
				}
				if rt, ok := rtCopy[stateKey]; ok {
					rtVal := rt
					item.Runtime = &rtVal
				}
				if aw, ok := warmupMap[stateKey]; ok {
					awVal := aw
					item.Warmup = &awVal
				}
				accounts = append(accounts, item)
			}
		}
	}

	// 2. CPA host auth files (agy-relay + native antigravity).
	for _, f := range list.Files {
		prov := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(f.Provider, f.Type)))
		if prov == "" {
			prov = "unknown"
		}
		providers[prov]++

		var source, stateKey string
		switch {
		case isAgyRelayProvider(prov):
			source = sourceAgyRelay
			stateKey = agyRelayAccountKey(f.ID)
		case isAntigravityProvider(prov):
			source = sourceNative
			stateKey = f.ID
		default:
			continue
		}

		if f.RuntimeOnly {
			skippedRuntime++
			continue
		}
		item := accountStatusItem{
			AuthID:    stateKey,
			Source:    source,
			AuthIndex: f.AuthIndex,
			FileName:  f.Name,
			Label:     f.Label,
			Email:     f.Email,
			Disabled:  f.Disabled,
		}
		if rec, ok := e.store.GetDisabled(stateKey); ok {
			recCopy := rec
			item.ManagedDisabled = &recCopy
		}
		if rt, ok := rtCopy[stateKey]; ok {
			rtVal := rt
			item.Runtime = &rtVal
		}
		if aw, ok := warmupMap[stateKey]; ok {
			awVal := aw
			item.Warmup = &awVal
		}
		accounts = append(accounts, item)
	}

	// Inspect agy CLI binary status (fast cached check) when ACP or AgyRelay accounts are present.
	var agyBin, agyVer, agyErr string
	if acpRoot != "" || providers["agy-relay"] > 0 || providers["cpa-agy-relay"] > 0 || e.cfg.AgyBinaryPath != "" {
		inspectCtx, cancel := context.WithTimeout(e.rootCtx, 5*time.Second)
		bin, ver, _, err := e.agy.inspect(inspectCtx, e.cfg.AgyBinaryPath)
		cancel()
		agyBin = bin
		agyVer = ver
		if err != nil {
			agyErr = err.Error()
		}
	}

	return statusResponse{
		PluginID:           pluginID,
		Version:            pluginVersion,
		Config:             e.cfg,
		Warmup:             e.buildWarmupStatusSummary(e.now()),
		HostError:          hostErr,
		ACPRoot:            acpRoot,
		ACPError:           acpErr,
		ACPPoolEnabled:     acpPool,
		AgyBinary:          agyBin,
		AgyVersion:         agyVer,
		AgyError:           agyErr,
		TotalAuthFiles:     len(list.Files),
		SkippedRuntimeOnly: skippedRuntime,
		ProvidersSummary:   providers,
		Accounts:           accounts,
		Events:             e.store.Events(),
	}
}

func jsonResp(status int, payload any) cpasdk.ManagementResponse {
	body, _ := json.Marshal(payload)
	return cpasdk.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           {"application/json; charset=utf-8"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: body,
	}
}

const dashboardHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>Antigravity Quota Guard</title>
<style>
  :root { color-scheme: light dark; --bg:#0f172a; --card:#1e293b; --fg:#f1f5f9; --muted:#94a3b8; --border:#334155; --ok:#22c55e; --warn:#f59e0b; --err:#ef4444; --btn:#3b82f6; --acp:#38bdf8; --relay:#a78bfa; }
  @media (prefers-color-scheme: light) { :root { --bg:#f8fafc; --card:#ffffff; --fg:#0f172a; --muted:#64748b; --border:#e2e8f0; --acp:#0284c7; --relay:#7c3aed; } }
  body { margin:0; padding:16px; font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:var(--bg); color:var(--fg); }
  .wrap { max-width:1180px; margin:0 auto; }
  h1 { font-size:20px; margin:0 0 6px; }
  h2 { font-size:15px; margin:0; }
  .sub { color:var(--muted); margin:0 0 12px; font-size:13px; }
  .bar { display:flex; gap:8px; flex-wrap:wrap; margin-bottom:10px; align-items:center; }
  .env { color:var(--muted); font-size:12px; margin-bottom:12px; display:flex; gap:12px; flex-wrap:wrap; }
  input, select, button { padding:6px 10px; border-radius:6px; border:1px solid var(--border); background:var(--card); color:var(--fg); font:inherit; }
  input[type="checkbox"] { width:16px; height:16px; padding:0; accent-color:var(--btn); cursor:pointer; }
  input[type="number"] { width:72px; }
  button { cursor:pointer; background:var(--btn); color:#fff; border-color:transparent; }
  button:disabled { opacity:.6; cursor:not-allowed; }
  button.sec { background:var(--card); color:var(--fg); border-color:var(--border); }
  .hidden { display:none !important; }
  .notice { padding:10px 12px; border-radius:8px; margin-bottom:12px; font-size:13px; border:1px solid var(--border); background:var(--card); }
  .notice.err { border-color:var(--err); color:var(--err); }
  .notice.ok { border-color:var(--ok); color:var(--ok); }
  .card { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px; margin-bottom:16px; overflow-x:auto; }
  .warmup-head { display:flex; justify-content:space-between; align-items:center; gap:12px; flex-wrap:wrap; margin-bottom:10px; }
  .switches { display:flex; gap:18px; flex-wrap:wrap; margin-bottom:10px; }
  .sw { display:inline-flex; align-items:center; gap:8px; font-weight:600; cursor:pointer; user-select:none; }
  .w-grid { display:flex; gap:10px; flex-wrap:wrap; align-items:flex-end; }
  .field { display:flex; flex-direction:column; gap:4px; font-size:12px; color:var(--muted); }
  .field input, .field select { font-size:13px; color:var(--fg); }
  table { width:100%; border-collapse:collapse; min-width:780px; }
  th, td { text-align:left; padding:8px; border-bottom:1px solid var(--border); vertical-align:top; }
  th { white-space:nowrap; font-size:13px; color:var(--muted); }
  .badge { display:inline-block; padding:2px 8px; border-radius:999px; font-size:12px; font-weight:600; white-space:nowrap; }
  .b-ok { background:rgba(34,197,94,.18); color:var(--ok); }
  .b-warn { background:rgba(245,158,11,.18); color:var(--warn); }
  .b-err { background:rgba(239,68,68,.18); color:var(--err); }
  .b-acp { background:rgba(56,189,248,.16); color:var(--acp); }
  .b-relay { background:rgba(167,139,250,.16); color:var(--relay); }
  .b-native { background:rgba(148,163,184,.16); color:var(--muted); }
  .muted { color:var(--muted); font-size:12px; }
  .ops { display:flex; gap:6px; flex-wrap:wrap; }
  .log { max-height:260px; overflow:auto; font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:12px; }
  .log div { padding:4px 0; border-bottom:1px dashed var(--border); word-break:break-word; }
</style>
</head>
<body>
<div class="wrap">
  <h1>Antigravity Quota Guard · 反重力额度守卫</h1>
  <p class="sub">支持 ECPA ACP · AgyRelay · 原生 OAuth ｜ 零空转 · 429/0-Token 触发确认 · Gemini 5h/周限额自动禁用与恢复 · 上班前 5h 与周限刷新自动预热</p>
  <form id="authForm" class="bar">
    <input id="key" class="hidden" type="password" placeholder="管理密钥 / Management key" autocomplete="off" />
    <button id="refreshBtn" type="submit">刷新 / Refresh</button>
    <button id="checkAllBtn" class="sec" type="button">初始化检测全部启用账号</button>
    <button id="toggleKeyBtn" class="sec" type="button">手动密钥</button>
    <button id="langBtn" class="sec" type="button">EN</button>
    <span id="meta" class="muted"></span>
  </form>
  <div id="envInfo" class="env"></div>
  <div id="notice" class="notice hidden"></div>

  <div id="warmupCard" class="card">
    <div class="warmup-head">
      <h2>自动预热控制 · Auto Warmup</h2>
      <span id="wSummary" class="muted"></span>
    </div>
    <div class="switches">
      <label class="sw"><input id="wPreworkEnabled" type="checkbox" />上班前 5h 自动预热</label>
      <label class="sw"><input id="wWeeklyEnabled" type="checkbox" />周限刷新自动预热</label>
    </div>
    <div class="w-grid">
      <label class="field">预热时间<input id="wTime" type="time" value="05:00" /></label>
      <label class="field">生效周期
        <select id="wDays">
          <option value="mon-fri">工作日 (周一至周五)</option>
          <option value="daily">每天</option>
          <option value="weekends">周末</option>
        </select>
      </label>
      <label class="field">上班预热账号数
        <select id="wMode">
          <option value="single">仅预热 1 个号</option>
          <option value="all">预热多个：全部参与号</option>
          <option value="count">预热多个：指定数量</option>
        </select>
      </label>
      <label id="wCountWrap" class="field hidden">指定数量<input id="wCount" type="number" min="1" max="50" value="2" /></label>
      <label class="field">多号错峰(分)<input id="wStagger" type="number" min="1" max="180" value="15" /></label>
      <label class="field">时区<input id="wTz" type="text" value="Asia/Shanghai" style="width:130px" /></label>
      <label class="field">指定模型(选填)<input id="wModel" type="text" placeholder="留空自动选 Gemini 轻量模型" style="width:200px" /></label>
      <button id="saveWarmupBtn" type="button">保存预热设置</button>
      <button id="runPreworkNowBtn" class="sec" type="button">按策略立即预热一次</button>
    </div>
  </div>

  <div class="card">
    <table>
      <thead><tr><th>来源 / Source</th><th>账号 / Account</th><th>状态 / Status</th><th>额度快照 / Quota</th><th>自动启用 / Re-enable</th><th>预热 / Warmup</th><th>操作 / Actions</th></tr></thead>
      <tbody id="rows"><tr><td colspan="7" class="muted">正在加载... / Loading...</td></tr></tbody>
    </table>
  </div>
  <div class="card">
    <div style="font-weight:600;margin-bottom:8px;">事件日志 / Audit Log</div>
    <div id="logs" class="log"></div>
  </div>
</div>
<script>
const I18N = {" | 周限额=": " | Weekly=", " | 已更新 ": " | Updated ", " | 活跃懒探测=": " | Lazy probe=", " | 监控池=": " | Pool=", " | 试运行": " | Dry run", " 个。": ".", " 个凭据": " credentials", " 个反重力账号。": " Antigravity accounts.", " 个，失败 ": ", failed ", " 个，跳过禁用 ": ", skipped (disabled) ", "5h重置: ": "5h reset: ", "ECPA ACP 目录: ": "ECPA ACP dir: ", "上次: ": "Last: ", "上班前预热已关闭": "Pre-work warmup off", "上班前预热已开启": "Pre-work warmup on", "下次上班预热: ": "Next pre-work warmup: ", "保存中...": "Saving...", "保存预热设置失败（HTTP ": "Failed to save warmup settings (HTTP ", "保存预热设置异常：": "Error saving warmup settings: ", "关": "Off", "开": "On", "刷新 / Refresh": "Refresh", "刷新中...": "Refreshing...", "加载状态失败：HTTP ": "Failed to load status: HTTP ", "单号检测": "Check", "参与预热": "Warmup on", "周: ": "Wk: ", "周重置: ": "Weekly reset: ", "周限刷新: ": "Weekly-reset warmup: ", "周限待预热队列: ": "Weekly warmup queue: ", "失败": "Failed", "尚未触发探测": "Not probed yet", "已处理周限: ": "Weekly handled: ", "已恢复该账号自动预热": "Auto warmup resumed for this account", "已提交预热批次，后台将按错峰策略依次执行": "Warmup batch submitted; accounts run in the background with staggering", "已暂停该账号自动预热": "Auto warmup paused for this account", "已暂停预热": "Warmup paused", "已跳过(运行中)": "Skipped (active)", "已连接并刷新成功（": "Connected and refreshed (", "恢复预热": "Resume warmup", "成功": "Succeeded", "手动禁用": "Manually disabled", "执行中...": "Working...", "批次进行中: ": "Batch running: ", "操作失败（HTTP ": "Action failed (HTTP ", "操作异常：": "Action error: ", "操作成功": "Done", "暂停预热": "Pause warmup", "暂无事件 / No events yet": "No events yet", "未发现 Antigravity 账号（CPA 共加载 ": "No Antigravity accounts found (CPA loaded ", "未发现（可在插件配置填 acp_root_dir）": "not found (set acp_root_dir in plugin config)", "检测于 ": "Checked ", "模型: ": "Model: ", "正常启用": "Enabled", "立即启用": "Enable now", "立即预热": "Warm up now", "网络请求失败：": "Network error: ", "自动禁用 (": "Auto-disabled (", "试运行": "Dry run", "错峰初始化检测完成：成功 ": "Staggered check finished: ok ", "需要管理密钥认证（HTTP ": "Management key required (HTTP ", "预热完成": "Warmup finished", "预热设置已保存并立即生效": "Warmup settings saved and applied", "额度耗尽": "Quota exhausted", "（单活账号）": " (single active account)", "（多账号池已开）": " (account pool on)", "），共检测到 ": "), detected ", "）：请在上方输入 CPA 管理密钥后点刷新。": "): enter the CPA management key above and refresh.", "Antigravity Quota Guard · 反重力额度守卫": "Antigravity Quota Guard", "支持 ECPA ACP · AgyRelay · 原生 OAuth ｜ 零空转 · 429/0-Token 触发确认 · Gemini 5h/周限额自动禁用与恢复 · 上班前 5h 与周限刷新自动预热": "ECPA ACP · AgyRelay · Native OAuth | zero idle polling · 429/0-token triggered confirmation · Gemini 5h/weekly auto disable & re-enable · pre-work 5h and weekly-reset auto warmup", "初始化检测全部启用账号": "Check all enabled accounts", "手动密钥": "Manual key", "自动预热控制 · Auto Warmup": "Auto Warmup", "上班前 5h 自动预热": "Pre-work 5h auto warmup", "周限刷新自动预热": "Weekly-reset auto warmup", "预热时间": "Warmup time", "生效周期": "Schedule", "工作日 (周一至周五)": "Weekdays (Mon-Fri)", "每天": "Every day", "周末": "Weekends", "上班预热账号数": "Accounts to warm up", "仅预热 1 个号": "Only 1 account", "预热多个：全部参与号": "Multiple: all participating", "预热多个：指定数量": "Multiple: fixed count", "指定数量": "Count", "多号错峰(分)": "Stagger (min)", "时区": "Timezone", "指定模型(选填)": "Model (optional)", "保存预热设置": "Save warmup settings", "按策略立即预热一次": "Run warmup per policy now", "来源 / Source": "Source", "账号 / Account": "Account", "状态 / Status": "Status", "额度快照 / Quota": "Quota", "自动启用 / Re-enable": "Re-enable", "预热 / Warmup": "Warmup", "操作 / Actions": "Actions", "正在加载... / Loading...": "Loading...", "事件日志 / Audit Log": "Audit Log", "管理密钥 / Management key": "Management key", "留空自动选 Gemini 轻量模型": "Leave empty to auto-pick a light Gemini model"};
const ACTIONS_EN = {auto_disabled:'Auto-disabled',auto_enabled:'Auto-enabled',manual_enabled:'Manually enabled',manual_enabled_detected:'Manual enable detected',startup_initialized:'Startup initialized',warmup_succeeded:'Warmup succeeded',warmup_failed:'Warmup failed',warmup_skipped_active:'Warmup skipped (5h active)',warmup_dry_run:'Warmup dry run',warmup_quota_exhausted:'Warmup hit quota',warmup_circuit_broken:'Warmup circuit broken',warmup_settings_updated:'Warmup settings updated',warmup_prework_scheduled:'Pre-work warmup scheduled',warmup_prework_completed:'Pre-work warmup completed',warmup_weekly_scheduled:'Weekly warmup scheduled',warmup_batch_triggered:'Warmup batch triggered',warmup_account_paused:'Account warmup paused',warmup_account_resumed:'Account warmup resumed',probe_failed:'Probe failed',auto_disable_failed:'Auto-disable failed',auto_enable_failed:'Auto-enable failed',dry_run_would_disable:'Dry run: would disable'};
let LANG = 'zh';
try { LANG = localStorage.getItem('aqg_lang') || ''; } catch (_) {}
if (LANG !== 'zh' && LANG !== 'en') LANG = (navigator.language || 'zh').toLowerCase().startsWith('zh') ? 'zh' : 'en';
function T(s) { return LANG === 'en' && I18N[s] !== undefined ? I18N[s] : s; }
function applyStaticI18n() {
  document.documentElement.lang = LANG === 'en' ? 'en' : 'zh-CN';
  const skip = ['rows','logs','envInfo','notice','meta','wSummary'];
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  const nodes = [];
  while (walker.nextNode()) nodes.push(walker.currentNode);
  nodes.forEach(n => {
    const p = n.parentElement;
    if (!p || p.closest('script') || skip.some(id => p.closest('#' + id))) return;
    if (n._zh === undefined) n._zh = n.nodeValue;
    const trimmed = n._zh.trim();
    if (!trimmed) return;
    const out = LANG === 'en' && I18N[trimmed] !== undefined ? I18N[trimmed] : trimmed;
    const lead = n._zh.match(/^\s*/)[0], trail = n._zh.match(/\s*$/)[0];
    n.nodeValue = out === trimmed ? n._zh : lead + out + trail;
  });
  document.querySelectorAll('[placeholder]').forEach(i => {
    if (i._zhPh === undefined) i._zhPh = i.getAttribute('placeholder');
    i.setAttribute('placeholder', T(i._zhPh));
  });
  const lb = document.getElementById('langBtn');
  if (lb) lb.textContent = LANG === 'en' ? '\u4e2d\u6587' : 'EN';
}
</script>
<script>
const API = '/v0/management/plugins/antigravity-quota-guard';
const keyInput = document.getElementById('key');
const refreshBtn = document.getElementById('refreshBtn');
const checkAllBtn = document.getElementById('checkAllBtn');
const toggleKeyBtn = document.getElementById('toggleKeyBtn');
const noticeEl = document.getElementById('notice');
const envEl = document.getElementById('envInfo');
const warmupCard = document.getElementById('warmupCard');
const wPreworkEnabled = document.getElementById('wPreworkEnabled');
const wWeeklyEnabled = document.getElementById('wWeeklyEnabled');
const wTime = document.getElementById('wTime');
const wDays = document.getElementById('wDays');
const wMode = document.getElementById('wMode');
const wCountWrap = document.getElementById('wCountWrap');
const wCount = document.getElementById('wCount');
const wStagger = document.getElementById('wStagger');
const wTz = document.getElementById('wTz');
const wModel = document.getElementById('wModel');
const wSummary = document.getElementById('wSummary');
const saveWarmupBtn = document.getElementById('saveWarmupBtn');
const runPreworkNowBtn = document.getElementById('runPreworkNowBtn');

function headers() {
  const k = keyInput.value.trim();
  const h = {'Content-Type': 'application/json'};
  if (k) h['Authorization'] = 'Bearer ' + k;
  return h;
}
function showNotice(text, kind) {
  if (!text) {
    noticeEl.className = 'notice hidden';
    noticeEl.textContent = '';
    return;
  }
  noticeEl.className = 'notice' + (kind ? ' ' + kind : '');
  noticeEl.textContent = text;
}
function el(tag, attrs, text) {
  const n = document.createElement(tag);
  if (attrs) Object.keys(attrs).forEach(k => {
    if (k === 'className') n.className = attrs[k];
    else n.setAttribute(k, attrs[k]);
  });
  if (text !== undefined) n.textContent = String(text);
  return n;
}
function sourceBadge(src) {
  if (src === 'ecpa-acp') return el('span', { className: 'badge b-acp' }, 'ECPA ACP');
  if (src === 'agy-relay') return el('span', { className: 'badge b-relay' }, 'AgyRelay');
  return el('span', { className: 'badge b-native' }, 'Native OAuth');
}
function validTime(iso) {
  return iso && !iso.startsWith('0001-01-01') && !iso.startsWith('1970-01-01');
}
function syncCountVisibility() {
  if (wMode.value === 'count') wCountWrap.classList.remove('hidden');
  else wCountWrap.classList.add('hidden');
}
function ensureSelectOption(sel, val) {
  if (!val) return;
  for (let i = 0; i < sel.options.length; i++) {
    if (sel.options[i].value === val) { sel.value = val; return; }
  }
  const opt = el('option', { value: val }, val);
  sel.appendChild(opt);
  sel.value = val;
}
function applyWarmupUI(w, force) {
  if (!w || !w.settings) return;
  const s = w.settings;
  const parts = [];
  if (w.next_prework_at) parts.push(T('下次上班预热: ') + w.next_prework_at);
  else parts.push(s.prework_enabled ? T('上班前预热已开启') : T('上班前预热已关闭'));
  parts.push(T('周限刷新: ') + (s.weekly_reset_enabled ? T('开') : T('关')));
  if (w.pending_count) parts.push(T('周限待预热队列: ') + w.pending_count);
  if (w.prework_batch && !w.prework_batch.completed) {
    parts.push(T('批次进行中: ') + w.prework_batch.satisfied + '/' + w.prework_batch.target_count);
  }
  wSummary.textContent = parts.join(' | ');

  if (!force && warmupCard.contains(document.activeElement)) return;
  wPreworkEnabled.checked = !!s.prework_enabled;
  wWeeklyEnabled.checked = !!s.weekly_reset_enabled;
  wTime.value = s.prework_time || '05:00';
  ensureSelectOption(wDays, s.prework_days || 'mon-fri');
  wMode.value = s.prework_mode || 'single';
  wCount.value = String(s.prework_count || 2);
  wStagger.value = String(s.stagger_minutes || 15);
  wTz.value = s.timezone || 'Asia/Shanghai';
  wModel.value = s.model || '';
  syncCountVisibility();
}
function readWarmupPayload() {
  return {
    prework_enabled: wPreworkEnabled.checked,
    weekly_reset_enabled: wWeeklyEnabled.checked,
    prework_time: (wTime.value || '05:00').trim(),
    prework_days: wDays.value,
    prework_mode: wMode.value,
    prework_count: Math.max(1, parseInt(wCount.value || '2', 10) || 2),
    stagger_minutes: Math.max(1, parseInt(wStagger.value || '15', 10) || 15),
    timezone: (wTz.value || 'Asia/Shanghai').trim(),
    model: wModel.value.trim()
  };
}
async function saveWarmupSettings(btn) {
  const orig = btn ? btn.textContent : '';
  if (btn) { btn.disabled = true; btn.textContent = T('保存中...'); }
  try {
    const r = await fetch(API + '/warmup-settings', {
      method: 'POST',
      headers: headers(),
      body: JSON.stringify(readWarmupPayload())
    });
    const text = await r.text();
    let data = {};
    try { data = JSON.parse(text); } catch (_) {}
    if (!r.ok) {
      showNotice(T('保存预热设置失败（HTTP ') + r.status + '）：' + (data.error || text), 'err');
    } else {
      showNotice(T('预热设置已保存并立即生效'), 'ok');
    }
    await load(false, true);
  } catch (err) {
    showNotice(T('保存预热设置异常：') + String(err), 'err');
  } finally {
    if (btn) { btn.disabled = false; btn.textContent = orig; }
  }
}
function warmupStatusLabel(s) {
  if (s === 'succeeded') return T('成功');
  if (s === 'skipped_active') return T('已跳过(运行中)');
  if (s === 'dry_run') return T('试运行');
  if (s === 'quota_exhausted') return T('额度耗尽');
  if (s === 'failed') return T('失败');
  return s || '';
}
async function load(manual, forceWarmupSync) {
  const tbody = document.getElementById('rows');
  const logs = document.getElementById('logs');
  refreshBtn.disabled = true;
  refreshBtn.textContent = T('刷新中...');
  try {
    const r = await fetch(API + '/status', { headers: headers() });
    tbody.textContent = '';
    logs.textContent = '';
    envEl.textContent = '';
    if (!r.ok) {
      if (r.status === 401 || r.status === 403) {
        keyInput.classList.remove('hidden');
        showNotice(T('需要管理密钥认证（HTTP ') + r.status + T('）：请在上方输入 CPA 管理密钥后点刷新。'), 'err');
      } else {
        showNotice(T('加载状态失败：HTTP ') + r.status, 'err');
      }
      const tr = el('tr');
      tr.appendChild(el('td', { colspan: '7', className: 'muted' }, 'HTTP ' + r.status));
      tbody.appendChild(tr);
      return;
    }
    const d = await r.json();
    const nowText = new Date().toLocaleTimeString();
    document.getElementById('meta').textContent =
      'v' + (d.version || '') +
      T(' | 监控池=') + d.config.watch_groups +
      T(' | 周限额=') + (d.config.disable_on_weekly_exhausted ? T('开') : T('关')) +
      T(' | 活跃懒探测=') + (d.config.active_lazy_probe ? T('开') : T('关')) +
      (d.config.dry_run ? T(' | 试运行') : '') +
      T(' | 已更新 ') + nowText;

    envEl.appendChild(el('span', null, T('ECPA ACP 目录: ') + (d.acp_root ? d.acp_root + (d.acp_pool_enabled ? T('（多账号池已开）') : T('（单活账号）')) : T('未发现（可在插件配置填 acp_root_dir）'))));
    if (d.agy_binary) {
      envEl.appendChild(el('span', null, 'agy CLI: ' + d.agy_binary + (d.agy_version ? ' (' + d.agy_version + ')' : '')));
    } else if (d.agy_error) {
      envEl.appendChild(el('span', null, 'agy CLI: ' + d.agy_error));
    }

    applyWarmupUI(d.warmup, !!forceWarmupSync);

    const errs = [d.host_error, d.acp_error, d.agy_error].filter(Boolean);
    if (errs.length) {
      showNotice(errs.join(' | '), 'err');
    } else if (manual) {
      showNotice(T('已连接并刷新成功（') + nowText + T('），共检测到 ') + (d.accounts ? d.accounts.length : 0) + T(' 个反重力账号。'), 'ok');
    } else if (!forceWarmupSync) {
      showNotice('');
    }

    if (!d.accounts || !d.accounts.length) {
      const tr = el('tr');
      const provs = d.providers_summary ? Object.keys(d.providers_summary).map(k => k + ':' + d.providers_summary[k]).join(', ') : '';
      const emptyMsg = T('未发现 Antigravity 账号（CPA 共加载 ') + (d.total_auth_files || 0) + T(' 个凭据') + (provs ? '：' + provs : '') + '）';
      tr.appendChild(el('td', { colspan: '7', className: 'muted' }, emptyMsg));
      tbody.appendChild(tr);
    } else {
      d.accounts.forEach(a => {
        const tr = el('tr');
        const tdSrc = el('td');
        tdSrc.appendChild(sourceBadge(a.source));
        tr.appendChild(tdSrc);

        const tdAcc = el('td');
        tdAcc.appendChild(el('div', null, a.email || a.label || a.file_name));
        const sub = [a.label && a.email && a.label !== a.email ? a.label : '', a.file_name].filter(Boolean).join(' · ');
        tdAcc.appendChild(el('div', { className: 'muted' }, sub));
        tr.appendChild(tdAcc);

        const tdSt = el('td');
        if (a.managed_disabled) {
          tdSt.appendChild(el('span', { className: 'badge b-warn' }, T('自动禁用 (') + a.managed_disabled.reason + ')'));
        } else if (a.disabled) {
          tdSt.appendChild(el('span', { className: 'badge b-err' }, T('手动禁用')));
        } else {
          tdSt.appendChild(el('span', { className: 'badge b-ok' }, T('正常启用')));
        }
        tr.appendChild(tdSt);

        const tdQ = el('td');
        const groups = a.runtime && a.runtime.snapshot && a.runtime.snapshot.groups;
        const g = groups && (groups.gemini || groups.claude_gpt);
        if (g) {
          const parts = [];
          if (g.five_hour) parts.push('5h: ' + g.five_hour.remaining_percent + '%');
          if (g.weekly) parts.push(T('周: ') + g.weekly.remaining_percent + '%');
          tdQ.appendChild(el('div', null, parts.join(' / ')));
          if (g.five_hour && validTime(g.five_hour.reset_at)) {
            tdQ.appendChild(el('div', { className: 'muted' }, T('5h重置: ') + new Date(g.five_hour.reset_at).toLocaleString()));
          }
          if (g.weekly && validTime(g.weekly.reset_at)) {
            tdQ.appendChild(el('div', { className: 'muted' }, T('周重置: ') + new Date(g.weekly.reset_at).toLocaleString()));
          }
          if (a.runtime && validTime(a.runtime.last_probe_at)) {
            tdQ.appendChild(el('div', { className: 'muted' }, T('检测于 ') + new Date(a.runtime.last_probe_at).toLocaleTimeString()));
          }
        } else {
          tdQ.appendChild(el('span', { className: 'muted' }, T('尚未触发探测')));
        }
        if (a.runtime && a.runtime.last_error) {
          tdQ.appendChild(el('div', { className: 'muted' }, a.runtime.last_error));
        }
        tr.appendChild(tdQ);

        tr.appendChild(el('td', null, a.managed_disabled ? new Date(a.managed_disabled.enable_at).toLocaleString() : '-'));

        const tdW = el('td');
        const paused = !!(a.warmup && a.warmup.paused);
        tdW.appendChild(el('span', { className: 'badge ' + (paused ? 'b-native' : 'b-ok') }, paused ? T('已暂停预热') : T('参与预热')));
        if (a.warmup && validTime(a.warmup.last_warmup_at)) {
          tdW.appendChild(el('div', { className: 'muted' },
            T('上次: ') + warmupStatusLabel(a.warmup.last_warmup_status) +
            ' (' + new Date(a.warmup.last_warmup_at).toLocaleTimeString() + ')'
          ));
          if (a.warmup.last_warmup_model) {
            tdW.appendChild(el('div', { className: 'muted' }, T('模型: ') + a.warmup.last_warmup_model));
          }
        }
        if (a.warmup && validTime(a.warmup.last_weekly_reset_at)) {
          tdW.appendChild(el('div', { className: 'muted' }, T('已处理周限: ') + new Date(a.warmup.last_weekly_reset_at).toLocaleDateString()));
        }
        tr.appendChild(tdW);

        const tdOp = el('td');
        const opsWrap = el('div', { className: 'ops' });
        if (a.managed_disabled || a.disabled) {
          const enBtn = el('button', { type: 'button' }, T('立即启用'));
          enBtn.addEventListener('click', () => postAction('/enable', { auth_id: a.auth_id }, enBtn));
          opsWrap.appendChild(enBtn);
        } else {
          const wmBtn = el('button', { type: 'button' }, T('立即预热'));
          wmBtn.addEventListener('click', () => postAction('/warmup', { auth_id: a.auth_id }, wmBtn));
          opsWrap.appendChild(wmBtn);
        }
        const tgBtn = el('button', { type: 'button', className: 'sec' }, paused ? T('恢复预热') : T('暂停预热'));
        tgBtn.addEventListener('click', () => postAction('/warmup-account', { auth_id: a.auth_id, paused: !paused }, tgBtn));
        opsWrap.appendChild(tgBtn);
        const chkBtn = el('button', { type: 'button', className: 'sec' }, T('单号检测'));
        chkBtn.addEventListener('click', () => postAction('/check', { auth_id: a.auth_id }, chkBtn));
        opsWrap.appendChild(chkBtn);
        tdOp.appendChild(opsWrap);
        tr.appendChild(tdOp);
        tbody.appendChild(tr);
      });
    }
    if (!d.events || !d.events.length) {
      logs.appendChild(el('div', { className: 'muted' }, T('暂无事件 / No events yet')));
    } else {
      d.events.forEach(e => {
        logs.appendChild(el('div', null, '[' + new Date(e.time).toLocaleString() + '] [' + (LANG === 'en' && ACTIONS_EN[e.action] ? ACTIONS_EN[e.action] : e.action) + '] ' + (e.email || e.auth_id || '') + ' - ' + e.message));
      });
    }
  } catch (err) {
    showNotice(T('网络请求失败：') + String(err), 'err');
  } finally {
    refreshBtn.disabled = false;
    refreshBtn.textContent = T('刷新 / Refresh');
  }
}
async function postAction(path, payload, btn) {
  const orig = btn.textContent;
  btn.disabled = true;
  btn.textContent = T('执行中...');
  try {
    const r = await fetch(API + path, { method: 'POST', headers: headers(), body: JSON.stringify(payload) });
    const text = await r.text();
    let data = {};
    try { data = JSON.parse(text); } catch (_) {}
    if (!r.ok) {
      showNotice(T('操作失败（HTTP ') + r.status + '）：' + (data.error || text), 'err');
    } else if (path === '/check-all' && data.summary) {
      showNotice(T('错峰初始化检测完成：成功 ') + data.summary.probed + T(' 个，失败 ') + data.summary.failed + T(' 个，跳过禁用 ') + data.summary.skipped + T(' 个。'), data.summary.failed ? 'err' : 'ok');
    } else if (path === '/warmup' && data.result) {
      showNotice(data.result.message || T('预热完成'), data.result.status === 'failed' || data.result.status === 'quota_exhausted' ? 'err' : 'ok');
    } else if (path === '/warmup' && data.mode === 'prework_now') {
      showNotice(T('已提交预热批次，后台将按错峰策略依次执行'), 'ok');
    } else if (path === '/warmup-account') {
      showNotice(data.paused ? T('已暂停该账号自动预热') : T('已恢复该账号自动预热'), 'ok');
    } else {
      showNotice(T('操作成功'), 'ok');
    }
    await load(false, false);
  } catch (err) {
    showNotice(T('操作异常：') + String(err), 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = orig;
  }
}
document.getElementById('authForm').addEventListener('submit', e => { e.preventDefault(); load(true, false); });
checkAllBtn.addEventListener('click', () => postAction('/check-all', {}, checkAllBtn));
toggleKeyBtn.addEventListener('click', () => { keyInput.classList.toggle('hidden'); if (!keyInput.classList.contains('hidden')) keyInput.focus(); });
wMode.addEventListener('change', () => { syncCountVisibility(); saveWarmupSettings(null); });
wDays.addEventListener('change', () => saveWarmupSettings(null));
wPreworkEnabled.addEventListener('change', () => saveWarmupSettings(null));
wWeeklyEnabled.addEventListener('change', () => saveWarmupSettings(null));
saveWarmupBtn.addEventListener('click', () => saveWarmupSettings(saveWarmupBtn));
runPreworkNowBtn.addEventListener('click', () => postAction('/warmup', { mode: 'prework_now' }, runPreworkNowBtn));
document.getElementById('langBtn').addEventListener('click', () => {
  LANG = LANG === 'en' ? 'zh' : 'en';
  try { localStorage.setItem('aqg_lang', LANG); } catch (_) {}
  applyStaticI18n();
  load(false, true);
});
applyStaticI18n();
load(false, true);
</script>
</body>
</html>`
