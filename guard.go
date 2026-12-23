package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"antigravity-quota-guard/cpasdk"
)

type hostCaller func(method string, request any, result any) error

type probeTask struct {
	authID    string
	authIndex string
	trigger   string // "429", "lazy", "manual"
}

type AccountRuntimeState struct {
	LastProbeAt   time.Time      `json:"last_probe_at,omitempty"`
	LastTrigger   string         `json:"last_trigger,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
	CircuitBroken bool           `json:"circuit_broken,omitempty"`
	CircuitReason string         `json:"circuit_reason,omitempty"`
	Snapshot      *QuotaSnapshot `json:"snapshot,omitempty"`
}

type GuardEngine struct {
	cfg   Config
	call  hostCaller
	nowFn func() time.Time
	store *StateStore

	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup

	probeCh chan probeTask

	mu       sync.Mutex
	runtime  map[string]*AccountRuntimeState // keyed by authID or authIndex
	inFlight map[string]bool
	enqueued map[string]bool
}

func NewGuardEngine(cfg Config, call hostCaller, nowFn func() time.Time) *GuardEngine {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &GuardEngine{
		cfg:        cfg,
		call:       call,
		nowFn:      nowFn,
		store:      NewStateStore(cfg.StateFile),
		rootCtx:    ctx,
		rootCancel: cancel,
		probeCh:    make(chan probeTask, 64),
		runtime:    make(map[string]*AccountRuntimeState),
		inFlight:   make(map[string]bool),
		enqueued:   make(map[string]bool),
	}
}

func (e *GuardEngine) Start() {
	if !e.cfg.Enabled {
		return
	}
	e.logHost("info", "antigravity-quota-guard started", map[string]any{
		"watch_groups":               e.cfg.WatchGroups,
		"disable_on_weekly":          e.cfg.DisableOnWeeklyExhausted,
		"active_lazy_probe":          e.cfg.ActiveLazyProbe,
		"dry_run":                    e.cfg.DryRun,
		"managed_disabled_on_launch": len(e.store.ListDisabled()),
	})

	e.wg.Add(2)
	go e.probeWorker()
	go e.resetTimerLoop()
}

func (e *GuardEngine) Stop() {
	e.rootCancel()
	e.wg.Wait()
}

func (e *GuardEngine) now() time.Time {
	return e.nowFn().UTC()
}

func (e *GuardEngine) HandleUsage(rec cpasdk.UsageRecord) {
	if !e.cfg.Enabled {
		return
	}
	if !isAntigravityProvider(rec.Provider) {
		return
	}
	if !e.modelMatchesWatchGroups(rec.Model) {
		return
	}
	key := firstNonEmptyStr(rec.AuthID, rec.AuthIndex)
	if key == "" {
		return
	}

	now := e.now()
	is429 := rec.Failed && rec.Failure.StatusCode == 429

	if is429 {
		e.maybeEnqueueProbe(probeTask{
			authID:    rec.AuthID,
			authIndex: rec.AuthIndex,
			trigger:   "429",
		}, time.Duration(e.cfg.ProbeCooldownSeconds)*time.Second, now)
		return
	}

	if e.cfg.ActiveLazyProbe && !rec.Failed {
		e.maybeEnqueueProbe(probeTask{
			authID:    rec.AuthID,
			authIndex: rec.AuthIndex,
			trigger:   "lazy",
		}, time.Duration(e.cfg.LazyProbeIntervalMinutes)*time.Minute, now)
	}
}

func (e *GuardEngine) maybeEnqueueProbe(task probeTask, minInterval time.Duration, now time.Time) {
	key := firstNonEmptyStr(task.authID, task.authIndex)
	if key == "" {
		return
	}

	e.mu.Lock()
	st := e.runtime[key]
	if st != nil {
		if st.CircuitBroken {
			e.mu.Unlock()
			return
		}
		if !st.LastProbeAt.IsZero() && now.Sub(st.LastProbeAt) < minInterval {
			e.mu.Unlock()
			return
		}
	}
	if e.inFlight[key] || e.enqueued[key] {
		e.mu.Unlock()
		return
	}
	e.enqueued[key] = true
	e.mu.Unlock()

	select {
	case e.probeCh <- task:
	default:
		e.mu.Lock()
		delete(e.enqueued, key)
		e.mu.Unlock()
	}
}

func (e *GuardEngine) probeWorker() {
	defer e.wg.Done()
	for {
		select {
		case <-e.rootCtx.Done():
			return
		case task := <-e.probeCh:
			key := firstNonEmptyStr(task.authID, task.authIndex)
			e.mu.Lock()
			delete(e.enqueued, key)
			e.inFlight[key] = true
			e.mu.Unlock()

			_, _ = e.ProbeOne(e.rootCtx, task.authID, task.authIndex, task.trigger)

			e.mu.Lock()
			delete(e.inFlight, key)
			e.mu.Unlock()
		}
	}
}

func (e *GuardEngine) resetTimerLoop() {
	defer e.wg.Done()
	// Check immediately on startup in case reset_at passed while CPA was stopped.
	e.ReconcileDueEnabled(e.rootCtx)

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.rootCtx.Done():
			return
		case <-ticker.C:
			e.ReconcileDueEnabled(e.rootCtx)
		}
	}
}

// ReconcileDueEnabled performs zero-network local checks and re-enables accounts
// whose managed reset window has passed.
func (e *GuardEngine) ReconcileDueEnabled(ctx context.Context) {
	records := e.store.ListDisabled()
	if len(records) == 0 {
		return
	}
	now := e.now()

	var authList cpasdk.HostAuthListResponse
	if err := e.call(cpasdk.MethodHostAuthList, struct{}{}, &authList); err != nil {
		return
	}
	byID := make(map[string]cpasdk.HostAuthFileEntry, len(authList.Files))
	byName := make(map[string]cpasdk.HostAuthFileEntry, len(authList.Files))
	for _, f := range authList.Files {
		if f.ID != "" {
			byID[f.ID] = f
		}
		if f.Name != "" {
			byName[f.Name] = f
		}
	}

	for _, rec := range records {
		if ctx.Err() != nil {
			return
		}
		entry, ok := byID[rec.AuthID]
		if !ok && rec.FileName != "" {
			entry, ok = byName[rec.FileName]
		}
		if !ok {
			// Credential was deleted; clean up managed state.
			_ = e.store.RemoveDisabled(rec.AuthID)
			continue
		}
		if !entry.Disabled {
			// User manually re-enabled it early; clean up managed state.
			_ = e.store.RemoveDisabled(rec.AuthID)
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "manual_enabled_detected",
				AuthID:  rec.AuthID,
				Email:   entry.Email,
				Message: "检测到账号已被手动启用，已移出插件托管禁用列表",
			})
			continue
		}
		if now.Before(rec.EnableAt) {
			continue
		}
		if err := e.enableCredential(ctx, entry, rec.AuthID, "重置时间到达，自动启用"); err != nil {
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "error",
				Action:  "auto_enable_failed",
				AuthID:  rec.AuthID,
				Email:   entry.Email,
				Message: fmt.Sprintf("自动启用失败: %v", err),
			})
		}
	}
}

func (e *GuardEngine) ProbeOne(ctx context.Context, authID, authIndex, trigger string) (*QuotaSnapshot, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(e.cfg.RequestTimeoutSeconds)*time.Second)
	defer cancel()

	entry, err := e.findAntigravityAuth(authID, authIndex)
	if err != nil {
		return nil, err
	}
	if entry.Disabled || entry.RuntimeOnly || entry.AuthIndex == "" {
		return nil, nil
	}

	var doc cpasdk.HostAuthGetResponse
	if err := e.call(cpasdk.MethodHostAuthGet, cpasdk.HostAuthGetRequest{AuthIndex: entry.AuthIndex}, &doc); err != nil {
		e.recordProbeError(entry.ID, trigger, err)
		return nil, err
	}
	token, projectID := extractAntigravityMaterial(doc.JSON)
	if projectID == "" {
		projectID = entry.ProjectID
	}

	now := e.now()
	snap, err := fetchAntigravityQuota(timeoutCtx, e.call, token, projectID, now)
	if err != nil {
		e.recordProbeError(entry.ID, trigger, err)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "warn",
			Action:  "probe_failed",
			AuthID:  entry.ID,
			Email:   entry.Email,
			Message: fmt.Sprintf("[%s] 额度探测失败（不禁用）: %v", trigger, err),
		})
		return nil, err
	}

	e.mu.Lock()
	st := e.ensureRuntimeLocked(entry.ID)
	st.LastProbeAt = now
	st.LastTrigger = trigger
	st.LastError = ""
	st.CircuitBroken = false
	st.CircuitReason = ""
	snapCopy := snap
	st.Snapshot = &snapCopy
	e.mu.Unlock()

	decision := evaluateExhaustion(snap, e.cfg, now)
	if !decision.ShouldDisable {
		if trigger == "429" {
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "429_transient_ignored",
				AuthID:  entry.ID,
				Email:   entry.Email,
				Message: "收到 429 但目标池仍有剩余额度（疑似瞬时限流），保持启用不禁用",
			})
		}
		return &snap, nil
	}

	enableAt := decision.ResetAt.Add(time.Duration(e.cfg.EnableBufferSeconds) * time.Second)
	if e.cfg.DryRun {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "dry_run_would_disable",
			AuthID:  entry.ID,
			Email:   entry.Email,
			Message: fmt.Sprintf("[试运行] %s 池 %s 限额已达阈值(剩余 %.1f%%)，将禁用至 %s", decision.GroupKey, decision.Reason, decision.RemainingPct, enableAt.Format(time.RFC3339)),
		})
		return &snap, nil
	}

	if err := e.disableCredential(entry, decision, now, enableAt); err != nil {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "error",
			Action:  "auto_disable_failed",
			AuthID:  entry.ID,
			Email:   entry.Email,
			Message: fmt.Sprintf("自动禁用失败: %v", err),
		})
		return &snap, err
	}
	return &snap, nil
}

func (e *GuardEngine) disableCredential(entry cpasdk.HostAuthFileEntry, decision ExhaustionDecision, now, enableAt time.Time) error {
	var doc cpasdk.HostAuthGetResponse
	if err := e.call(cpasdk.MethodHostAuthGet, cpasdk.HostAuthGetRequest{AuthIndex: entry.AuthIndex}, &doc); err != nil {
		return err
	}
	fileName := firstNonEmptyStr(doc.Name, entry.Name)
	if fileName == "" {
		return fmt.Errorf("missing auth file name for %s", entry.ID)
	}
	patched, err := patchDisabledJSON(doc.JSON, true)
	if err != nil {
		return err
	}
	if err := e.call(cpasdk.MethodHostAuthSave, cpasdk.HostAuthSaveRequest{
		Name: fileName,
		JSON: patched,
	}, nil); err != nil {
		return err
	}

	rec := ManagedDisabledRecord{
		AuthID:       entry.ID,
		AuthIndex:    entry.AuthIndex,
		FileName:     fileName,
		Email:        entry.Email,
		GroupKey:     decision.GroupKey,
		Reason:       decision.Reason,
		DisabledAt:   now,
		ResetAt:      decision.ResetAt,
		EnableAt:     enableAt,
		RemainingPct: decision.RemainingPct,
	}
	_ = e.store.SetDisabled(rec)
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "warn",
		Action:  "auto_disabled",
		AuthID:  entry.ID,
		Email:   entry.Email,
		Message: fmt.Sprintf("%s 池触发 %s 限额（剩余 %.1f%%），已自动禁用，预计 %s 自动启用", decision.GroupKey, decision.Reason, decision.RemainingPct, enableAt.Local().Format("2006-01-02 15:04:05")),
	})
	e.logHost("warn", "auto-disabled antigravity account", map[string]any{
		"auth_id":   entry.ID,
		"group":     decision.GroupKey,
		"reason":    decision.Reason,
		"reset_at":  decision.ResetAt.Format(time.RFC3339),
		"enable_at": enableAt.Format(time.RFC3339),
	})
	return nil
}

func (e *GuardEngine) enableCredential(ctx context.Context, entry cpasdk.HostAuthFileEntry, stateKey, reason string) error {
	_ = ctx
	var doc cpasdk.HostAuthGetResponse
	if err := e.call(cpasdk.MethodHostAuthGet, cpasdk.HostAuthGetRequest{AuthIndex: entry.AuthIndex}, &doc); err != nil {
		return err
	}
	fileName := firstNonEmptyStr(doc.Name, entry.Name)
	if fileName == "" {
		return fmt.Errorf("missing auth file name for %s", entry.ID)
	}
	patched, err := patchDisabledJSON(doc.JSON, false)
	if err != nil {
		return err
	}
	if err := e.call(cpasdk.MethodHostAuthSave, cpasdk.HostAuthSaveRequest{
		Name: fileName,
		JSON: patched,
	}, nil); err != nil {
		return err
	}
	_ = e.call(cpasdk.MethodHostRoutingResetCooldown, cpasdk.HostRoutingResetCooldownRequest{
		AuthIndex: entry.AuthIndex,
	}, nil)
	_ = e.store.RemoveDisabled(stateKey)

	now := e.now()
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "info",
		Action:  "auto_enabled",
		AuthID:  entry.ID,
		Email:   entry.Email,
		Message: reason,
	})
	e.logHost("info", "re-enabled antigravity account", map[string]any{
		"auth_id": entry.ID,
		"reason":  reason,
	})
	return nil
}

func (e *GuardEngine) ManualEnable(ctx context.Context, authID string) error {
	entry, err := e.findAntigravityAuth(authID, authID)
	if err != nil {
		return err
	}
	return e.enableCredential(ctx, entry, entry.ID, "手动立即启用并移出托管列表")
}

func (e *GuardEngine) findAntigravityAuth(authID, authIndex string) (cpasdk.HostAuthFileEntry, error) {
	var list cpasdk.HostAuthListResponse
	if err := e.call(cpasdk.MethodHostAuthList, struct{}{}, &list); err != nil {
		return cpasdk.HostAuthFileEntry{}, err
	}
	for _, f := range list.Files {
		if !isAntigravityProvider(firstNonEmptyStr(f.Provider, f.Type)) {
			continue
		}
		if (authID != "" && f.ID == authID) || (authIndex != "" && f.AuthIndex == authIndex) || (authID != "" && f.Name == authID) {
			return f, nil
		}
	}
	return cpasdk.HostAuthFileEntry{}, fmt.Errorf("antigravity credential not found")
}

func (e *GuardEngine) recordProbeError(authID, trigger string, err error) {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.ensureRuntimeLocked(authID)
	st.LastProbeAt = now
	st.LastTrigger = trigger
	st.LastError = err.Error()
	if ve, ok := err.(*ValidationRequiredError); ok {
		st.CircuitBroken = true
		st.CircuitReason = ve.Error()
	}
}

func (e *GuardEngine) ensureRuntimeLocked(authID string) *AccountRuntimeState {
	st, ok := e.runtime[authID]
	if !ok {
		st = &AccountRuntimeState{}
		e.runtime[authID] = st
	}
	return st
}

func (e *GuardEngine) modelMatchesWatchGroups(model string) bool {
	if e.cfg.WatchGroups == "all" {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return true
	}
	isClaudeOrGPT := strings.Contains(m, "claude") || strings.Contains(m, "gpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4")
	if e.cfg.WatchGroups == "gemini" {
		return !isClaudeOrGPT
	}
	if e.cfg.WatchGroups == "claude_gpt" {
		return isClaudeOrGPT
	}
	return true
}

func isAntigravityProvider(provider string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	return p == "antigravity" || p == "anti-gravity"
}

func (e *GuardEngine) logHost(level, msg string, fields map[string]any) {
	if e.call == nil {
		return
	}
	_ = e.call(cpasdk.MethodHostLog, map[string]any{
		"level":   level,
		"message": msg,
		"fields":  fields,
	}, nil)
}
