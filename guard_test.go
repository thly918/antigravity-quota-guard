package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"antigravity-quota-guard/cpasdk"
)

type fakeHost struct {
	mu                sync.Mutex
	files             map[string]cpasdk.HostAuthFileEntry
	rawJSON           map[string]json.RawMessage
	httpStatus        int
	httpBody          []byte
	httpCalls         int
	saveCalls         int
	resetCooldownCalls int
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		files:      make(map[string]cpasdk.HostAuthFileEntry),
		rawJSON:    make(map[string]json.RawMessage),
		httpStatus: http.StatusOK,
	}
}

func (f *fakeHost) addAccount(id, authIndex, name, email, token, project string, disabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[id] = cpasdk.HostAuthFileEntry{
		ID:        id,
		AuthIndex: authIndex,
		Name:      name,
		Type:      "antigravity",
		Provider:  "antigravity",
		Email:     email,
		ProjectID: project,
		Disabled:  disabled,
	}
	raw, _ := json.Marshal(map[string]any{
		"type":          "antigravity",
		"email":         email,
		"access_token":  token,
		"refresh_token": "rt-keep-me",
		"project_id":    project,
		"priority":      10,
		"disabled":      disabled,
	})
	f.rawJSON[authIndex] = raw
}

func (f *fakeHost) call(method string, request any, result any) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch method {
	case cpasdk.MethodHostAuthList:
		out := cpasdk.HostAuthListResponse{}
		for _, entry := range f.files {
			out.Files = append(out.Files, entry)
		}
		return assignJSON(out, result)

	case cpasdk.MethodHostAuthGet:
		var req cpasdk.HostAuthGetRequest
		_ = assignJSON(request, &req)
		raw := f.rawJSON[req.AuthIndex]
		var name string
		for _, entry := range f.files {
			if entry.AuthIndex == req.AuthIndex {
				name = entry.Name
				break
			}
		}
		return assignJSON(cpasdk.HostAuthGetResponse{
			AuthIndex: req.AuthIndex,
			Name:      name,
			JSON:      raw,
		}, result)

	case cpasdk.MethodHostAuthSave:
		var req cpasdk.HostAuthSaveRequest
		_ = assignJSON(request, &req)
		f.saveCalls++
		var doc map[string]any
		_ = json.Unmarshal(req.JSON, &doc)
		dis, _ := doc["disabled"].(bool)
		for id, entry := range f.files {
			if entry.Name == req.Name {
				entry.Disabled = dis
				f.files[id] = entry
				f.rawJSON[entry.AuthIndex] = req.JSON
				break
			}
		}
		return assignJSON(cpasdk.HostAuthSaveResponse{Name: req.Name}, result)

	case cpasdk.MethodHostRoutingResetCooldown:
		f.resetCooldownCalls++
		return nil

	case cpasdk.MethodHostHTTPOperationOpen:
		return assignJSON(map[string]string{"operation_id": "op-1"}, result)

	case cpasdk.MethodHostHTTPCancel, cpasdk.MethodHostLog:
		return nil

	case cpasdk.MethodHostHTTPDo:
		f.httpCalls++
		return assignJSON(cpasdk.HTTPResponse{
			StatusCode: f.httpStatus,
			Body:       f.httpBody,
		}, result)
	}
	return nil
}

