package main

import (
	"context"
	"encoding/json"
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

type warmupFakeHost struct {
	fakeHost
	mu2          sync.Mutex
	catalog      []cpasdk.HostModelCatalogEntry
	modelReqs    []cpasdk.HostModelExecutionRequest
	modelRespFn  func(req cpasdk.HostModelExecutionRequest) cpasdk.HostModelExecutionResponse
	modelCallErr error
}

func newWarmupFakeHost() *warmupFakeHost {
	return &warmupFakeHost{
		fakeHost: *newFakeHost(),
		catalog: []cpasdk.HostModelCatalogEntry{
			{ID: "agy-relay/gemini-2.5-pro", OwnedBy: "google-antigravity-cli"},
			{ID: "agy-relay/gemini-3-flash", OwnedBy: "google-antigravity-cli"},
			{ID: "agy-relay/claude-sonnet-4-5", OwnedBy: "google-antigravity-cli"},
		},
		modelRespFn: func(req cpasdk.HostModelExecutionRequest) cpasdk.HostModelExecutionResponse {
			body, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{"content": "Detailed explanation paragraph covering Go connection pooling and concurrency safety..."}},
				},
				"usage": map[string]int64{
					"prompt_tokens":     80,
					"completion_tokens": 650,
					"total_tokens":      730,
				},
			})
			return cpasdk.HostModelExecutionResponse{StatusCode: http.StatusOK, Body: body}
		},
	}
}

func (h *warmupFakeHost) addAgyRelay(id, authIndex, email, home string, disabled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	name := id + ".json"
	h.files[id] = cpasdk.HostAuthFileEntry{
		ID:        id,
		AuthIndex: authIndex,
		Name:      name,
		Type:      "agy-relay",
		Provider:  "agy-relay",
		Email:     email,
		Disabled:  disabled,
	}
	raw, _ := json.Marshal(map[string]any{
		"type":     "agy-relay",
		"email":    email,
		"home":     home,
		"disabled": disabled,
	})
	h.rawJSON[authIndex] = raw
}

func (h *warmupFakeHost) call(method string, request any, result any) error {
	switch method {
	case cpasdk.MethodHostModelCatalog:
		return assignJSON(cpasdk.HostModelCatalogResponse{Models: h.catalog}, result)
	case cpasdk.MethodHostModelExecute:
		var req cpasdk.HostModelExecutionRequest
		_ = assignJSON(request, &req)
		h.mu2.Lock()
		h.modelReqs = append(h.modelReqs, req)
		err := h.modelCallErr
		fn := h.modelRespFn
		h.mu2.Unlock()
		if err != nil {
			return err
		}
		return assignJSON(fn(req), result)
	default:
		return h.fakeHost.call(method, request, result)
	}
}

func (h *warmupFakeHost) executedModels() []cpasdk.HostModelExecutionRequest {
	h.mu2.Lock()
	defer h.mu2.Unlock()
	out := make([]cpasdk.HostModelExecutionRequest, len(h.modelReqs))
	copy(out, h.modelReqs)
	return out
}

func writeFakeAgyWarmupScript(t *testing.T, dir, usageFile, modelsOut, warmupRespJSON, argsLog string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture runs on unix")
	}
	modelsPath := filepath.Join(dir, "models.txt")
	if err := os.WriteFile(modelsPath, []byte(modelsOut), 0o600); err != nil {
		t.Fatal(err)
	}
	respPath := filepath.Join(dir, "warmup-resp.json")
	if err := os.WriteFile(respPath, []byte(warmupRespJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "agy")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo \"1.5.25\"; exit 0; fi\n" +
		"if [ \"$1\" = \"models\" ]; then cat \"" + modelsPath + "\"; exit 0; fi\n" +
		"if [ \"$1\" = \"usage\" ]; then cat \"" + usageFile + "\"; exit 0; fi\n" +
		"if [ -n \"" + argsLog + "\" ]; then echo \"$*\" >> \"" + argsLog + "\"; fi\n" +
		"cat \"" + respPath + "\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

func fastTestEngine(cfg Config, call hostCaller, nowFn func() time.Time) *GuardEngine {
	eng := NewGuardEngine(cfg, call, nowFn)
	eng.postWarmupDelay = 0
	eng.maxJitterDur = 0
	eng.retryStepDur = 0
	return eng
}

func TestWarmupDefaultsAndConfigValidation(t *testing.T) {
	cfg := defaultConfig()
	if cfg.WarmupPreworkTime != "05:00" || cfg.WarmupTimezone != "Asia/Shanghai" || cfg.WarmupPreworkDays != "mon-fri" || cfg.WarmupPreworkMode != "single" {
		t.Fatalf("unexpected warmup defaults: %+v", cfg)
	}
	if cfg.WarmupPreworkEnabled || cfg.WarmupWeeklyResetEnabled {
		t.Fatalf("expected warmup toggles to default to false")
	}
	for _, bad := range []string{
		"warmup_prework_time: '25:00'\n",
		"warmup_prework_mode: invalid\n",
		"warmup_prework_days: funday\n",
		"warmup_timezone: Not/AZone\n",
		"warmup_prework_count: 99\n",
		"warmup_stagger_minutes: 0\n",
	} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Fatalf("expected parseConfig error for %q", bad)
		}
	}
	for _, f := range configFields() {
		if strings.ContainsAny(f.Description, "<>&") {
			t.Fatalf("config field %q description contains HTML chars: %q", f.Name, f.Description)
		}
	}
}

