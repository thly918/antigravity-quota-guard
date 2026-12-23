package main

import (
	"encoding/json"
	"net/http"
	"strings"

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
				Path:        managementPrefix + "/enable",
				Description: "Manually re-enable an auto-disabled Antigravity credential.",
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
	AuthIndex       string                 `json:"auth_index"`
	FileName        string                 `json:"file_name"`
	Email           string                 `json:"email,omitempty"`
	Disabled        bool                   `json:"disabled"`
	ManagedDisabled *ManagedDisabledRecord `json:"managed_disabled,omitempty"`
	Runtime         *AccountRuntimeState   `json:"runtime,omitempty"`
}

type statusResponse struct {
	PluginID string              `json:"plugin_id"`
	Version  string              `json:"version"`
	Config   Config              `json:"config"`
	Accounts []accountStatusItem `json:"accounts"`
	Events   []AuditEvent        `json:"events"`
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
	_ = e.call(cpasdk.MethodHostAuthList, struct{}{}, &list)

	e.mu.Lock()
	rtCopy := make(map[string]AccountRuntimeState, len(e.runtime))
	for k, v := range e.runtime {
		if v != nil {
			rtCopy[k] = *v
		}
	}
	e.mu.Unlock()

	accounts := make([]accountStatusItem, 0)
	for _, f := range list.Files {
		if !isAntigravityProvider(firstNonEmptyStr(f.Provider, f.Type)) || f.RuntimeOnly {
			continue
		}
		item := accountStatusItem{
			AuthID:    f.ID,
			AuthIndex: f.AuthIndex,
			FileName:  f.Name,
			Email:     f.Email,
			Disabled:  f.Disabled,
		}
		if rec, ok := e.store.GetDisabled(f.ID); ok {
			recCopy := rec
			item.ManagedDisabled = &recCopy
		}
		if rt, ok := rtCopy[f.ID]; ok {
			rtVal := rt
			item.Runtime = &rtVal
		}
		accounts = append(accounts, item)
	}

	return statusResponse{
		PluginID: pluginID,
		Version:  pluginVersion,
		Config:   e.cfg,
		Accounts: accounts,
		Events:   e.store.Events(),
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
  :root { color-scheme: light dark; --bg:#0f172a; --card:#1e293b; --fg:#f1f5f9; --muted:#94a3b8; --border:#334155; --ok:#22c55e; --warn:#f59e0b; --err:#ef4444; --btn:#3b82f6; }
  @media (prefers-color-scheme: light) { :root { --bg:#f8fafc; --card:#ffffff; --fg:#0f172a; --muted:#64748b; --border:#e2e8f0; } }
  body { margin:0; padding:20px; font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:var(--bg); color:var(--fg); }
  .wrap { max-width:1040px; margin:0 auto; }
  h1 { font-size:20px; margin:0 0 6px; }
  .sub { color:var(--muted); margin:0 0 16px; }
  .bar { display:flex; gap:8px; flex-wrap:wrap; margin-bottom:16px; align-items:center; }
  input, button { padding:6px 12px; border-radius:6px; border:1px solid var(--border); background:var(--card); color:var(--fg); font:inherit; }
  button { cursor:pointer; background:var(--btn); color:#fff; border-color:transparent; }
  button.sec { background:var(--card); color:var(--fg); border-color:var(--border); }
  .card { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px; margin-bottom:16px; overflow-x:auto; }
  table { width:100%; border-collapse:collapse; }
  th, td { text-align:left; padding:8px; border-bottom:1px solid var(--border); vertical-align:top; }
  .badge { display:inline-block; padding:2px 8px; border-radius:999px; font-size:12px; font-weight:600; }
  .b-ok { background:rgba(34,197,94,.18); color:var(--ok); }
  .b-warn { background:rgba(245,158,11,.18); color:var(--warn); }
  .b-err { background:rgba(239,68,68,.18); color:var(--err); }
  .muted { color:var(--muted); font-size:12px; }
  .log { max-height:260px; overflow:auto; font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:12px; }
  .log div { padding:4px 0; border-bottom:1px dashed var(--border); word-break:break-word; }
</style>
</head>
<body>
<div class="wrap">
  <h1>Antigravity Quota Guard · 反重力额度守卫</h1>
  <p class="sub">Zero-idle · 429 event-driven confirmation · Gemini 5h &amp; weekly auto-disable · zero-network auto re-enable</p>
  <div class="bar">
    <input id="key" type="password" placeholder="Management key / 管理密钥" autocomplete="off" />
    <button id="refreshBtn" type="button">刷新 / Refresh</button>
    <span id="meta" class="muted"></span>
  </div>
  <div class="card">
    <table>
      <thead><tr><th>Account / 账号</th><th>Status / 状态</th><th>Quota Snapshot / 额度快照</th><th>Auto Re-enable / 自动启用</th><th>Actions / 操作</th></tr></thead>
      <tbody id="rows"><tr><td colspan="5" class="muted">Enter management key and click Refresh / 输入管理密钥后点击刷新</td></tr></tbody>
    </table>
  </div>
  <div class="card">
    <div style="font-weight:600;margin-bottom:8px;">Audit Log / 事件日志</div>
    <div id="logs" class="log"></div>
  </div>
</div>
<script>
const API = '/v0/management/plugins/antigravity-quota-guard';
function headers() {
  const k = document.getElementById('key').value.trim();
  const h = {'Content-Type': 'application/json'};
  if (k) h['Authorization'] = 'Bearer ' + k;
  return h;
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
async function load() {
  const tbody = document.getElementById('rows');
  const logs = document.getElementById('logs');
  const r = await fetch(API + '/status', { headers: headers() });
  tbody.textContent = '';
  logs.textContent = '';
  if (!r.ok) {
    const tr = el('tr');
    const td = el('td', { colspan: '5', className: 'muted' }, 'HTTP ' + r.status + ' — please enter your CPA management key / 请输入管理密钥');
    tr.appendChild(td);
    tbody.appendChild(tr);
    return;
  }
  const d = await r.json();
  document.getElementById('meta').textContent =
    'pool=' + d.config.watch_groups +
    ' | weekly=' + (d.config.disable_on_weekly_exhausted ? 'on' : 'off') +
    ' | lazy_probe=' + (d.config.active_lazy_probe ? 'on' : 'off') +
    (d.config.dry_run ? ' | DRY RUN' : '');
  if (!d.accounts || !d.accounts.length) {
    const tr = el('tr');
    tr.appendChild(el('td', { colspan: '5', className: 'muted' }, 'No Antigravity credentials found / 未发现反重力凭据'));
    tbody.appendChild(tr);
  } else {
    d.accounts.forEach(a => {
      const tr = el('tr');
      const tdAcc = el('td');
      tdAcc.appendChild(el('div', null, a.email || a.file_name));
      tdAcc.appendChild(el('div', { className: 'muted' }, a.file_name));
      tr.appendChild(tdAcc);

      const tdSt = el('td');
      if (a.managed_disabled) {
        tdSt.appendChild(el('span', { className: 'badge b-warn' }, 'Auto-disabled (' + a.managed_disabled.reason + ')'));
      } else if (a.disabled) {
        tdSt.appendChild(el('span', { className: 'badge b-err' }, 'Manually disabled'));
      } else {
        tdSt.appendChild(el('span', { className: 'badge b-ok' }, 'Active'));
      }
      tr.appendChild(tdSt);

      const tdQ = el('td');
      const g = a.runtime && a.runtime.snapshot && a.runtime.snapshot.groups && a.runtime.snapshot.groups.gemini;
      if (g) {
        const parts = [];
        if (g.five_hour) parts.push('5h: ' + g.five_hour.remaining_percent + '%');
        if (g.weekly) parts.push('weekly: ' + g.weekly.remaining_percent + '%');
        tdQ.appendChild(el('div', null, parts.join(' / ')));
      } else {
        tdQ.appendChild(el('span', { className: 'muted' }, 'Not probed yet'));
      }
      if (a.runtime && a.runtime.last_error) {
        tdQ.appendChild(el('div', { className: 'muted' }, a.runtime.last_error));
      }
      tr.appendChild(tdQ);

      tr.appendChild(el('td', null, a.managed_disabled ? new Date(a.managed_disabled.enable_at).toLocaleString() : '-'));

      const tdOp = el('td');
      if (a.managed_disabled) {
        const b = el('button', { type: 'button' }, 'Re-enable');
        b.addEventListener('click', () => postAction('/enable', { auth_id: a.auth_id }));
        tdOp.appendChild(b);
      } else if (!a.disabled) {
        const b = el('button', { type: 'button', className: 'sec' }, 'Probe once');
        b.addEventListener('click', () => postAction('/check', { auth_id: a.auth_id }));
        tdOp.appendChild(b);
      } else {
        tdOp.textContent = '-';
      }
      tr.appendChild(tdOp);
      tbody.appendChild(tr);
    });
  }
  if (!d.events || !d.events.length) {
    logs.appendChild(el('div', { className: 'muted' }, 'No events yet / 暂无事件'));
  } else {
    d.events.forEach(e => {
      logs.appendChild(el('div', null, '[' + new Date(e.time).toLocaleString() + '] [' + e.action + '] ' + (e.email || e.auth_id || '') + ' - ' + e.message));
    });
  }
}
async function postAction(path, payload) {
  await fetch(API + path, { method: 'POST', headers: headers(), body: JSON.stringify(payload) });
  await load();
}
document.getElementById('refreshBtn').addEventListener('click', load);
</script>
</body>
</html>`