func assignJSON(src any, dst any) error {
	if dst == nil {
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func TestFiveHourExhaustionDisableAndAutoEnable(t *testing.T) {
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(5 * time.Hour)

	host := newFakeHost()
	host.addAccount("ag-1", "idx-1", "ag-1.json", "u1@example.com", "tok-1", "proj-1", false)
	host.httpBody, _ = json.Marshal(map[string]any{
		"groups": []any{
			map[string]any{
				"displayName": "Gemini Models",
				"buckets": []any{
					map[string]any{"displayName": "Five Hour Limit Remaining", "remainingFraction": 0.0, "resetTime": resetAt.Format(time.RFC3339)},
					map[string]any{"displayName": "Weekly Limit Remaining", "remainingFraction": 0.6, "resetTime": now.Add(72 * time.Hour).Format(time.RFC3339)},
				},
			},
		},
	})

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	cfg.EnableBufferSeconds = 15

	curTime := now
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return curTime })

	if _, err := eng.ProbeOne(context.Background(), "ag-1", "idx-1", "429"); err != nil {
		t.Fatalf("ProbeOne failed: %v", err)
	}

	if !host.files["ag-1"].Disabled {
		t.Fatalf("expected account to be disabled after 5h exhaustion")
	}
	// Verify other fields in auth JSON were preserved.
	var savedDoc map[string]any
	_ = json.Unmarshal(host.rawJSON["idx-1"], &savedDoc)
	if savedDoc["refresh_token"] != "rt-keep-me" || savedDoc["priority"].(float64) != 10 {
		t.Fatalf("expected auth JSON fields to be preserved, got %v", savedDoc)
	}

	// Before reset + buffer: stays disabled with 0 HTTP calls.
	httpBefore := host.httpCalls
	curTime = resetAt.Add(5 * time.Second)
	eng.ReconcileDueEnabled(context.Background())
	if !host.files["ag-1"].Disabled {
		t.Fatalf("expected account to remain disabled before buffer elapses")
	}

	// After reset + buffer: re-enabled with 0 HTTP calls + cooldown reset.
	curTime = resetAt.Add(20 * time.Second)
	eng.ReconcileDueEnabled(context.Background())
	if host.files["ag-1"].Disabled {
		t.Fatalf("expected account to be re-enabled after reset+buffer")
	}
	if host.httpCalls != httpBefore {
		t.Fatalf("expected 0 HTTP calls during auto-enable, got %d", host.httpCalls-httpBefore)
	}
	if host.resetCooldownCalls != 1 {
		t.Fatalf("expected reset_cooldown to be called once, got %d", host.resetCooldownCalls)
	}
}

func TestWeeklyExhaustedOverridesFiveHourFull(t *testing.T) {
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	weeklyReset := now.Add(48 * time.Hour)

	host := newFakeHost()
	host.addAccount("ag-w", "idx-w", "ag-w.json", "w@example.com", "tok-w", "proj-w", false)
	host.httpBody, _ = json.Marshal(map[string]any{
		"groups": []any{
			map[string]any{
				"displayName": "Gemini Models",
				"buckets": []any{
					// Real Antigravity behavior: 5h reports 1.0 even when weekly is 0.
					map[string]any{"displayName": "Five Hour Limit Remaining", "remainingFraction": 1.0, "resetTime": now.Add(5 * time.Hour).Format(time.RFC3339)},
					map[string]any{"displayName": "Weekly Limit Remaining", "remainingFraction": 0.0, "resetTime": weeklyReset.Format(time.RFC3339)},
				},
			},
		},
	})

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return now })

	if _, err := eng.ProbeOne(context.Background(), "ag-w", "idx-w", "429"); err != nil {
		t.Fatalf("ProbeOne failed: %v", err)
	}
	if !host.files["ag-w"].Disabled {
		t.Fatalf("expected account to be disabled when weekly quota is exhausted")
	}
	rec, ok := eng.store.GetDisabled("ag-w")
	if !ok || rec.Reason != "weekly" || !rec.ResetAt.Equal(weeklyReset) {
		t.Fatalf("unexpected managed disabled record: %+v (ok=%v)", rec, ok)
	}
}

func TestIgnoresClaudePoolByDefault(t *testing.T) {
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	host := newFakeHost()
	host.addAccount("ag-c", "idx-c", "ag-c.json", "c@example.com", "tok-c", "proj-c", false)
	host.httpBody, _ = json.Marshal(map[string]any{
		"groups": []any{
			map[string]any{
				"displayName": "Claude and GPT Models",
				"buckets": []any{
					map[string]any{"displayName": "Five Hour Limit Remaining", "remainingFraction": 0.0, "resetTime": now.Add(5 * time.Hour).Format(time.RFC3339)},
				},
			},
			map[string]any{
				"displayName": "Gemini Models",
				"buckets": []any{
					map[string]any{"displayName": "Five Hour Limit Remaining", "remainingFraction": 0.8, "resetTime": now.Add(5 * time.Hour).Format(time.RFC3339)},
				},
			},
		},
	})

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return now })

	// Claude model 429 should not even match watch_groups=gemini.
	if eng.modelMatchesWatchGroups("claude-sonnet-4-5") {
		t.Fatalf("expected claude model to be ignored when watch_groups=gemini")
	}
	if !eng.modelMatchesWatchGroups("gemini-2.5-pro") {
		t.Fatalf("expected gemini model to match when watch_groups=gemini")
	}

	// Even if probed, Claude=0% & Gemini=80% must NOT disable the account.
	if _, err := eng.ProbeOne(context.Background(), "ag-c", "idx-c", "429"); err != nil {
		t.Fatalf("ProbeOne failed: %v", err)
	}
	if host.files["ag-c"].Disabled {
		t.Fatalf("expected account NOT to be disabled when only Claude pool is exhausted")
	}
}

