package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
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
	if len(mgmtDecoded["routes"].([]any)) != 3 || len(mgmtDecoded["resources"].([]any)) != 1 {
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