func TestPreworkSingleModePinsAuthAndRefreshesSnapshot(t *testing.T) {
	tmp := t.TempDir()
	// 2026-12-28 is Monday. 05:00 Asia/Shanghai == 2026-12-27 21:00 UTC.
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 28, 5, 0, 5, 0, loc).UTC()

	usageFile := filepath.Join(tmp, "usage.json")
	unstartedUsage := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","disabled":true,"remaining_fraction":1},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.8,"reset_time":"` + now.Add(72*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	if err := os.WriteFile(usageFile, []byte(unstartedUsage), 0o600); err != nil {
		t.Fatal(err)
	}
	agyBin := writeFakeAgyWarmupScript(t, tmp, usageFile, "gemini-3-flash\n", `{}`, "")

	host := newWarmupFakeHost()
	host.addAgyRelay("r1", "idx-1", "a1@example.com", filepath.Join(tmp, "h1"), false)
	host.addAgyRelay("r2", "idx-2", "a2@example.com", filepath.Join(tmp, "h2"), false)
	host.addAgyRelay("r3", "idx-3", "a3@example.com", filepath.Join(tmp, "h3"), false)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	cfg.WarmupPreworkEnabled = true
	cfg.WarmupPreworkMode = "single"

	eng := fastTestEngine(cfg, host.call, func() time.Time { return now })
	eng.evaluateWarmupSchedules(nil)
	eng.StepWarmup(context.Background())

	reqs := host.executedModels()
	if len(reqs) != 1 {
		t.Fatalf("expected exactly 1 model execution in single mode, got %d", len(reqs))
	}
	if reqs[0].AuthID != "r1" || reqs[0].ForcedProvider != "agy-relay" {
		t.Fatalf("expected pinned r1 agy-relay request, got auth_id=%q provider=%q", reqs[0].AuthID, reqs[0].ForcedProvider)
	}
	if reqs[0].Model != "agy-relay/gemini-3-flash" {
		t.Fatalf("expected flash model to be ranked first, got %q", reqs[0].Model)
	}

	batch := eng.store.GetPreworkBatch()
	if batch == nil || !batch.Completed || batch.Satisfied != 1 {
		t.Fatalf("expected completed single batch, got %+v", batch)
	}
	// Verify post-warmup probe ran and persisted snapshot.
	rt := eng.getRuntimeCopy(agyRelayAccountKey("r1"))
	if rt == nil || rt.Snapshot == nil || rt.LastTrigger != "warmup_postcheck" {
		t.Fatalf("expected warmup_postcheck snapshot persisted, got %+v", rt)
	}
}

func TestPreworkSmartSkipActiveFiveHourWindow(t *testing.T) {
	tmp := t.TempDir()
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 28, 5, 0, 10, 0, loc).UTC()

	usageFile := filepath.Join(tmp, "usage.json")
	activeUsage := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":0.82,"reset_time":"` + now.Add(2*time.Hour).Format(time.RFC3339) + `"},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.75,"reset_time":"` + now.Add(72*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	if err := os.WriteFile(usageFile, []byte(activeUsage), 0o600); err != nil {
		t.Fatal(err)
	}
	agyBin := writeFakeAgyWarmupScript(t, tmp, usageFile, "gemini-3-flash\n", `{}`, "")

	host := newWarmupFakeHost()
	host.addAgyRelay("r1", "idx-1", "a1@example.com", filepath.Join(tmp, "h1"), false)
	host.addAgyRelay("r2", "idx-2", "a2@example.com", filepath.Join(tmp, "h2"), false)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	cfg.WarmupPreworkEnabled = true
	cfg.WarmupPreworkMode = "single"

	eng := fastTestEngine(cfg, host.call, func() time.Time { return now })
	eng.evaluateWarmupSchedules(nil)
	eng.StepWarmup(context.Background())

	if got := len(host.executedModels()); got != 0 {
		t.Fatalf("expected Smart Skip to issue 0 warmup model calls, got %d", got)
	}
	aw := eng.store.GetAccountWarmup(agyRelayAccountKey("r1"))
	if aw.LastWarmupStatus != "skipped_active" {
		t.Fatalf("expected skipped_active status, got %+v", aw)
	}
}