func TestManualDisabledAccountIsNeverAutoEnabled(t *testing.T) {
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	host := newFakeHost()
	host.addAccount("ag-manual", "idx-m", "ag-manual.json", "m@example.com", "tok-m", "proj-m", true)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return now })

	eng.ReconcileDueEnabled(context.Background())
	if !host.files["ag-manual"].Disabled {
		t.Fatalf("manually disabled account must never be auto-enabled")
	}
}

func TestValidationRequiredCircuitBreaker(t *testing.T) {
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	host := newFakeHost()
	host.addAccount("ag-v", "idx-v", "ag-v.json", "v@example.com", "tok-v", "proj-v", false)
	host.httpStatus = http.StatusForbidden
	host.httpBody = []byte(`{"error":{"message":"verify","details":[{"reason":"VALIDATION_REQUIRED"}]}}`)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return now })

	_, err := eng.ProbeOne(context.Background(), "ag-v", "idx-v", "429")
	if err == nil {
		t.Fatalf("expected validation error")
	}
	if host.files["ag-v"].Disabled {
		t.Fatalf("probe error must not disable account")
	}
	if !eng.runtime["ag-v"].CircuitBroken {
		t.Fatalf("expected circuit breaker to trip on VALIDATION_REQUIRED")
	}
}

func TestRestartRecoveryFromPersistedState(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(5 * time.Hour)

	host := newFakeHost()
	host.addAccount("ag-r", "idx-r", "ag-r.json", "r@example.com", "tok-r", "proj-r", false)
	host.httpBody, _ = json.Marshal(map[string]any{
		"groups": []any{
			map[string]any{
				"displayName": "Gemini Models",
				"buckets": []any{
					map[string]any{"displayName": "Five Hour Limit Remaining", "remainingFraction": 0.0, "resetTime": resetAt.Format(time.RFC3339)},
				},
			},
		},
	})

	cfg := defaultConfig()
	cfg.StateFile = statePath
	cfg.EnableBufferSeconds = 10

	eng1 := NewGuardEngine(cfg, host.call, func() time.Time { return now })
	if _, err := eng1.ProbeOne(context.Background(), "ag-r", "idx-r", "429"); err != nil {
		t.Fatalf("ProbeOne failed: %v", err)
	}
	if !host.files["ag-r"].Disabled {
		t.Fatalf("expected disabled after exhaustion")
	}

	// Simulate CPA restart after resetAt + buffer.
	afterReset := resetAt.Add(30 * time.Second)
	eng2 := NewGuardEngine(cfg, host.call, func() time.Time { return afterReset })
	eng2.ReconcileDueEnabled(context.Background())
	if host.files["ag-r"].Disabled {
		t.Fatalf("expected restarted engine to re-enable due account from persisted state")
	}
}

