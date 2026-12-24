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
	PluginID           string              `json:"plugin_id"`
	Version            string              `json:"version"`
	Config             Config              `json:"config"`
	HostError          string              `json:"host_error,omitempty"`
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
	var hostErr string
	if err := e.call(cpasdk.MethodHostAuthList, struct{}{}, &list); err != nil {
		hostErr = err.Error()
	}

	e.mu.Lock()
	rtCopy := make(map[string]AccountRuntimeState, len(e.runtime))
	for k, v := range e.runtime {
		if v != nil {
			rtCopy[k] = *v
		}
	}
	e.mu.Unlock()

	providers := make(map[string]int)
	skippedRuntime := 0
	accounts := make([]accountStatusItem, 0)
	for _, f := range list.Files {
		prov := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(f.Provider, f.Type)))
		if prov == "" {
			prov = "unknown"
		}
		providers[prov]++
		if !isAntigravityProvider(prov) {
			continue
		}
		if f.RuntimeOnly {
			skippedRuntime++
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
		PluginID:           pluginID,
		Version:            pluginVersion,
		Config:             e.cfg,
		HostError:          hostErr,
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
  :root { color-scheme: light dark; --bg:#0f172a; --card:#1e293b; --fg:#f1f5f9; --muted:#94a3b8; --border:#334155; --ok:#22c55e; --warn:#f59e0b; --err:#ef4444; --btn:#3b82f6; }
  @media (prefers-color-scheme: light) { :root { --bg:#f8fafc; --card:#ffffff; --fg:#0f172a; --muted:#64748b; --border:#e2e8f0; } }
  body { margin:0; padding:16px; font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:var(--bg); color:var(--fg); }
  .wrap { max-width:1040px; margin:0 auto; }
  h1 { font-size:20px; margin:0 0 6px; }
  .sub { color:var(--muted); margin:0 0 14px; font-size:13px; }
  .bar { display:flex; gap:8px; flex-wrap:wrap; margin-bottom:10px; align-items:center; }
  input, button { padding:6px 12px; border-radius:6px; border:1px solid var(--border); background:var(--card); color:var(--fg); font:inherit; }
  button { cursor:pointer; background:var(--btn); color:#fff; border-color:transparent; }
  button:disabled { opacity:.6; cursor:not-allowed; }
  button.sec { background:var(--card); color:var(--fg); border-color:var(--border); }
  .hidden { display:none; }
  .notice { padding:10px 12px; border-radius:8px; margin-bottom:12px; font-size:13px; border:1px solid var(--border); background:var(--card); }
  .notice.err { border-color:var(--err); color:var(--err); }
  .notice.ok { border-color:var(--ok); color:var(--ok); }
  .card { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:14px; margin-bottom:16px; overflow-x:auto; }
  table { width:100%; border-collapse:collapse; min-width:560px; }
  th, td { text-align:left; padding:8px; border-bottom:1px solid var(--border); vertical-align:top; }
  th { white-space:nowrap; font-size:13px; color:var(--muted); }
  .badge { display:inline-block; padding:2px 8px; border-radius:999px; font-size:12px; font-weight:600; white-space:nowrap; }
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
  <p class="sub">零空转 · 纯 429 触发单次确认 · Gemini 5h/周限额自动禁用 · 到点零请求自动启用</p>
  <form id="authForm" class="bar">
    <input id="key" class="hidden" type="password" placeholder="管理密钥 / Management key" autocomplete="off" />
    <button id="refreshBtn" type="submit">刷新 / Refresh</button>
    <button id="toggleKeyBtn" class="sec" type="button">手动密钥</button>
    <span id="meta" class="muted"></span>
  </form>
  <div id="notice" class="notice hidden"></div>
  <div class="card">
    <table>
      <thead><tr><th>账号 / Account</th><th>状态 / Status</th><th>额度快照 / Quota</th><th>自动启用 / Re-enable</th><th>操作 / Actions</th></tr></thead>
      <tbody id="rows"><tr><td colspan="5" class="muted">正在加载... / Loading...</td></tr></tbody>
    </table>
  </div>
  <div class="card">
    <div style="font-weight:600;margin-bottom:8px;">事件日志 / Audit Log</div>
    <div id="logs" class="log"></div>
  </div>
</div>
<script>
const API = '/v0/management/plugins/antigravity-quota-guard';
const keyInput = document.getElementById('key');
const refreshBtn = document.getElementById('refreshBtn');
const toggleKeyBtn = document.getElementById('toggleKeyBtn');
const noticeEl = document.getElementById('notice');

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
async function load(manual) {
  const tbody = document.getElementById('rows');
  const logs = document.getElementById('logs');
  refreshBtn.disabled = true;
  refreshBtn.textContent = '刷新中...';
  try {
    const r = await fetch(API + '/status', { headers: headers() });
    tbody.textContent = '';
    logs.textContent = '';
    if (!r.ok) {
      if (r.status === 401 || r.status === 403) {
        keyInput.classList.remove('hidden');
        showNotice('需要管理密钥认证（HTTP ' + r.status + '）：请在上方输入 CPA 管理密钥后点刷新。', 'err');
      } else {
        showNotice('加载状态失败：HTTP ' + r.status, 'err');
      }
      const tr = el('tr');
      tr.appendChild(el('td', { colspan: '5', className: 'muted' }, 'HTTP ' + r.status));
      tbody.appendChild(tr);
      return;
    }
    const d = await r.json();
    const nowText = new Date().toLocaleTimeString();
    document.getElementById('meta').textContent =
      'v' + (d.version || '') +
      ' | 监控池=' + d.config.watch_groups +
      ' | 周限额=' + (d.config.disable_on_weekly_exhausted ? '开' : '关') +
      ' | 活跃懒探测=' + (d.config.active_lazy_probe ? '开' : '关') +
      (d.config.dry_run ? ' | 试运行' : '') +
      ' | 已更新 ' + nowText;

    if (d.host_error) {
      showNotice('读取 CPA 凭据列表失败（host.auth.list）：' + d.host_error, 'err');
    } else if (manual) {
      showNotice('已连接并刷新成功（' + nowText + '），共检测到 ' + (d.accounts ? d.accounts.length : 0) + ' 个反重力凭据。', 'ok');
    } else {
      showNotice('');
    }

    if (!d.accounts || !d.accounts.length) {
      const tr = el('tr');
      let emptyMsg = '未发现 Antigravity 凭据';
      if (d.host_error) {
        emptyMsg = '读取凭据列表出错：' + d.host_error;
      } else {
        const provs = d.providers_summary ? Object.keys(d.providers_summary).map(k => k + ':' + d.providers_summary[k]).join(', ') : '';
        emptyMsg += '（CPA 共加载 ' + (d.total_auth_files || 0) + ' 个凭据' + (provs ? '：' + provs : '') + (d.skipped_runtime_only ? '，其中 ' + d.skipped_runtime_only + ' 个为 runtime_only 虚拟凭据' : '') + '）';
      }
      tr.appendChild(el('td', { colspan: '5', className: 'muted' }, emptyMsg));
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
          tdSt.appendChild(el('span', { className: 'badge b-warn' }, '自动禁用 (' + a.managed_disabled.reason + ')'));
        } else if (a.disabled) {
          tdSt.appendChild(el('span', { className: 'badge b-err' }, '手动禁用'));
        } else {
          tdSt.appendChild(el('span', { className: 'badge b-ok' }, '正常启用'));
        }
        tr.appendChild(tdSt);

        const tdQ = el('td');
        const groups = a.runtime && a.runtime.snapshot && a.runtime.snapshot.groups;
        const g = groups && (groups.gemini || groups.claude_gpt);
        if (g) {
          const parts = [];
          if (g.five_hour) parts.push('5h: ' + g.five_hour.remaining_percent + '%');
          if (g.weekly) parts.push('周: ' + g.weekly.remaining_percent + '%');
          tdQ.appendChild(el('div', null, parts.join(' / ')));
        } else {
          tdQ.appendChild(el('span', { className: 'muted' }, '尚未触发探测'));
        }
        if (a.runtime && a.runtime.last_error) {
          tdQ.appendChild(el('div', { className: 'muted' }, a.runtime.last_error));
        }
        tr.appendChild(tdQ);

        tr.appendChild(el('td', null, a.managed_disabled ? new Date(a.managed_disabled.enable_at).toLocaleString() : '-'));

        const tdOp = el('td');
        if (a.managed_disabled) {
          const b = el('button', { type: 'button' }, '立即启用');
          b.addEventListener('click', () => postAction('/enable', { auth_id: a.auth_id }, b));
          tdOp.appendChild(b);
        } else if (!a.disabled) {
          const b = el('button', { type: 'button', className: 'sec' }, '单号检测');
          b.addEventListener('click', () => postAction('/check', { auth_id: a.auth_id }, b));
          tdOp.appendChild(b);
        } else {
          tdOp.textContent = '-';
        }
        tr.appendChild(tdOp);
        tbody.appendChild(tr);
      });
    }
    if (!d.events || !d.events.length) {
      logs.appendChild(el('div', { className: 'muted' }, '暂无事件 / No events yet'));
    } else {
      d.events.forEach(e => {
        logs.appendChild(el('div', null, '[' + new Date(e.time).toLocaleString() + '] [' + e.action + '] ' + (e.email || e.auth_id || '') + ' - ' + e.message));
      });
    }
  } catch (err) {
    showNotice('网络请求失败：' + String(err), 'err');
  } finally {
    refreshBtn.disabled = false;
    refreshBtn.textContent = '刷新 / Refresh';
  }
}
async function postAction(path, payload, btn) {
  const orig = btn.textContent;
  btn.disabled = true;
  btn.textContent = '执行中...';
  try {
    const r = await fetch(API + path, { method: 'POST', headers: headers(), body: JSON.stringify(payload) });
    const text = await r.text();
    let data = {};
    try { data = JSON.parse(text); } catch (_) {}
    if (!r.ok) {
      showNotice('操作失败（HTTP ' + r.status + '）：' + (data.error || text), 'err');
    } else {
      showNotice('操作成功', 'ok');
    }
    await load(false);
  } catch (err) {
    showNotice('操作异常：' + String(err), 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = orig;
  }
}
document.getElementById('authForm').addEventListener('submit', e => { e.preventDefault(); load(true); });
toggleKeyBtn.addEventListener('click', () => { keyInput.classList.toggle('hidden'); if (!keyInput.classList.contains('hidden')) keyInput.focus(); });
load(false);
</script>
</body>
</html>`