func TestPreworkFallbackOnExhaustedCandidate(t *testing.T) {
	tmp := t.TempDir()
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 28, 5, 0, 10, 0, loc).UTC()

	// Create two homes; agy reads $HOME to serve different quota per account.
	h1 := filepath.Join(tmp, "h1")
	h2 := filepath.Join(tmp, "h2")
	_ = os.MkdirAll(h1, 0o700)
	_ = os.MkdirAll(h2, 0o700)
	_ = os.WriteFile(filepath.Join(h1, "usage.json"), []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":0,"reset_time":"`+now.Add(4*time.Hour).Format(time.RFC3339)+`"}]}]}}}`), 0o600)
	_ = os.WriteFile(filepath.Join(h2, "usage.json"), []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","disabled":true,"remaining_fraction":1},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.9,"reset_time":"`+now.Add(72*time.Hour).Format(time.RFC3339)+`"}]}]}}}`), 0o600)

	agyBin := filepath.Join(tmp, "agy")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"1.5.25\"; exit 0; fi\nif [ \"$1\" = \"usage\" ]; then cat \"$HOME/usage.json\"; exit 0; fi\n"
	if err := os.WriteFile(agyBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	host := newWarmupFakeHost()
	host.addAgyRelay("r1", "idx-1", "a1@example.com", h1, false)
	host.addAgyRelay("r2", "idx-2", "a2@example.com", h2, false)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	cfg.WarmupPreworkEnabled = true
	cfg.WarmupPreworkMode = "single"

	eng := fastTestEngine(cfg, host.call, func() time.Time { return now })
	eng.evaluateWarmupSchedules(nil)
	eng.StepWarmup(context.Background()) // r1 exhausted -> disabled by guard
	eng.StepWarmup(context.Background()) // r2 warmed!

	if !host.files["r1"].Disabled {
		t.Fatalf("expected exhausted candidate r1 to be auto-disabled")
	}
	reqs := host.executedModels()
	if len(reqs) != 1 || reqs[0].AuthID != "r2" {
		t.Fatalf("expected fallback warmup on r2, got %+v", reqs)
	}
}

func TestPreworkCountAndAllModesWithStaggerAndPausedExclusion(t *testing.T) {
	tmp := t.TempDir()
	loc, _ := time.LoadLocation("Asia/Shanghai")
	cur := time.Date(2026, 12, 28, 5, 0, 0, 0, loc).UTC()

	usageFile := filepath.Join(tmp, "usage.json")
	unstarted := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","disabled":true,"remaining_fraction":1},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.9,"reset_time":"` + cur.Add(72*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	_ = os.WriteFile(usageFile, []byte(unstarted), 0o600)
	agyBin := writeFakeAgyWarmupScript(t, tmp, usageFile, "gemini-3-flash\n", `{}`, "")

	host := newWarmupFakeHost()
	host.addAgyRelay("r1", "idx-1", "a1@example.com", filepath.Join(tmp, "h1"), false)
	host.addAgyRelay("r2", "idx-2", "a2@example.com", filepath.Join(tmp, "h2"), false)
	host.addAgyRelay("r3", "idx-3", "a3@example.com", filepath.Join(tmp, "h3"), false)
	host.addAgyRelay("r-paused", "idx-4", "paused@example.com", filepath.Join(tmp, "h4"), false)
	host.addAgyRelay("r-manual-off", "idx-5", "off@example.com", filepath.Join(tmp, "h5"), true)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	cfg.WarmupPreworkEnabled = true
	cfg.WarmupPreworkMode = "count"
	cfg.WarmupPreworkCount = 2
	cfg.WarmupStaggerMinutes = 15

	eng := fastTestEngine(cfg, host.call, func() time.Time { return cur })
	if err := eng.SetAccountWarmupPaused(agyRelayAccountKey("r-paused"), true); err != nil {
		t.Fatal(err)
	}

	eng.evaluateWarmupSchedules(nil)
	eng.StepWarmup(context.Background())
	if len(host.executedModels()) != 1 {
		t.Fatalf("expected 1st slot warmed")
	}
	// Before 15m stagger elapses, 2nd slot must wait.
	cur = cur.Add(5 * time.Minute)
	eng.StepWarmup(context.Background())
	if len(host.executedModels()) != 1 {
		t.Fatalf("expected stagger to defer 2nd warmup")
	}
	// After 15m stagger elapses, 2nd slot runs and finishes count=2 batch.
	cur = cur.Add(11 * time.Minute)
	eng.StepWarmup(context.Background())
	reqs := host.executedModels()
	if len(reqs) != 2 || reqs[0].AuthID != "r1" || reqs[1].AuthID != "r2" {
		t.Fatalf("expected r1 then r2, got %+v", reqs)
	}
	if b := eng.store.GetPreworkBatch(); b == nil || !b.Completed {
		t.Fatalf("expected count=2 batch completed, got %+v", b)
	}

	// Verify "all" mode warms all 3 eligible accounts (excluding paused & manually disabled).
	host2 := newWarmupFakeHost()
	host2.addAgyRelay("r1", "idx-1", "a1@example.com", filepath.Join(tmp, "h1"), false)
	host2.addAgyRelay("r2", "idx-2", "a2@example.com", filepath.Join(tmp, "h2"), false)
	host2.addAgyRelay("r-paused", "idx-4", "paused@example.com", filepath.Join(tmp, "h4"), false)
	host2.addAgyRelay("r-off", "idx-5", "off@example.com", filepath.Join(tmp, "h5"), true)
	cfg2 := cfg
	cfg2.StateFile = filepath.Join(tmp, "state-all.json")
	cfg2.WarmupPreworkMode = "all"
	cur2 := time.Date(2026, 12, 29, 5, 0, 0, 0, loc).UTC()
	eng2 := fastTestEngine(cfg2, host2.call, func() time.Time { return cur2 })
	_ = eng2.SetAccountWarmupPaused(agyRelayAccountKey("r-paused"), true)
	eng2.evaluateWarmupSchedules(nil)
	eng2.StepWarmup(context.Background())
	cur2 = cur2.Add(16 * time.Minute)
	eng2.StepWarmup(context.Background())
	reqs2 := host2.executedModels()
	if len(reqs2) != 2 {
		t.Fatalf("expected all mode to warm 2 eligible accounts, got %d", len(reqs2))
	}
	for _, r := range reqs2 {
		if r.AuthID == "r-paused" || r.AuthID == "r-off" {
			t.Fatalf("must not warm paused or manually disabled account: %s", r.AuthID)
		}
	}
}

func TestWeeklyResetWarmupManagedAndNaturalWithRestartDedup(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	weeklyReset := now.Add(48 * time.Hour)

	usageFile := filepath.Join(tmp, "usage.json")
	unstarted := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","disabled":true,"remaining_fraction":1},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":1,"reset_time":"` + weeklyReset.Add(7*24*time.Hour).Format(time.RFC3339) + `"}]}]}}}`
	_ = os.WriteFile(usageFile, []byte(unstarted), 0o600)
	agyBin := writeFakeAgyWarmupScript(t, tmp, usageFile, "gemini-3-flash\n", `{}`, "")

	host := newWarmupFakeHost()
	// Path 1: managed weekly-exhausted account.
	host.addAgyRelay("r-managed", "idx-m", "managed@example.com", filepath.Join(tmp, "hm"), true)
	// Path 2: enabled account whose persisted snapshot weekly reset elapsed naturally.
	host.addAgyRelay("r-nat", "idx-n", "nat@example.com", filepath.Join(tmp, "hn"), false)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	cfg.WarmupWeeklyResetEnabled = true
	cfg.EnableBufferSeconds = 10

	cur := weeklyReset.Add(2 * time.Minute)
	eng1 := fastTestEngine(cfg, host.call, func() time.Time { return cur })
	eng1.weeklyBaseGraceDur = 10 * time.Second

	_ = eng1.store.SetDisabled(ManagedDisabledRecord{
		AuthID:    agyRelayAccountKey("r-managed"),
		Source:    sourceAgyRelay,
		AccountID: "r-managed",
		AuthIndex: "idx-m",
		FileName:  "r-managed.json",
		Email:     "managed@example.com",
		GroupKey:  "gemini",
		Reason:    "weekly",
		ResetAt:   weeklyReset,
		EnableAt:  weeklyReset.Add(10 * time.Second),
	})
	eng1.recordProbeSuccess(agyRelayAccountKey("r-nat"), "manual", QuotaSnapshot{
		ObservedAt: now,
		Groups: map[string]GroupQuota{
			"gemini": {
				GroupKey: "gemini",
				Weekly:   &QuotaWindow{Kind: "weekly", RemainingPercent: 40, ResetAt: weeklyReset},
			},
		},
	}, now)

	newlyEnabled := eng1.ReconcileDueEnabled(context.Background())
	if len(newlyEnabled) != 1 || host.files["r-managed"].Disabled {
		t.Fatalf("expected r-managed to be auto-enabled, newlyEnabled=%+v", newlyEnabled)
	}
	eng1.evaluateWarmupSchedules(newlyEnabled)

	// Step past weekly grace delay and process both pending weekly warmups.
	cur = cur.Add(time.Minute)
	eng1.StepWarmup(context.Background())
	eng1.StepWarmup(context.Background())

	reqs := host.executedModels()
	if len(reqs) != 2 {
		t.Fatalf("expected both managed and natural weekly-reset accounts to warm, got %d", len(reqs))
	}

	// Simulate restart with same persisted state and old reset_at: must NOT re-warm.
	eng2 := fastTestEngine(cfg, host.call, func() time.Time { return cur.Add(time.Minute) })
	eng2.weeklyBaseGraceDur = 10 * time.Second
	eng2.evaluateWarmupSchedules(nil)
	eng2.StepWarmup(context.Background())
	if len(host.executedModels()) != 2 {
		t.Fatalf("expected deduplication across restart, got %d total calls", len(host.executedModels()))
	}
}

func TestECPAACPWarmupAndManagementRoutes(t *testing.T) {
	tmp := t.TempDir()
	acpRoot := filepath.Join(tmp, "acp", "antigravity")
	isoHome := filepath.Join(acpRoot, "accounts", "acc1", "isolated-home")
	_ = os.MkdirAll(filepath.Join(isoHome, "workspace"), 0o700)
	_ = os.WriteFile(filepath.Join(acpRoot, "accounts.json"), []byte(`{"active":"acc1","accounts":[{"id":"acc1","label":"ACP 1","email":"acp1@example.com","saved":true,"isolated":true,"enabled":true}]}`), 0o600)

	now := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	usageFile := filepath.Join(tmp, "usage.json")
	_ = os.WriteFile(usageFile, []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","disabled":true,"remaining_fraction":1},{"window":"weekly","name":"Weekly Limit Remaining","remaining_fraction":0.8,"reset_time":"`+now.Add(72*time.Hour).Format(time.RFC3339)+`"}]}]}}}`), 0o600)
	argsLog := filepath.Join(tmp, "agy-args.log")
	agyBin := writeFakeAgyWarmupScript(
		t, tmp, usageFile,
		"gemini-2.5-pro\ngemini-3-flash\nclaude-sonnet-4-5\n",
		`{"status":"SUCCESS","response":"Detailed plain text explanation.","usage":{"input_tokens":50,"output_tokens":610,"total_tokens":660}}`,
		argsLog,
	)

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.ACPRootDir = acpRoot
	cfg.AgyBinaryPath = agyBin
	eng := fastTestEngine(cfg, newFakeHost().call, func() time.Time { return now })

	// 1. Update warmup settings via management API.
	setResp := handleManagement(eng, cpasdk.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/plugins/antigravity-quota-guard/warmup-settings",
		Body:   []byte(`{"prework_enabled":true,"weekly_reset_enabled":true,"timezone":"Asia/Shanghai","prework_time":"05:00","prework_days":"mon-fri","prework_mode":"count","prework_count":2,"stagger_minutes":15}`),
	})
	if setResp.StatusCode != http.StatusOK {
		t.Fatalf("warmup-settings failed: %d %s", setResp.StatusCode, string(setResp.Body))
	}

	// 2. Check status exposes warmup summary and next_prework_at.
	stResp := handleManagement(eng, cpasdk.ManagementRequest{
		Method: http.MethodGet,
		Path:   "/v0/management/plugins/antigravity-quota-guard/status",
	})
	var st statusResponse
	if err := json.Unmarshal(stResp.Body, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Warmup.Settings.PreworkEnabled || !st.Warmup.Settings.WeeklyResetEnabled || st.Warmup.NextPreworkAt == "" {
		t.Fatalf("unexpected warmup status summary: %+v", st.Warmup)
	}

	// 3. Toggle pause/resume via management API.
	pauseResp := handleManagement(eng, cpasdk.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/plugins/antigravity-quota-guard/warmup-account",
		Body:   []byte(`{"auth_id":"ecpa-acp:acc1","paused":true}`),
	})
	if pauseResp.StatusCode != http.StatusOK || !eng.store.GetAccountWarmup("ecpa-acp:acc1").Paused {
		t.Fatalf("expected account warmup paused, resp=%d %s", pauseResp.StatusCode, string(pauseResp.Body))
	}
	_ = handleManagement(eng, cpasdk.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/plugins/antigravity-quota-guard/warmup-account",
		Body:   []byte(`{"auth_id":"ecpa-acp:acc1","paused":false}`),
	})

	// 4. Manual warmup on ECPA ACP invokes agy CLI with --output-format json --disable-slash-commands --model gemini-3-flash.
	wmResp := handleManagement(eng, cpasdk.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/plugins/antigravity-quota-guard/warmup",
		Body:   []byte(`{"auth_id":"ecpa-acp:acc1"}`),
	})
	if wmResp.StatusCode != http.StatusOK {
		t.Fatalf("manual warmup failed: %d %s", wmResp.StatusCode, string(wmResp.Body))
	}
	argsBytes, _ := os.ReadFile(argsLog)
	argsStr := string(argsBytes)
	for _, want := range []string{"-p", "--output-format json", "--disable-slash-commands", "--model gemini-3-flash"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("expected agy warmup args to contain %q, got %q", want, argsStr)
		}
	}

	// 5. Manual prework_now batch triggers cleanly.
	batchResp := handleManagement(eng, cpasdk.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/plugins/antigravity-quota-guard/warmup",
		Body:   []byte(`{"mode":"prework_now"}`),
	})
	if batchResp.StatusCode != http.StatusOK {
		t.Fatalf("prework_now failed: %d %s", batchResp.StatusCode, string(batchResp.Body))
	}
}