func TestWireDispatchContracts(t *testing.T) {
	reg, err := dispatch(cpasdk.MethodPluginRegister, []byte(`{"schema_version":16}`))
	if err != nil {
		t.Fatalf("plugin.register failed: %v", err)
	}
	defer shutdownEngine()

	rawReg, _ := json.Marshal(reg)
	var decoded map[string]any
	if err := json.Unmarshal(rawReg, &decoded); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	if decoded["schema_version"].(float64) != float64(cpasdk.SchemaVersion) {
		t.Fatalf("unexpected schema_version: %v", decoded["schema_version"])
	}
	meta := decoded["metadata"].(map[string]any)
	if meta["Name"] != "Antigravity Quota Guard" || meta["GitHubRepository"] != pluginRepoURL {
		t.Fatalf("unexpected metadata wire keys: %v", meta)
	}
	fields := meta["ConfigFields"].([]any)
	if len(fields) == 0 {
		t.Fatalf("expected ConfigFields to be populated")
	}

	// Verify flat UsageRecord unmarshaling works as CPA sends it.
	flatUsage := []byte(`{"Provider":"antigravity","Model":"gemini-2.5-pro","AuthID":"a1","AuthIndex":"i1","Failed":true,"Failure":{"StatusCode":429}}`)
	if _, err := dispatch(cpasdk.MethodUsageHandle, flatUsage); err != nil {
		t.Fatalf("usage.handle failed: %v", err)
	}

	// Verify management.register wire format.
	mgmt, err := dispatch(cpasdk.MethodManagementRegister, nil)
	if err != nil {
		t.Fatalf("management.register failed: %v", err)
	}
	rawMgmt, _ := json.Marshal(mgmt)
	var mgmtDecoded map[string]any
	_ = json.Unmarshal(rawMgmt, &mgmtDecoded)
	if len(mgmtDecoded["routes"].([]any)) != 4 || len(mgmtDecoded["resources"].([]any)) != 1 {
		t.Fatalf("unexpected management registration: %s", string(rawMgmt))
	}
}

func TestConfigDescriptionsHaveNoHTMLChars(t *testing.T) {
	for _, f := range configFields() {
		if strings.ContainsAny(f.Description, "<>&") {
			t.Fatalf("config field %q description contains HTML-escaped chars: %q", f.Name, f.Description)
		}
	}
}

func TestStatusResponseDiagnosticsAndHostError(t *testing.T) {
	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")

	// 1. Host error is surfaced rather than silently swallowed.
	engErr := NewGuardEngine(cfg, func(method string, _ any, _ any) error {
		if method == cpasdk.MethodHostAuthList {
			return errors.New("host list boom")
		}
		return nil
	}, nil)
	stErr := engErr.buildStatusResponse()
	if stErr.HostError != "host list boom" {
		t.Fatalf("expected HostError to be surfaced, got %q", stErr.HostError)
	}

	// 2. Provider summary & runtime_only count are reported cleanly.
	host := newFakeHost()
	host.addAccount("ag-1", "idx-1", "ag-1.json", "u1@example.com", "tok", "proj", false)
	host.files["codex-1"] = cpasdk.HostAuthFileEntry{ID: "codex-1", Name: "c1.json", Provider: "codex"}
	host.files["ag-rt"] = cpasdk.HostAuthFileEntry{ID: "ag-rt", Name: "rt.json", Provider: "antigravity", RuntimeOnly: true}
	eng := NewGuardEngine(cfg, host.call, nil)
	st := eng.buildStatusResponse()
	if st.TotalAuthFiles != 3 || st.SkippedRuntimeOnly != 1 || len(st.Accounts) != 1 {
		t.Fatalf("unexpected status summary: total=%d skipped=%d accounts=%d", st.TotalAuthFiles, st.SkippedRuntimeOnly, len(st.Accounts))
	}
	if st.ProvidersSummary["codex"] != 1 || st.ProvidersSummary["antigravity"] != 2 {
		t.Fatalf("unexpected providers summary: %+v", st.ProvidersSummary)
	}
}

func TestParseAgyUsageSnapshotAndArgs(t *testing.T) {
	if args, err := agyQuotaCommandArgs("1.5.25\n"); err != nil || len(args) != 2 || args[0] != "usage" {
		t.Fatalf("unexpected args for 1.5.25: %v %v", args, err)
	}
	if args, err := agyQuotaCommandArgs("1.5.21"); err != nil || len(args) != 4 || args[1] != "/usage" {
		t.Fatalf("unexpected args for 1.5.21: %v %v", args, err)
	}
	if _, err := agyQuotaCommandArgs("1.1.10"); err == nil {
		t.Fatalf("expected error for agy 1.1.10")
	}

	raw := []byte(`{
  "status": "SUCCESS",
  "command": {
    "name": "usage",
    "data": {
      "groups": [
        {
          "name": "Gemini Models",
          "buckets": [
            {"id": "gemini-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.925, "reset_time": "2099-11-21T06:20:27Z"},
            {"id": "gemini-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.0, "reset_time": "2099-11-15T19:16:01Z"}
          ]
        },
        {
          "name": "Claude and GPT models",
          "buckets": [
            {"id": "3p-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0, "reset_time": "2099-11-19T02:31:24Z"},
            {"id": "3p-5h", "name": "Five Hour Limit Remaining", "window": "5h", "disabled": true, "remaining_fraction": 1}
          ]
        }
      ]
    }
  }
}`)
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	snap, err := parseAgyUsageSnapshot(raw, now)
	if err != nil {
		t.Fatalf("parseAgyUsageSnapshot failed: %v", err)
	}
	g := snap.Groups["gemini"]
	if g.FiveHour == nil || g.FiveHour.RemainingPercent != 0 || g.Weekly == nil || g.Weekly.RemainingPercent != 92.5 {
		t.Fatalf("unexpected gemini group: %+v", g)
	}
	c := snap.Groups["claude_gpt"]
	if c.FiveHour != nil {
		t.Fatalf("disabled 5h bucket should be skipped, got %+v", c.FiveHour)
	}
	if c.Weekly == nil || c.Weekly.RemainingPercent != 0 {
		t.Fatalf("expected claude_gpt weekly=0, got %+v", c.Weekly)
	}
}