func TestWarmupSoftQuotaReplyTriggersGuardProbe(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC)

	usageFile := filepath.Join(tmp, "usage.json")
	_ = os.WriteFile(usageFile, []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"window":"5h","name":"Five Hour Limit Remaining","remaining_fraction":0,"reset_time":"`+now.Add(4*time.Hour).Format(time.RFC3339)+`"}]}]}}}`), 0o600)
	agyBin := writeFakeAgyWarmupScript(t, tmp, usageFile, "gemini-3-flash\n", `{}`, "")

	host := newWarmupFakeHost()
	host.addAgyRelay("r1", "idx-1", "a1@example.com", filepath.Join(tmp, "h1"), false)
	host.modelRespFn = func(req cpasdk.HostModelExecutionRequest) cpasdk.HostModelExecutionResponse {
		return cpasdk.HostModelExecutionResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"choices":[{"message":{"content":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 4h0m0s."}}],"usage":{"total_tokens":0}}`),
		}
	}

	cfg := defaultConfig()
	cfg.StateFile = filepath.Join(tmp, "state.json")
	cfg.AgyBinaryPath = agyBin
	eng := fastTestEngine(cfg, host.call, func() time.Time { return now })

	res, err := eng.ManualWarmupAccount(context.Background(), agyRelayAccountKey("r1"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "quota_exhausted" {
		t.Fatalf("expected quota_exhausted status on soft 200 quota reply, got %+v", res)
	}
	if !host.files["r1"].Disabled {
		t.Fatalf("expected guard probe triggered by soft quota reply to auto-disable account")
	}
}