func writeFakeAgyScript(t *testing.T, dir, usageJSON, counterFile string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture runs on unix")
	}
	jsonPath := filepath.Join(dir, "usage-out.json")
	if err := os.WriteFile(jsonPath, []byte(usageJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "agy")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo \"1.5.25\"; exit 0; fi\n" +
		"if [ -n \"" + counterFile + "\" ]; then echo 1 >> \"" + counterFile + "\"; fi\n" +
		"cat \"" + jsonPath + "\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

func TestECPAACPDisableAndZeroNetworkAutoEnable(t *testing.T) {
	tmp := t.TempDir()
	acpRoot := filepath.Join(tmp, "acp", "antigravity")
	isoHome := filepath.Join(acpRoot, "accounts", "0123456789abcdef0123456789abcdef", "isolated-home")
	if err := os.MkdirAll(filepath.Join(isoHome, "workspace"), 0o700); err != nil {
		t.Fatal(err)
	}
	accountsJSON := `{
  "active": "0123456789abcdef0123456789abcdef",
  "accounts": [
    {
      "id": "0123456789abcdef0123456789abcdef",
      "label": "Account 1",
      "email": "acp1@example.com",
      "saved": true,
      "isolated": true,
      "enabled": true,
      "priority": 2,
      "weight": 5,
      "maxConcurrency": 3,
      "proxyUrl": "direct"
    },
    {
      "id": "fedcba9876543210fedcba9876543210",
      "label": "Manual Off",
      "email": "manual@example.com",
      "saved": true,
      "isolated": true,
      "enabled": false,
      "priority": 0,
      "weight": 1,
      "maxConcurrency": 1
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(acpRoot, "accounts.json"), []byte(accountsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acpRoot, "bridge.json"), []byte(`{"enabled":true,"accountPool":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(5 * time.Hour)
	usageOut := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":0,"reset_time":"` + resetAt.Format(time.RFC3339) + `"},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.5,"reset_time":"` + now.Add(72*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	counterFile := filepath.Join(tmp, "calls.log")
	agyBin := writeFakeAgyScript(t, tmp, usageOut, counterFile)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.ACPRootDir = acpRoot
	cfg.AgyBinaryPath = agyBin
	cfg.EnableBufferSeconds = 20

	curTime := now
	host := newFakeHost()
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return curTime })

	// Status should list both saved ACP accounts.
	st := eng.buildStatusResponse()
	if st.ACPRoot != acpRoot || !st.ACPPoolEnabled || len(st.Accounts) != 2 {
		t.Fatalf("unexpected ACP status: root=%q pool=%v accounts=%d", st.ACPRoot, st.ACPPoolEnabled, len(st.Accounts))
	}

	// Probe account 1 -> should disable it in accounts.json while preserving fields.
	if _, err := eng.ProbeACPAccount(context.Background(), "0123456789abcdef0123456789abcdef", "429"); err != nil {
		t.Fatalf("ProbeACPAccount failed: %v", err)
	}
	reg, _, err := readACPRegistry(acpRoot)
	if err != nil {
		t.Fatalf("readACPRegistry failed: %v", err)
	}
	if reg.Accounts[0].isEnabled() {
		t.Fatalf("expected ACP account 1 to be disabled")
	}
	if reg.Accounts[0].Priority != 2 || reg.Accounts[0].Weight != 5 || reg.Accounts[0].MaxConcurrency != 3 || reg.Accounts[0].ProxyURL != "direct" {
		t.Fatalf("expected ACP account fields to be preserved, got %+v", reg.Accounts[0])
	}
	if reg.Accounts[1].isEnabled() {
		t.Fatalf("manually disabled ACP account must stay disabled")
	}

	// Reconcile after reset + buffer -> re-enables account 1 with zero extra agy calls, manual stays off.
	callsBefore, _ := os.ReadFile(counterFile)
	curTime = resetAt.Add(30 * time.Second)
	eng.ReconcileDueEnabled(context.Background())
	callsAfter, _ := os.ReadFile(counterFile)
	if len(callsAfter) != len(callsBefore) {
		t.Fatalf("expected zero agy calls during ACP auto re-enable")
	}
	reg, _, err = readACPRegistry(acpRoot)
	if err != nil {
		t.Fatalf("readACPRegistry after enable failed: %v", err)
	}
	if !reg.Accounts[0].isEnabled() {
		t.Fatalf("expected ACP account 1 to be re-enabled after reset+buffer")
	}
	if reg.Accounts[1].isEnabled() {
		t.Fatalf("manually disabled ACP account must NEVER be auto-enabled")
	}
}

func TestAgyRelayProbeDisableAndReenable(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "relay-home")
	if err := os.MkdirAll(relayHome, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	weeklyReset := now.Add(48 * time.Hour)
	usageOut := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":1.0,"disabled":true},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0,"reset_time":"` + weeklyReset.Format(time.RFC3339) + `"}]}]}}}`
	agyBin := writeFakeAgyScript(t, tmp, usageOut, "")

	host := newFakeHost()
	host.files["relay-1"] = cpasdk.HostAuthFileEntry{
		ID:        "relay-1",
		AuthIndex: "idx-relay-1",
		Name:      "agy-relay-u1.json",
		Type:      "agy-relay",
		Provider:  "agy-relay",
		Email:     "relay1@example.com",
		Disabled:  false,
	}
	raw, _ := json.Marshal(map[string]any{
		"type":     "agy-relay",
		"email":    "relay1@example.com",
		"home":     relayHome,
		"disabled": false,
	})
	host.rawJSON["idx-relay-1"] = raw

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	cfg.EnableBufferSeconds = 10

	curTime := now
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return curTime })

	if _, err := eng.ProbeOne(context.Background(), agyRelayAccountKey("relay-1"), "idx-relay-1", "429"); err != nil {
		t.Fatalf("ProbeOne agy-relay failed: %v", err)
	}
	if !host.files["relay-1"].Disabled {
		t.Fatalf("expected agy-relay credential to be disabled on weekly exhaustion")
	}

	curTime = weeklyReset.Add(15 * time.Second)
	eng.ReconcileDueEnabled(context.Background())
	if host.files["relay-1"].Disabled {
		t.Fatalf("expected agy-relay credential to be re-enabled after weekly reset")
	}
}

func TestZeroToken200TriggersProbeAndAutoDisablesAgyRelay(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "relay-home")
	if err := os.MkdirAll(relayHome, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 25, 1, 11, 9, 0, time.UTC)
	resetAt := now.Add(4*time.Hour + 25*time.Minute)
	usageOut := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":0,"reset_time":"` + resetAt.Format(time.RFC3339) + `"},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.737,"reset_time":"` + now.Add(48*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	agyBin := writeFakeAgyScript(t, tmp, usageOut, "")

	host := newFakeHost()
	host.files["agy-relay-gongzhu2b@gmail.com.json"] = cpasdk.HostAuthFileEntry{
		ID:        "agy-relay-gongzhu2b@gmail.com.json",
		AuthIndex: "4c4b55951c7442bb",
		Name:      "agy-relay-gongzhu2b@gmail.com.json",
		Type:      "agy-relay",
		Provider:  "agy-relay",
		Email:     "gongzhu2b@gmail.com",
		Disabled:  false,
	}
	raw, _ := json.Marshal(map[string]any{
		"type":     "agy-relay",
		"email":    "gongzhu2b@gmail.com",
		"home":     relayHome,
		"disabled": false,
	})
	host.rawJSON["4c4b55951c7442bb"] = raw

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin

	eng := NewGuardEngine(cfg, host.call, func() time.Time { return now })
	eng.Start()
	defer eng.Stop()

	// Exact real-world failure shape from cpa-agy-relay when agy returns
	// "Individual quota reached. Please upgrade your subscription... Resets in 4h9m19s."
	// as 200 OK assistant text with 0 tokens.
	genTrue := true
	eng.HandleUsage(cpasdk.UsageRecord{
		Provider:  "agy-relay",
		Model:     "agy-relay/gemini-4-neon",
		AuthIndex: "4c4b55951c7442bb",
		Generate:  &genTrue,
		Failed:    false,
		Failure:   cpasdk.UsageFailure{StatusCode: 200},
		Detail:    cpasdk.UsageDetail{InputTokens: 0, OutputTokens: 0, TotalTokens: 0},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		host.mu.Lock()
		dis := host.files["agy-relay-gongzhu2b@gmail.com.json"].Disabled
		host.mu.Unlock()
		if dis {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	host.mu.Lock()
	dis := host.files["agy-relay-gongzhu2b@gmail.com.json"].Disabled
	host.mu.Unlock()
	if !dis {
		t.Fatalf("expected 0-token 200 OK agy-relay turn to trigger probe and auto-disable")
	}
}

func TestZeroTokenNonGenerationSkipped(t *testing.T) {
	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	eng := NewGuardEngine(cfg, newFakeHost().call, nil)

	genFalse := false
	eng.HandleUsage(cpasdk.UsageRecord{
		Provider:  "agy-relay",
		Model:     "agy-relay/gemini-4-neon",
		AuthIndex: "idx-1",
		Generate:  &genFalse,
		Failed:    false,
		Detail:    cpasdk.UsageDetail{},
	})
	if len(eng.probeCh) != 0 {
		t.Fatalf("expected Generate=false (count_tokens) not to enqueue probe")
	}
}

func TestQuotaErrorBodyAndLimitHeadersTrigger(t *testing.T) {
	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	eng := NewGuardEngine(cfg, newFakeHost().call, func() time.Time { return now })

	// 1. Non-429 error body containing quota message should trigger probe.
	eng.HandleUsage(cpasdk.UsageRecord{
		Provider:  "agy-relay",
		Model:     "agy-relay/gemini-4-neon",
		AuthID:    "acc-err",
		Failed:    true,
		Failure:   cpasdk.UsageFailure{StatusCode: 502, Body: "Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 4h9m19s."},
	})
	select {
	case task := <-eng.probeCh:
		if task.trigger != "error_quota" {
			t.Fatalf("expected trigger=error_quota, got %q", task.trigger)
		}
	default:
		t.Fatalf("expected error_quota task to be enqueued")
	}

	// 2. X-AGY-Limit-5h-Remaining: 0.0% header should trigger probe even with non-zero tokens.
	eng.HandleUsage(cpasdk.UsageRecord{
		Provider: "agy-relay",
		Model:    "agy-relay/gemini-4-neon",
		AuthID:   "acc-hdr",
		Failed:   false,
		Detail:   cpasdk.UsageDetail{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
		ResponseHeaders: http.Header{
			"X-Agy-Limit-Group":        {"Gemini Models"},
			"X-Agy-Limit-5h-Remaining": {"0.0%"},
		},
	})
	select {
	case task := <-eng.probeCh:
		if task.trigger != "limit_header" {
			t.Fatalf("expected trigger=limit_header, got %q", task.trigger)
		}
	default:
		t.Fatalf("expected limit_header task to be enqueued")
	}
}

func TestStartupInitializationAndStatePersistence(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "nested", "state.json")
	now := time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC)

	host := newFakeHost()
	host.addAccount("ag-init", "idx-init", "ag-init.json", "init@example.com", "tok", "proj", false)
	host.httpBody, _ = json.Marshal(map[string]any{
		"groups": []any{
			map[string]any{
				"displayName": "Gemini Models",
				"buckets": []any{
					map[string]any{"displayName": "Five Hour Limit Remaining", "remainingFraction": 0.85, "resetTime": now.Add(4 * time.Hour).Format(time.RFC3339)},
				},
			},
		},
	})

	cfg := defaultConfig()
	cfg.StateFile = statePath
	cfg.ProbeOnStartup = true

	eng1 := NewGuardEngine(cfg, host.call, func() time.Time { return now })
	eng1.Start()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := eng1.buildStatusResponse()
		if len(st.Accounts) == 1 && st.Accounts[0].Runtime != nil && st.Accounts[0].Runtime.Snapshot != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	eng1.Stop()

	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("expected state file to be created on startup: %v", err)
	}

	// Restart into a new engine: persisted snapshot and startup event must survive.
	eng2 := NewGuardEngine(cfg, host.call, func() time.Time { return now.Add(time.Minute) })
	st2 := eng2.buildStatusResponse()
	if len(st2.Accounts) != 1 || st2.Accounts[0].Runtime == nil || st2.Accounts[0].Runtime.Snapshot == nil {
		t.Fatalf("expected persisted runtime snapshot to hydrate after restart")
	}
	if st2.Accounts[0].Runtime.Snapshot.Groups["gemini"].FiveHour.RemainingPercent != 85 {
		t.Fatalf("unexpected hydrated 5h percent: %+v", st2.Accounts[0].Runtime.Snapshot.Groups["gemini"].FiveHour)
	}
	hasInitEvent := false
	for _, ev := range st2.Events {
		if ev.Action == "startup_initialized" {
			hasInitEvent = true
			break
		}
	}
	if !hasInitEvent {
		t.Fatalf("expected startup_initialized audit event to be persisted, got %+v", st2.Events)
	}
}

func TestManualEnableAndManualProbeForManuallyDisabledAccount(t *testing.T) {
	tmp := t.TempDir()
	relayHome := filepath.Join(tmp, "relay-home")
	if err := os.MkdirAll(relayHome, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC)
	usageOut := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":1.0,"reset_time":"` + now.Add(5*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	agyBin := writeFakeAgyScript(t, tmp, usageOut, "")

	host := newFakeHost()
	host.files["relay-manual"] = cpasdk.HostAuthFileEntry{
		ID:        "relay-manual",
		AuthIndex: "idx-rm",
		Name:      "agy-relay-manual.json",
		Type:      "agy-relay",
		Provider:  "agy-relay",
		Email:     "manual@example.com",
		Disabled:  true, // Manually disabled outside plugin
	}
	raw, _ := json.Marshal(map[string]any{
		"type":     "agy-relay",
		"email":    "manual@example.com",
		"home":     relayHome,
		"disabled": true,
	})
	host.rawJSON["idx-rm"] = raw

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	eng := NewGuardEngine(cfg, host.call, func() time.Time { return now })

	// 1. Manual probe on a manually disabled account refreshes quota without altering disabled state.
	snap, err := eng.ProbeOne(context.Background(), agyRelayAccountKey("relay-manual"), "idx-rm", "manual")
	if err != nil || snap == nil {
		t.Fatalf("expected manual probe on disabled account to succeed, got snap=%v err=%v", snap, err)
	}
	if !host.files["relay-manual"].Disabled {
		t.Fatalf("manual probe must not auto-enable a manually disabled account")
	}

	// 2. ManualEnable from plugin dashboard re-enables the manually disabled account and resets cooldown.
	if err := eng.ManualEnable(context.Background(), agyRelayAccountKey("relay-manual")); err != nil {
		t.Fatalf("ManualEnable failed for manually disabled account: %v", err)
	}
	if host.files["relay-manual"].Disabled {
		t.Fatalf("expected manually disabled account to be re-enabled via plugin ManualEnable")
	}
	if host.resetCooldownCalls != 1 {
		t.Fatalf("expected reset_cooldown to be called, got %d", host.resetCooldownCalls)
	}
}
