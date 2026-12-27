package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"antigravity-quota-guard/cpasdk"
)

const (
	warmupDebounceWindow = 4*time.Hour + 30*time.Minute
	warmupActiveMinLeft  = 4*time.Hour + 50*time.Minute
	warmupPreworkWindow  = 60 * time.Minute
	warmupMaxWeeklyRetry = 2
)

var antigravityGenerateURLs = []string{
	"https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent",
	"https://cloudcode-pa.googleapis.com/v1internal:generateContent",
}

var warmupLanguages = []string{
	"Go", "Rust", "Python", "TypeScript", "PostgreSQL",
	"Java", "C++", "Kotlin", "Docker", "Linux",
}

var warmupConcepts = []string{
	"connection pooling", "LRU cache", "goroutine worker pools",
	"mutex lock contention", "HTTP/2 stream multiplexing", "circuit breaker pattern",
	"exponential backoff", "idempotency keys", "distributed tracing",
	"graceful shutdown", "zero-copy serialization", "rate limiting",
}

var warmupAspects = []string{
	"concurrency safety", "throughput and tail latency", "memory overhead",
	"error propagation", "resource cleanup", "high availability",
}

type WarmupRunResult struct {
	StateKey    string `json:"state_key"`
	Email       string `json:"email,omitempty"`
	Status      string `json:"status"` // "succeeded", "skipped_active", "dry_run", "quota_exhausted", "failed"
	Model       string `json:"model,omitempty"`
	TotalTokens int64  `json:"total_tokens,omitempty"`
	Message     string `json:"message"`
}

type warmupTarget struct {
	Source     string
	StateKey   string
	Display    string
	Enabled    bool
	AuthEntry  cpasdk.HostAuthFileEntry
	ACPRoot    string
	ACPAccount ACPAccount
}

type warmupStatusSummary struct {
	Settings      WarmupSettings     `json:"settings"`
	NextPreworkAt string             `json:"next_prework_at,omitempty"`
	PreworkBatch  *PreworkBatchState `json:"prework_batch,omitempty"`
	PendingCount  int                `json:"pending_count"`
}

func (e *GuardEngine) EffectiveWarmupSettings() WarmupSettings {
	if ws, ok := e.store.GetWarmupSettings(); ok {
		ws.Timezone = firstNonEmptyStr(strings.TrimSpace(ws.Timezone), e.cfg.WarmupTimezone, "Asia/Shanghai")
		if _, _, normT, err := normalizePreworkTime(ws.PreworkTime); err == nil {
			ws.PreworkTime = normT
		} else {
			ws.PreworkTime = e.cfg.WarmupPreworkTime
		}
		if _, normD, err := parseWarmupWeekdays(ws.PreworkDays); err == nil {
			ws.PreworkDays = normD
		} else {
			ws.PreworkDays = e.cfg.WarmupPreworkDays
		}
		if normM, err := normalizeWarmupMode(ws.PreworkMode); err == nil {
			ws.PreworkMode = normM
		} else {
			ws.PreworkMode = e.cfg.WarmupPreworkMode
		}
		if ws.PreworkCount < 1 || ws.PreworkCount > 50 {
			ws.PreworkCount = e.cfg.WarmupPreworkCount
		}
		if ws.StaggerMinutes < 1 || ws.StaggerMinutes > 180 {
			ws.StaggerMinutes = e.cfg.WarmupStaggerMinutes
		}
		ws.Model = strings.TrimSpace(ws.Model)
		return ws
	}
	return WarmupSettings{
		PreworkEnabled:     e.cfg.WarmupPreworkEnabled,
		WeeklyResetEnabled: e.cfg.WarmupWeeklyResetEnabled,
		Timezone:           e.cfg.WarmupTimezone,
		PreworkTime:        e.cfg.WarmupPreworkTime,
		PreworkDays:        e.cfg.WarmupPreworkDays,
		PreworkMode:        e.cfg.WarmupPreworkMode,
		PreworkCount:       e.cfg.WarmupPreworkCount,
		StaggerMinutes:     e.cfg.WarmupStaggerMinutes,
		Model:              e.cfg.WarmupModel,
	}
}

func validateWarmupSettings(ws WarmupSettings) (WarmupSettings, error) {
	ws.Timezone = strings.TrimSpace(ws.Timezone)
	if ws.Timezone == "" {
		ws.Timezone = "Asia/Shanghai"
	}
	if _, err := time.LoadLocation(ws.Timezone); err != nil {
		return WarmupSettings{}, fmt.Errorf("invalid timezone %q: %w", ws.Timezone, err)
	}
	_, _, normTime, err := normalizePreworkTime(ws.PreworkTime)
	if err != nil {
		return WarmupSettings{}, fmt.Errorf("invalid prework_time: %w", err)
	}
	ws.PreworkTime = normTime

	_, normDays, err := parseWarmupWeekdays(ws.PreworkDays)
	if err != nil {
		return WarmupSettings{}, fmt.Errorf("invalid prework_days: %w", err)
	}
	ws.PreworkDays = normDays

	normMode, err := normalizeWarmupMode(ws.PreworkMode)
	if err != nil {
		return WarmupSettings{}, fmt.Errorf("invalid prework_mode: %w", err)
	}
	ws.PreworkMode = normMode

	if ws.PreworkCount == 0 {
		ws.PreworkCount = 2
	}
	if ws.PreworkCount < 1 || ws.PreworkCount > 50 {
		return WarmupSettings{}, errors.New("prework_count must be between 1 and 50")
	}
	if ws.StaggerMinutes == 0 {
		ws.StaggerMinutes = 15
	}
	if ws.StaggerMinutes < 1 || ws.StaggerMinutes > 180 {
		return WarmupSettings{}, errors.New("stagger_minutes must be between 1 and 180")
	}
	ws.Model = strings.TrimSpace(ws.Model)
	return ws, nil
}

func (e *GuardEngine) UpdateWarmupSettings(in WarmupSettings) (WarmupSettings, error) {
	validated, err := validateWarmupSettings(in)
	if err != nil {
		return WarmupSettings{}, err
	}
	prev := e.EffectiveWarmupSettings()
	validated.UpdatedAt = e.now()
	if err := e.store.SetWarmupSettings(validated); err != nil {
		return WarmupSettings{}, err
	}
	e.store.AddEvent(AuditEvent{
		Time:   validated.UpdatedAt,
		Level:  "info",
		Action: "warmup_settings_updated",
		Message: fmt.Sprintf(
			"已更新预热设置：上班前=%v (%s %s, %s, 模式=%s, 数量=%d, 错峰=%dm)，周限刷新=%v，模型=%s",
			validated.PreworkEnabled,
			validated.Timezone,
			validated.PreworkTime,
			validated.PreworkDays,
			validated.PreworkMode,
			validated.PreworkCount,
			validated.StaggerMinutes,
			validated.WeeklyResetEnabled,
			firstNonEmptyStr(validated.Model, "自动"),
		),
	})
	if validated.WeeklyResetEnabled && !prev.WeeklyResetEnabled {
		e.mu.Lock()
		e.weeklyInitPending = true
		e.mu.Unlock()
	}
	if validated.PreworkEnabled || validated.WeeklyResetEnabled {
		e.evaluateWarmupSchedules(nil)
		e.signalWarmupWorker()
	}
	return validated, nil
}

func (e *GuardEngine) SetAccountWarmupPaused(stateKey string, paused bool) error {
	stateKey = strings.TrimSpace(stateKey)
	if stateKey == "" {
		return errors.New("auth_id is required")
	}
	aw := e.store.GetAccountWarmup(stateKey)
	aw.Paused = paused
	e.store.SetAccountWarmup(stateKey, aw)
	if paused {
		e.store.RemovePendingWarmup(stateKey, "weekly_reset")
	}
	action := "warmup_account_resumed"
	msg := "已恢复该账号参与自动预热"
	if paused {
		action = "warmup_account_paused"
		msg = "已暂停该账号参与自动预热"
	}
	e.store.AddEvent(AuditEvent{
		Time:    e.now(),
		Level:   "info",
		Action:  action,
		AuthID:  stateKey,
		Message: msg,
	})
	return nil
}

func (e *GuardEngine) TriggerPreworkBatchNow() error {
	now := e.now()
	ws := e.EffectiveWarmupSettings()
	targets := e.listWarmupTargets()
	eligible := e.eligiblePreworkTargets(targets, nil)
	if len(eligible) == 0 {
		return errors.New("当前没有可参与预热的启用账号")
	}
	targetCount := resolvePreworkTargetCount(ws, len(eligible))
	batch := &PreworkBatchState{
		RunKey:      "manual@" + now.Format(time.RFC3339Nano),
		Date:        now.Format("2006-01-02"),
		TargetCount: targetCount,
		Satisfied:   0,
		NextSlotAt:  now,
		Completed:   false,
	}
	e.store.SetPreworkBatch(batch)
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "info",
		Action:  "warmup_batch_triggered",
		Message: fmt.Sprintf("手动触发一次上班预热策略（模式=%s，目标=%d 个账号，错峰=%dm）", ws.PreworkMode, targetCount, ws.StaggerMinutes),
	})
	e.signalWarmupWorker()
	return nil
}

func (e *GuardEngine) ManualWarmupAccount(ctx context.Context, stateKey string) (*WarmupRunResult, error) {
	stateKey = strings.TrimSpace(stateKey)
	if stateKey == "" {
		return nil, errors.New("auth_id is required")
	}
	targets := e.listWarmupTargets()
	var target *warmupTarget
	for i := range targets {
		if targets[i].StateKey == stateKey {
			target = &targets[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("account %q not found", stateKey)
	}
	if !target.Enabled {
		return nil, errors.New("账号当前处于禁用状态，请先启用后再执行预热")
	}
	if e.isCircuitBroken(stateKey) {
		return nil, errors.New("账号已触发风控熔断，请排查后手动启用再执行预热")
	}

	e.warmupExecMu.Lock()
	defer e.warmupExecMu.Unlock()

	ws := e.EffectiveWarmupSettings()
	now := e.now()
	res := e.executeTargetWarmup(ctx, *target, ws, "manual", now)
	return res, nil
}

func (e *GuardEngine) signalWarmupWorker() {
	select {
	case e.warmupWakeCh <- struct{}{}:
	default:
	}
}

func (e *GuardEngine) warmupWorker() {
	defer e.wg.Done()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.rootCtx.Done():
			return
		case <-e.warmupWakeCh:
			e.runWarmupTick()
		case <-ticker.C:
			e.runWarmupTick()
		}
	}
}

func (e *GuardEngine) runWarmupTick() {
	e.mu.Lock()
	doSeed := e.weeklyInitPending
	e.weeklyInitPending = false
	e.mu.Unlock()
	if doSeed {
		e.probeMissingSnapshots(e.rootCtx, "weekly_init", 2*time.Second)
	}
	e.StepWarmup(e.rootCtx)
}

func (e *GuardEngine) probeMissingSnapshots(ctx context.Context, trigger string, stagger time.Duration) {
	targets := e.listWarmupTargets()
	probed := 0
	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		if !t.Enabled || e.isCircuitBroken(t.StateKey) || e.store.GetAccountWarmup(t.StateKey).Paused {
			continue
		}
		if _, managed := e.store.GetDisabled(t.StateKey); managed {
			continue
		}
		if rt := e.getRuntimeCopy(t.StateKey); rt != nil && rt.Snapshot != nil {
			continue
		}
		if probed > 0 && stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		_, _ = e.probeWarmupTarget(ctx, t, trigger)
		probed++
	}
}

func (e *GuardEngine) evaluateWarmupSchedules(newlyEnabled []ManagedDisabledRecord) {
	now := e.now()
	ws := e.EffectiveWarmupSettings()
	if ws.WeeklyResetEnabled {
		e.evaluateWeeklyResetTriggers(newlyEnabled, now)
	}
	if ws.PreworkEnabled {
		e.evaluatePreworkTrigger(ws, now)
	}
}

func (e *GuardEngine) evaluateWeeklyResetTriggers(newlyEnabled []ManagedDisabledRecord, now time.Time) {
	// Path 1: Accounts just auto-enabled after a managed weekly exhaustion.
	for _, rec := range newlyEnabled {
		if !strings.Contains(rec.Reason, "weekly") || rec.ResetAt.IsZero() {
			continue
		}
		if e.store.GetAccountWarmup(rec.AuthID).Paused || e.isCircuitBroken(rec.AuthID) {
			continue
		}
		aw := e.store.GetAccountWarmup(rec.AuthID)
		if aw.LastWeeklyResetAt.Equal(rec.ResetAt) {
			continue
		}
		e.store.UpsertPendingWarmup(PendingWarmupTask{
			StateKey:  rec.AuthID,
			Reason:    "weekly_reset",
			NotBefore: now.Add(e.weeklyGraceDelay()),
			ResetRef:  rec.ResetAt,
		})
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "warmup_weekly_scheduled",
			AuthID:  rec.AuthID,
			Email:   rec.Email,
			Message: fmt.Sprintf("周限耗尽账号已自动启用，已排入周限刷新预热队列（重置参考 %s）", rec.ResetAt.Local().Format("2006-01-02 15:04:05")),
		})
		e.signalWarmupWorker()
	}

	// Path 2: Enabled accounts whose persisted weekly.reset_at elapsed naturally.
	existingPending := make(map[string]bool)
	for _, p := range e.store.ListPendingWarmups() {
		if p.Reason == "weekly_reset" {
			existingPending[p.StateKey] = true
		}
	}
	targets := e.listWarmupTargets()
	bufferDur := time.Duration(e.cfg.EnableBufferSeconds)*time.Second + e.weeklyBaseGraceDur
	for _, t := range targets {
		if !t.Enabled || e.isCircuitBroken(t.StateKey) || existingPending[t.StateKey] {
			continue
		}
		if _, managed := e.store.GetDisabled(t.StateKey); managed {
			continue
		}
		aw := e.store.GetAccountWarmup(t.StateKey)
		if aw.Paused {
			continue
		}
		rt := e.getRuntimeCopy(t.StateKey)
		if rt == nil || rt.Snapshot == nil {
			continue
		}
		weekly := targetGroupWeeklyWindow(rt.Snapshot, e.cfg.WatchGroups)
		if weekly == nil || weekly.ResetAt.Year() <= 1971 {
			continue
		}
		if now.Before(weekly.ResetAt.Add(bufferDur)) {
			continue
		}
		if aw.LastWeeklyResetAt.Equal(weekly.ResetAt) {
			continue
		}
		if aw.WeeklyRetryCount >= warmupMaxWeeklyRetry && !aw.LastWeeklyAttemptAt.IsZero() && now.Sub(aw.LastWeeklyAttemptAt) < 10*time.Minute {
			continue
		}
		e.store.UpsertPendingWarmup(PendingWarmupTask{
			StateKey:  t.StateKey,
			Reason:    "weekly_reset",
			NotBefore: now,
			ResetRef:  weekly.ResetAt,
		})
		e.signalWarmupWorker()
	}
}

func (e *GuardEngine) evaluatePreworkTrigger(ws WarmupSettings, now time.Time) {
	loc, err := time.LoadLocation(ws.Timezone)
	if err != nil {
		return
	}
	hour, min, normTime, err := normalizePreworkTime(ws.PreworkTime)
	if err != nil {
		return
	}
	days, _, err := parseWarmupWeekdays(ws.PreworkDays)
	if err != nil {
		return
	}
	nowLocal := now.In(loc)
	if !days[nowLocal.Weekday()] {
		return
	}
	scheduledLocal := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), hour, min, 0, 0, loc)
	if nowLocal.Before(scheduledLocal) || !nowLocal.Before(scheduledLocal.Add(warmupPreworkWindow)) {
		return
	}
	dateStr := nowLocal.Format("2006-01-02")
	runKey := dateStr + "@" + normTime
	if cur := e.store.GetPreworkBatch(); cur != nil && cur.RunKey == runKey {
		return
	}

	targets := e.listWarmupTargets()
	eligible := e.eligiblePreworkTargets(targets, nil)
	if len(eligible) == 0 {
		return
	}
	targetCount := resolvePreworkTargetCount(ws, len(eligible))
	batch := &PreworkBatchState{
		RunKey:      runKey,
		Date:        dateStr,
		TargetCount: targetCount,
		Satisfied:   0,
		NextSlotAt:  now.Add(e.randomJitter()),
		Completed:   false,
	}
	e.store.SetPreworkBatch(batch)
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "info",
		Action:  "warmup_prework_scheduled",
		Message: fmt.Sprintf("已创建上班前预热任务 %s（模式=%s，目标=%d 个账号，错峰=%dm）", runKey, ws.PreworkMode, targetCount, ws.StaggerMinutes),
	})
	e.signalWarmupWorker()
}

// StepWarmup advances at most one due pending weekly-reset task or pre-work batch slot.
// Safe to call directly from unit tests with a controllable clock.
func (e *GuardEngine) StepWarmup(ctx context.Context) {
	if !e.cfg.Enabled || ctx.Err() != nil {
		return
	}
	e.warmupExecMu.Lock()
	defer e.warmupExecMu.Unlock()

	ws := e.EffectiveWarmupSettings()
	now := e.now()

	// 1. Due weekly-reset pending warmups take priority.
	if ws.WeeklyResetEnabled {
		pending := e.store.ListPendingWarmups()
		for _, task := range pending {
			if ctx.Err() != nil {
				return
			}
			if task.Reason != "weekly_reset" || now.Before(task.NotBefore) {
				continue
			}
			e.processWeeklyWarmupTask(ctx, task, ws, now)
			return
		}
	}

	// 2. Active pre-work batch (scheduled when PreworkEnabled, or manual@*).
	batch := e.store.GetPreworkBatch()
	if batch == nil || batch.Completed || now.Before(batch.NextSlotAt) {
		return
	}
	isManualBatch := strings.HasPrefix(batch.RunKey, "manual@")
	if !isManualBatch && !ws.PreworkEnabled {
		return
	}
	e.processPreworkBatchStep(ctx, batch, ws, now)
}

func (e *GuardEngine) processWeeklyWarmupTask(ctx context.Context, task PendingWarmupTask, ws WarmupSettings, now time.Time) {
	targets := e.listWarmupTargets()
	var target *warmupTarget
	for i := range targets {
		if targets[i].StateKey == task.StateKey {
			target = &targets[i]
			break
		}
	}
	if target == nil || !target.Enabled || e.isCircuitBroken(task.StateKey) {
		e.store.RemovePendingWarmup(task.StateKey, task.Reason)
		return
	}
	aw := e.store.GetAccountWarmup(task.StateKey)
	if aw.Paused {
		e.store.RemovePendingWarmup(task.StateKey, task.Reason)
		return
	}
	if !task.ResetRef.IsZero() && aw.LastWeeklyResetAt.Equal(task.ResetRef) {
		e.store.RemovePendingWarmup(task.StateKey, task.Reason)
		return
	}

	// Pre-check quota before sending a warmup request.
	snap, err := e.probeWarmupTarget(ctx, *target, "weekly_precheck")
	if err != nil {
		var ve *ValidationRequiredError
		if errors.As(err, &ve) {
			aw.LastWeeklyResetAt = task.ResetRef
			aw.LastWarmupStatus = "failed"
			aw.LastWarmupMessage = ve.Error()
			e.store.SetAccountWarmup(task.StateKey, aw)
			e.store.RemovePendingWarmup(task.StateKey, task.Reason)
			return
		}
		aw.LastWeeklyAttemptAt = now
		aw.WeeklyRetryCount++
		e.store.SetAccountWarmup(task.StateKey, aw)
		if aw.WeeklyRetryCount >= warmupMaxWeeklyRetry {
			aw.LastWeeklyResetAt = task.ResetRef
			e.store.SetAccountWarmup(task.StateKey, aw)
			e.store.RemovePendingWarmup(task.StateKey, task.Reason)
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "warn",
				Action:  "warmup_weekly_aborted",
				AuthID:  task.StateKey,
				Email:   target.Display,
				Message: fmt.Sprintf("周限刷新前置检测连续失败，本次不再重试: %v", err),
			})
			return
		}
		task.NotBefore = now.Add(e.retryStepDur)
		e.store.UpsertPendingWarmup(task)
		return
	}
	if snap != nil {
		if evaluateExhaustion(*snap, e.cfg, now).ShouldDisable {
			aw.LastWeeklyResetAt = task.ResetRef
			aw.LastWarmupStatus = "quota_exhausted"
			aw.LastWarmupMessage = "周限或 5h 仍处于耗尽状态"
			e.store.SetAccountWarmup(task.StateKey, aw)
			e.store.RemovePendingWarmup(task.StateKey, task.Reason)
			return
		}
		if isSnapshotFiveHourActive(snap, e.cfg.WatchGroups, now) {
			aw.LastWarmupAt = now
			aw.LastWarmupReason = "weekly_reset"
			aw.LastWarmupStatus = "skipped_active"
			aw.LastWarmupMessage = "5h 窗口已在运行中，智能跳过周限预热"
			aw.LastWeeklyResetAt = task.ResetRef
			aw.WeeklyRetryCount = 0
			e.store.SetAccountWarmup(task.StateKey, aw)
			e.store.RemovePendingWarmup(task.StateKey, task.Reason)
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "warmup_skipped_active",
				AuthID:  task.StateKey,
				Email:   target.Display,
				Message: "周限刷新预热检查：5h 窗口已在倒计时，智能跳过不浪费额度",
			})
			return
		}
	}

	res := e.executeTargetWarmup(ctx, *target, ws, "weekly_reset", now)
	aw = e.store.GetAccountWarmup(task.StateKey)
	aw.LastWeeklyAttemptAt = now
	switch res.Status {
	case "succeeded", "dry_run", "quota_exhausted":
		aw.LastWeeklyResetAt = task.ResetRef
		aw.WeeklyRetryCount = 0
		e.store.SetAccountWarmup(task.StateKey, aw)
		e.store.RemovePendingWarmup(task.StateKey, task.Reason)
	default:
		if e.isCircuitBroken(task.StateKey) {
			aw.LastWeeklyResetAt = task.ResetRef
			e.store.SetAccountWarmup(task.StateKey, aw)
			e.store.RemovePendingWarmup(task.StateKey, task.Reason)
			return
		}
		aw.WeeklyRetryCount++
		if aw.WeeklyRetryCount >= warmupMaxWeeklyRetry {
			aw.LastWeeklyResetAt = task.ResetRef
			e.store.SetAccountWarmup(task.StateKey, aw)
			e.store.RemovePendingWarmup(task.StateKey, task.Reason)
		} else {
			e.store.SetAccountWarmup(task.StateKey, aw)
			task.NotBefore = now.Add(e.retryStepDur)
			e.store.UpsertPendingWarmup(task)
		}
	}
}

func (e *GuardEngine) processPreworkBatchStep(ctx context.Context, batch *PreworkBatchState, ws WarmupSettings, now time.Time) {
	if batch.Satisfied >= batch.TargetCount {
		batch.Completed = true
		e.store.SetPreworkBatch(batch)
		return
	}

	targets := e.listWarmupTargets()
	eligible := e.eligiblePreworkTargets(targets, batch.TriedKeys)
	if len(eligible) == 0 {
		batch.Completed = true
		e.store.SetPreworkBatch(batch)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "warmup_prework_completed",
			Message: fmt.Sprintf("预热批次 %s 已结束：完成/跳过 %d/%d 个账号（已无更多候选账号）", batch.RunKey, batch.Satisfied, batch.TargetCount),
		})
		return
	}

	e.sortPreworkCandidates(eligible, now)
	target := eligible[0]
	batch.TriedKeys = append(batch.TriedKeys, target.StateKey)

	// 1. Local debounce check: recently warmed within 4.5h counts as satisfied with 0 requests.
	aw := e.store.GetAccountWarmup(target.StateKey)
	if !aw.LastWarmupAt.IsZero() && now.Sub(aw.LastWarmupAt) < warmupDebounceWindow && aw.LastWarmupStatus == "succeeded" {
		aw.LastPreworkDate = batch.Date
		aw.LastWarmupStatus = "skipped_active"
		aw.LastWarmupMessage = "4.5 小时内已预热成功，智能跳过"
		e.store.SetAccountWarmup(target.StateKey, aw)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "warmup_skipped_active",
			AuthID:  target.StateKey,
			Email:   target.Display,
			Message: "上班前预热：4.5 小时内已预热成功，智能跳过不重复消耗额度",
		})
		batch.Satisfied++
		if batch.Satisfied >= batch.TargetCount {
			batch.Completed = true
		} else {
			batch.NextSlotAt = now
		}
		e.store.SetPreworkBatch(batch)
		return
	}

	// 2. Single pre-check quota snapshot.
	snap, err := e.probeWarmupTarget(ctx, target, "warmup_precheck")
	if err != nil {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "warn",
			Action:  "warmup_precheck_failed",
			AuthID:  target.StateKey,
			Email:   target.Display,
			Message: fmt.Sprintf("预热前置检测失败，将顺延尝试下一账号: %v", err),
		})
		batch.NextSlotAt = now.Add(e.retryStepDur)
		e.store.SetPreworkBatch(batch)
		return
	}
	if snap != nil {
		if evaluateExhaustion(*snap, e.cfg, now).ShouldDisable {
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "warmup_skipped_exhausted",
				AuthID:  target.StateKey,
				Email:   target.Display,
				Message: "预热前置检测发现额度已耗尽（已交由守卫禁用），将顺延尝试下一账号",
			})
			batch.NextSlotAt = now.Add(e.retryStepDur)
			e.store.SetPreworkBatch(batch)
			return
		}
		if isSnapshotFiveHourActive(snap, e.cfg.WatchGroups, now) {
			aw = e.store.GetAccountWarmup(target.StateKey)
			aw.LastPreworkDate = batch.Date
			aw.LastWarmupReason = "prework"
			aw.LastWarmupStatus = "skipped_active"
			aw.LastWarmupMessage = "5h 窗口已在运行中，智能跳过"
			e.store.SetAccountWarmup(target.StateKey, aw)
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "warmup_skipped_active",
				AuthID:  target.StateKey,
				Email:   target.Display,
				Message: "上班前预热：5h 窗口已在倒计时，智能跳过不浪费额度",
			})
			batch.Satisfied++
			if batch.Satisfied >= batch.TargetCount {
				batch.Completed = true
			} else {
				batch.NextSlotAt = now
			}
			e.store.SetPreworkBatch(batch)
			return
		}
	}

	// 3. Execute warmup generation.
	res := e.executeTargetWarmup(ctx, target, ws, "prework", now)
	switch res.Status {
	case "succeeded", "dry_run":
		aw = e.store.GetAccountWarmup(target.StateKey)
		aw.LastPreworkDate = batch.Date
		e.store.SetAccountWarmup(target.StateKey, aw)
		batch.Satisfied++
		if batch.Satisfied >= batch.TargetCount {
			batch.Completed = true
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "warmup_prework_completed",
				Message: fmt.Sprintf("预热批次 %s 已完成：成功/跳过 %d/%d 个账号", batch.RunKey, batch.Satisfied, batch.TargetCount),
			})
		} else {
			batch.NextSlotAt = now.Add(time.Duration(ws.StaggerMinutes)*time.Minute + e.randomJitter())
		}
	default:
		batch.NextSlotAt = now.Add(e.retryStepDur)
	}
	e.store.SetPreworkBatch(batch)
}

func (e *GuardEngine) executeTargetWarmup(ctx context.Context, target warmupTarget, ws WarmupSettings, reason string, now time.Time) *WarmupRunResult {
	res := &WarmupRunResult{
		StateKey: target.StateKey,
		Email:    target.Display,
	}
	if e.cfg.DryRun {
		res.Status = "dry_run"
		res.Model = firstNonEmptyStr(ws.Model, "auto")
		res.Message = fmt.Sprintf("[试运行] 将向 %s 发送 %s 预热请求（不实际消耗额度）", target.Display, reason)
		aw := e.store.GetAccountWarmup(target.StateKey)
		aw.LastWarmupAt = now
		aw.LastWarmupReason = reason
		aw.LastWarmupStatus = "dry_run"
		aw.LastWarmupModel = res.Model
		aw.LastWarmupMessage = res.Message
		e.store.SetAccountWarmup(target.StateKey, aw)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "warmup_dry_run",
			AuthID:  target.StateKey,
			Email:   target.Display,
			Message: res.Message,
		})
		return res
	}

	timeoutSec := maxInt(e.cfg.RequestTimeoutSeconds, 45)
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	prompt := generateWarmupPrompt(e.cfg.WatchGroups)
	var (
		usedModel   string
		totalTokens int64
		err         error
	)

	switch target.Source {
	case sourceECPAACP:
		profileDir, isolated := acpAccountProfileDir(target.ACPRoot, target.ACPAccount)
		usedModel, totalTokens, err = e.agy.RunWarmup(timeoutCtx, e.cfg.AgyBinaryPath, agyExecOptions{
			ProfileDir: profileDir,
			Isolated:   isolated,
			ProxyURL:   target.ACPAccount.ProxyURL,
		}, ws.Model, e.cfg.WatchGroups, prompt)
		var qe *WarmupQuotaExhaustedError
		if errors.As(err, &qe) {
			_, _ = e.ProbeACPAccount(ctx, target.ACPAccount.ID, "warmup_quota")
		}

	case sourceAgyRelay:
		usedModel, totalTokens, err = e.executeAgyRelayWarmup(timeoutCtx, ctx, target.AuthEntry, ws.Model, prompt)

	default:
		usedModel, totalTokens, err = e.executeNativeWarmup(timeoutCtx, ctx, target.AuthEntry, ws.Model, prompt)
	}

	aw := e.store.GetAccountWarmup(target.StateKey)
	aw.LastWarmupAt = now
	aw.LastWarmupReason = reason
	aw.LastWarmupModel = usedModel

	if err != nil {
		var ve *ValidationRequiredError
		if errors.As(err, &ve) {
			e.recordProbeError(target.StateKey, "warmup", ve)
			res.Status = "failed"
			res.Model = usedModel
			res.Message = fmt.Sprintf("预热触发风控熔断: %v", ve)
			aw.LastWarmupStatus = "failed"
			aw.LastWarmupMessage = res.Message
			e.store.SetAccountWarmup(target.StateKey, aw)
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "error",
				Action:  "warmup_circuit_broken",
				AuthID:  target.StateKey,
				Email:   target.Display,
				Message: res.Message,
			})
			return res
		}
		var qe *WarmupQuotaExhaustedError
		if errors.As(err, &qe) {
			res.Status = "quota_exhausted"
			res.Model = usedModel
			res.Message = fmt.Sprintf("预热命中限额（已触发守卫检测）: %s", qe.Message)
			aw.LastWarmupStatus = "quota_exhausted"
			aw.LastWarmupMessage = res.Message
			e.store.SetAccountWarmup(target.StateKey, aw)
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "warn",
				Action:  "warmup_quota_exhausted",
				AuthID:  target.StateKey,
				Email:   target.Display,
				Message: res.Message,
			})
			return res
		}
		res.Status = "failed"
		res.Model = usedModel
		res.Message = fmt.Sprintf("预热失败: %v", err)
		aw.LastWarmupStatus = "failed"
		aw.LastWarmupMessage = res.Message
		e.store.SetAccountWarmup(target.StateKey, aw)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "warn",
			Action:  "warmup_failed",
			AuthID:  target.StateKey,
			Email:   target.Display,
			Message: res.Message,
		})
		return res
	}

	res.Status = "succeeded"
	res.Model = usedModel
	res.TotalTokens = totalTokens
	res.Message = fmt.Sprintf("预热成功（%s，model=%s，tokens=%d）", reason, usedModel, totalTokens)
	aw.LastWarmupStatus = "succeeded"
	aw.LastWarmupMessage = res.Message
	e.store.SetAccountWarmup(target.StateKey, aw)
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "info",
		Action:  "warmup_succeeded",
		AuthID:  target.StateKey,
		Email:   target.Display,
		Message: res.Message,
	})

	// Wait briefly and refresh the quota snapshot to persist the newly started 5h/weekly reset times.
	if e.postWarmupDelay > 0 {
		timer := time.NewTimer(e.postWarmupDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return res
		case <-timer.C:
		}
	}
	_, _ = e.probeWarmupTarget(ctx, target, "warmup_postcheck")
	return res
}

func (e *GuardEngine) executeAgyRelayWarmup(ctx, rootCtx context.Context, entry cpasdk.HostAuthFileEntry, modelOverride, prompt string) (string, int64, error) {
	candidates := e.buildWarmupModelCandidates(entry.Provider, "agy-relay/", modelOverride)
	if len(candidates) > 0 && e.call != nil {
		used, tokens, fallbackToCLI, err := e.executeViaHostModel(ctx, entry, candidates, prompt)
		if err == nil {
			return used, tokens, nil
		}
		var qe *WarmupQuotaExhaustedError
		if errors.As(err, &qe) {
			_, _ = e.ProbeAgyRelayAccount(rootCtx, entry.ID, entry.AuthIndex, "warmup_quota")
			return used, 0, err
		}
		if !fallbackToCLI {
			return used, 0, err
		}
	}

	var doc cpasdk.HostAuthGetResponse
	if err := e.call(cpasdk.MethodHostAuthGet, cpasdk.HostAuthGetRequest{AuthIndex: entry.AuthIndex}, &doc); err != nil {
		return "", 0, err
	}
	homeDir := extractAgyRelayHome(doc.JSON)
	used, tokens, err := e.agy.RunWarmup(ctx, e.cfg.AgyBinaryPath, agyExecOptions{
		ProfileDir: homeDir,
		Isolated:   homeDir != "",
	}, modelOverride, e.cfg.WatchGroups, prompt)
	var qe *WarmupQuotaExhaustedError
	if errors.As(err, &qe) {
		_, _ = e.ProbeAgyRelayAccount(rootCtx, entry.ID, entry.AuthIndex, "warmup_quota")
	}
	return used, tokens, err
}

func (e *GuardEngine) executeNativeWarmup(ctx, rootCtx context.Context, entry cpasdk.HostAuthFileEntry, modelOverride, prompt string) (string, int64, error) {
	candidates := e.buildWarmupModelCandidates(entry.Provider, "", modelOverride)
	if len(candidates) == 0 {
		for _, def := range []string{"gemini-2.5-flash", "gemini-3-flash"} {
			if isSuitableWarmupModel(def, e.cfg.WatchGroups) {
				candidates = append(candidates, def)
			}
		}
	}
	if len(candidates) > 0 && e.call != nil {
		used, tokens, fallbackToHTTP, err := e.executeViaHostModel(ctx, entry, candidates, prompt)
		if err == nil {
			return used, tokens, nil
		}
		var qe *WarmupQuotaExhaustedError
		if errors.As(err, &qe) {
			_, _ = e.ProbeOne(rootCtx, entry.ID, entry.AuthIndex, "warmup_quota")
			return used, 0, err
		}
		if !fallbackToHTTP {
			return used, 0, err
		}
	}

	var doc cpasdk.HostAuthGetResponse
	if err := e.call(cpasdk.MethodHostAuthGet, cpasdk.HostAuthGetRequest{AuthIndex: entry.AuthIndex}, &doc); err != nil {
		return "", 0, err
	}
	accessToken, projectID := extractAntigravityMaterial(doc.JSON)
	if projectID == "" {
		projectID = entry.ProjectID
	}
	model := firstNonEmptyStr(stripModelPrefix(modelOverride), pickBestWarmupModel(candidates, e.cfg.WatchGroups), "gemini-2.5-flash")
	tokens, err := executeNativeAntigravityWarmup(ctx, e.call, accessToken, projectID, model, prompt)
	var qe *WarmupQuotaExhaustedError
	if errors.As(err, &qe) {
		_, _ = e.ProbeOne(rootCtx, entry.ID, entry.AuthIndex, "warmup_quota")
	}
	return model, tokens, err
}

func (e *GuardEngine) executeViaHostModel(ctx context.Context, entry cpasdk.HostAuthFileEntry, candidates []string, prompt string) (usedModel string, totalTokens int64, canFallback bool, err error) {
	_ = ctx
	limit := len(candidates)
	if limit > 2 {
		limit = 2
	}
	var lastErr error
	for _, model := range candidates[:limit] {
		payload, _ := json.Marshal(map[string]any{
			"model":    model,
			"stream":   false,
			"messages": []map[string]string{{"role": "user", "content": prompt}},
		})
		req := cpasdk.HostModelExecutionRequest{
			EntryProtocol:  "openai",
			ExitProtocol:   "openai",
			Model:          model,
			Stream:         false,
			Body:           payload,
			Headers:        http.Header{"Content-Type": {"application/json"}},
			Query:          url.Values{},
			ForcedProvider: entry.Provider,
			AuthID:         entry.ID,
		}
		var resp cpasdk.HostModelExecutionResponse
		callErr := e.call(cpasdk.MethodHostModelExecute, req, &resp)
		if callErr != nil {
			errLower := strings.ToLower(callErr.Error())
			if strings.Contains(errLower, "unsupported host callback") || strings.Contains(errLower, "host model executor is unavailable") {
				return model, 0, true, callErr
			}
			if strings.Contains(strings.ToUpper(callErr.Error()), "VALIDATION_REQUIRED") {
				return model, 0, false, &ValidationRequiredError{Reason: "VALIDATION_REQUIRED", Message: truncateText(callErr.Error(), 240)}
			}
			if strings.Contains(strings.ToUpper(callErr.Error()), "TOS_VIOLATION") {
				return model, 0, false, &ValidationRequiredError{Reason: "TOS_VIOLATION", Message: truncateText(callErr.Error(), 240)}
			}
			if looksLikeQuotaError(callErr.Error()) || strings.Contains(errLower, "429") {
				return model, 0, false, &WarmupQuotaExhaustedError{Message: truncateText(callErr.Error(), 200)}
			}
			lastErr = callErr
			if isModelNotFoundError(errLower) {
				continue
			}
			return model, 0, false, callErr
		}

		bodyStr := string(resp.Body)
		if resp.StatusCode == http.StatusForbidden {
			if ve := parseValidationError(resp.Body); ve != nil {
				return model, 0, false, ve
			}
			upper := strings.ToUpper(bodyStr)
			if strings.Contains(upper, "VALIDATION_REQUIRED") {
				return model, 0, false, &ValidationRequiredError{Reason: "VALIDATION_REQUIRED", Message: truncateText(bodyStr, 240)}
			}
			if strings.Contains(upper, "TOS_VIOLATION") {
				return model, 0, false, &ValidationRequiredError{Reason: "TOS_VIOLATION", Message: truncateText(bodyStr, 240)}
			}
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return model, 0, false, &WarmupQuotaExhaustedError{Message: truncateText(bodyStr, 200)}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if looksLikeQuotaError(bodyStr) {
				return model, 0, false, &WarmupQuotaExhaustedError{Message: truncateText(bodyStr, 200)}
			}
			lastErr = fmt.Errorf("host.model.execute returned HTTP %d: %s", resp.StatusCode, truncateText(bodyStr, 200))
			if isModelNotFoundError(strings.ToLower(bodyStr)) {
				continue
			}
			return model, 0, false, lastErr
		}

		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				TotalTokens      int64 `json:"total_tokens"`
			} `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		_ = json.Unmarshal(resp.Body, &parsed)
		if len(parsed.Error) > 0 && string(parsed.Error) != "null" {
			errStr := string(parsed.Error)
			if looksLikeQuotaError(errStr) {
				return model, 0, false, &WarmupQuotaExhaustedError{Message: truncateText(errStr, 200)}
			}
			return model, 0, false, fmt.Errorf("warmup model error: %s", truncateText(errStr, 200))
		}
		content := ""
		if len(parsed.Choices) > 0 {
			content = parsed.Choices[0].Message.Content
		}
		if looksLikeQuotaError(content) || looksLikeQuotaError(bodyStr) {
			return model, 0, false, &WarmupQuotaExhaustedError{Message: truncateText(firstNonEmptyStr(content, bodyStr), 200)}
		}
		tokens := parsed.Usage.TotalTokens
		if tokens == 0 {
			tokens = parsed.Usage.PromptTokens + parsed.Usage.CompletionTokens
		}
		if tokens == 0 && strings.TrimSpace(content) == "" {
			return model, 0, false, errors.New("warmup model returned empty response with 0 tokens")
		}
		return model, tokens, false, nil
	}
	return "", 0, false, lastErr
}

func executeNativeAntigravityWarmup(ctx context.Context, call hostCaller, accessToken, projectID, model, prompt string) (int64, error) {
	accessToken = strings.TrimSpace(accessToken)
	projectID = strings.TrimSpace(projectID)
	if accessToken == "" {
		return 0, errors.New("missing access_token in antigravity credential")
	}
	if projectID == "" {
		return 0, errors.New("missing project_id in antigravity credential")
	}
	body, _ := json.Marshal(map[string]any{
		"project":     projectID,
		"model":       model,
		"userAgent":   "antigravity",
		"requestType": "agent",
		"requestId":   fmt.Sprintf("agent-%016x%016x", rand.Uint64(), rand.Uint64()),
		"request": map[string]any{
			"sessionId": "-" + strconv.FormatUint(rand.Uint64()&0x7FFFFFFFFFFFFFFF, 10),
			"contents": []map[string]any{
				{"role": "user", "parts": []map[string]string{{"text": prompt}}},
			},
			"generationConfig": map[string]any{
				"temperature": 0.7,
			},
		},
	})

	var lastErr error
	for _, endpoint := range antigravityGenerateURLs {
		resp, err := postAntigravityEndpoint(ctx, call, endpoint, accessToken, body)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusForbidden {
			if ve := parseValidationError(resp.Body); ve != nil {
				return 0, ve
			}
			lastErr = errors.New("native warmup returned 403 forbidden")
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || looksLikeQuotaError(string(resp.Body)) {
			return 0, &WarmupQuotaExhaustedError{Message: truncateText(string(resp.Body), 200)}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("native warmup returned HTTP %d", resp.StatusCode)
			continue
		}
		var parsed struct {
			Response struct {
				UsageMetadata struct {
					PromptTokenCount     int64 `json:"promptTokenCount"`
					CandidatesTokenCount int64 `json:"candidatesTokenCount"`
					ThoughtsTokenCount   int64 `json:"thoughtsTokenCount"`
					TotalTokenCount      int64 `json:"totalTokenCount"`
				} `json:"usageMetadata"`
			} `json:"response"`
		}
		_ = json.Unmarshal(resp.Body, &parsed)
		u := parsed.Response.UsageMetadata
		total := u.TotalTokenCount
		if total == 0 {
			total = u.PromptTokenCount + u.CandidatesTokenCount + u.ThoughtsTokenCount
		}
		return total, nil
	}
	if lastErr == nil {
		lastErr = errors.New("native warmup unavailable")
	}
	return 0, lastErr
}

func (e *GuardEngine) buildWarmupModelCandidates(provider, defaultPrefix, modelOverride string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, 8)
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			return
		}
		seen[m] = true
		out = append(out, m)
	}

	if override := strings.TrimSpace(modelOverride); override != "" {
		bare := stripModelPrefix(override)
		if defaultPrefix != "" && !strings.Contains(override, "/") {
			add(defaultPrefix + bare)
		}
		add(override)
		add(bare)
		return out
	}

	discovered := make([]string, 0)
	if e.call != nil {
		var cat cpasdk.HostModelCatalogResponse
		if err := e.call(cpasdk.MethodHostModelCatalog, cpasdk.HostModelCatalogRequest{Provider: provider}, &cat); err == nil {
			for _, m := range cat.Models {
				discovered = append(discovered, m.ID)
			}
		}
		if len(discovered) == 0 {
			if err := e.call(cpasdk.MethodHostModelCatalog, cpasdk.HostModelCatalogRequest{}, &cat); err == nil {
				for _, m := range cat.Models {
					if defaultPrefix == "" || strings.HasPrefix(strings.ToLower(m.ID), strings.ToLower(defaultPrefix)) || strings.Contains(strings.ToLower(m.OwnedBy), "antigravity") {
						discovered = append(discovered, m.ID)
					}
				}
			}
		}
	}
	if obs := e.observedModel(provider); obs != "" {
		discovered = append(discovered, obs)
	}

	filtered := make([]string, 0, len(discovered))
	seenBare := make(map[string]bool)
	for _, m := range discovered {
		if !isSuitableWarmupModel(m, e.cfg.WatchGroups) {
			continue
		}
		if seenBare[m] {
			continue
		}
		seenBare[m] = true
		filtered = append(filtered, m)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		si, sj := warmupModelScore(filtered[i]), warmupModelScore(filtered[j])
		if si != sj {
			return si < sj
		}
		return filtered[i] < filtered[j]
	})
	for _, m := range filtered {
		add(m)
	}
	return out
}

func (e *GuardEngine) observedModel(provider string) string {
	key := strings.ToLower(strings.TrimSpace(provider))
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.observedModels[key]
}

func (e *GuardEngine) listWarmupTargets() []warmupTarget {
	var list cpasdk.HostAuthListResponse
	if e.call != nil {
		_ = e.call(cpasdk.MethodHostAuthList, struct{}{}, &list)
	}
	targets := make([]warmupTarget, 0)
	acpRoot := e.discoverACPRoot(list.Files)
	if acpRoot != "" {
		if reg, _, err := readACPRegistry(acpRoot); err == nil {
			for _, acc := range reg.Accounts {
				if !acc.isSaved() {
					continue
				}
				targets = append(targets, warmupTarget{
					Source:     sourceECPAACP,
					StateKey:   acpAccountKey(acc.ID),
					Display:    firstNonEmptyStr(acc.Email, acc.Label, acc.ID),
					Enabled:    acc.isEnabled(),
					ACPRoot:    acpRoot,
					ACPAccount: acc,
				})
			}
		}
	}
	for _, f := range list.Files {
		if f.RuntimeOnly {
			continue
		}
		prov := firstNonEmptyStr(f.Provider, f.Type)
		switch {
		case isAgyRelayProvider(prov):
			targets = append(targets, warmupTarget{
				Source:    sourceAgyRelay,
				StateKey:  agyRelayAccountKey(f.ID),
				Display:   firstNonEmptyStr(f.Email, f.Label, f.Name, f.ID),
				Enabled:   !f.Disabled,
				AuthEntry: f,
			})
		case isAntigravityProvider(prov):
			targets = append(targets, warmupTarget{
				Source:    sourceNative,
				StateKey:  f.ID,
				Display:   firstNonEmptyStr(f.Email, f.Label, f.Name, f.ID),
				Enabled:   !f.Disabled,
				AuthEntry: f,
			})
		}
	}
	return targets
}

func (e *GuardEngine) eligiblePreworkTargets(targets []warmupTarget, tried []string) []warmupTarget {
	triedSet := make(map[string]bool, len(tried))
	for _, k := range tried {
		triedSet[k] = true
	}
	out := make([]warmupTarget, 0, len(targets))
	for _, t := range targets {
		if !t.Enabled || triedSet[t.StateKey] || e.isCircuitBroken(t.StateKey) {
			continue
		}
		if _, managed := e.store.GetDisabled(t.StateKey); managed {
			continue
		}
		if e.store.GetAccountWarmup(t.StateKey).Paused {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (e *GuardEngine) sortPreworkCandidates(eligible []warmupTarget, now time.Time) {
	sort.SliceStable(eligible, func(i, j int) bool {
		ri := e.getRuntimeCopy(eligible[i].StateKey)
		rj := e.getRuntimeCopy(eligible[j].StateKey)
		ai := ri != nil && ri.Snapshot != nil && !ri.LastProbeAt.IsZero() && now.Sub(ri.LastProbeAt) < warmupDebounceWindow && isSnapshotFiveHourActive(ri.Snapshot, e.cfg.WatchGroups, now)
		aj := rj != nil && rj.Snapshot != nil && !rj.LastProbeAt.IsZero() && now.Sub(rj.LastProbeAt) < warmupDebounceWindow && isSnapshotFiveHourActive(rj.Snapshot, e.cfg.WatchGroups, now)
		if ai != aj {
			return ai
		}
		wi := targetGroupWeeklyRemaining(ri, e.cfg.WatchGroups)
		wj := targetGroupWeeklyRemaining(rj, e.cfg.WatchGroups)
		if wi != wj {
			return wi > wj
		}
		return eligible[i].StateKey < eligible[j].StateKey
	})
}

func (e *GuardEngine) probeWarmupTarget(ctx context.Context, t warmupTarget, trigger string) (*QuotaSnapshot, error) {
	switch t.Source {
	case sourceECPAACP:
		return e.ProbeACPAccount(ctx, t.ACPAccount.ID, trigger)
	case sourceAgyRelay:
		return e.ProbeAgyRelayAccount(ctx, t.AuthEntry.ID, t.AuthEntry.AuthIndex, trigger)
	default:
		return e.ProbeOne(ctx, t.AuthEntry.ID, t.AuthEntry.AuthIndex, trigger)
	}
}

func (e *GuardEngine) isCircuitBroken(stateKey string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.runtime[stateKey]
	return st != nil && st.CircuitBroken
}

func (e *GuardEngine) getRuntimeCopy(stateKey string) *AccountRuntimeState {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.runtime[stateKey]
	if st == nil {
		return nil
	}
	cp := *st
	return &cp
}

func (e *GuardEngine) randomJitter() time.Duration {
	if e.maxJitterDur <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(e.maxJitterDur)))
}

func (e *GuardEngine) weeklyGraceDelay() time.Duration {
	return e.weeklyBaseGraceDur + e.randomJitter()
}

func (e *GuardEngine) buildWarmupStatusSummary(now time.Time) warmupStatusSummary {
	ws := e.EffectiveWarmupSettings()
	sum := warmupStatusSummary{
		Settings:     ws,
		PreworkBatch: e.store.GetPreworkBatch(),
		PendingCount: len(e.store.ListPendingWarmups()),
	}
	if ws.PreworkEnabled {
		if next, ok := nextPreworkRunTime(ws, now); ok {
			sum.NextPreworkAt = next.Format("2006-01-02 15:04") + " (" + ws.Timezone + ")"
		}
	}
	return sum
}

func nextPreworkRunTime(ws WarmupSettings, now time.Time) (time.Time, bool) {
	loc, err := time.LoadLocation(ws.Timezone)
	if err != nil {
		return time.Time{}, false
	}
	hour, min, _, err := normalizePreworkTime(ws.PreworkTime)
	if err != nil {
		return time.Time{}, false
	}
	days, _, err := parseWarmupWeekdays(ws.PreworkDays)
	if err != nil || len(days) == 0 {
		return time.Time{}, false
	}
	localNow := now.In(loc)
	for offset := 0; offset <= 7; offset++ {
		day := localNow.AddDate(0, 0, offset)
		if !days[day.Weekday()] {
			continue
		}
		candidate := time.Date(day.Year(), day.Month(), day.Day(), hour, min, 0, 0, loc)
		if candidate.After(localNow) {
			return candidate, true
		}
	}
	return time.Time{}, false
}

func resolvePreworkTargetCount(ws WarmupSettings, eligibleCount int) int {
	switch ws.PreworkMode {
	case "all":
		return eligibleCount
	case "count":
		if ws.PreworkCount < 1 {
			return 1
		}
		return ws.PreworkCount
	default:
		return 1
	}
}

func generateWarmupPrompt(watchGroups string) string {
	lang := warmupLanguages[rand.IntN(len(warmupLanguages))]
	concept := warmupConcepts[rand.IntN(len(warmupConcepts))]
	aspect := warmupAspects[rand.IntN(len(warmupAspects))]
	if watchGroups == "claude_gpt" {
		return fmt.Sprintf("In %s, briefly explain %s focusing on %s in 2 plain-text sentences. Do not call any tools.", lang, concept, aspect)
	}
	return fmt.Sprintf(
		"In %s, explain in depth how %s works with respect to %s, including concrete design trade-offs and examples. "+
			"Write at least 600 tokens across several well-structured paragraphs. "+
			"Respond directly in plain text only: do not call any tools, do not read files or run commands, do not summarize briefly, and do not stop early.",
		lang, concept, aspect,
	)
}

func stripModelPrefix(model string) string {
	m := strings.TrimSpace(model)
	lower := strings.ToLower(m)
	for _, p := range []string{"agy-relay/", "antigravity/", "acp/"} {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(m[len(p):])
		}
	}
	return m
}

func isSuitableWarmupModel(model, watchGroups string) bool {
	bare := strings.ToLower(stripModelPrefix(model))
	if bare == "" || bare == "default" {
		return false
	}
	for _, bad := range []string{"image", "imagen", "veo", "tts", "audio", "whisper", "embed", "moderation", "orchestrator"} {
		if strings.Contains(bare, bad) {
			return false
		}
	}
	isClaudeOrGPT := strings.Contains(bare, "claude") || strings.Contains(bare, "gpt") || strings.HasPrefix(bare, "o1") || strings.HasPrefix(bare, "o3") || strings.HasPrefix(bare, "o4")
	switch watchGroups {
	case "gemini":
		return strings.Contains(bare, "gemini") && !isClaudeOrGPT
	case "claude_gpt":
		return isClaudeOrGPT
	default:
		return true
	}
}

func warmupModelScore(model string) int {
	bare := strings.ToLower(stripModelPrefix(model))
	if strings.Contains(bare, "gemini") {
		isFlash := strings.Contains(bare, "flash")
		isLow := strings.Contains(bare, "-low") || strings.HasSuffix(bare, "low")
		isHeavy := strings.Contains(bare, "high") || strings.Contains(bare, "max") || strings.Contains(bare, "extra-high")
		switch {
		case isFlash && isLow:
			return 10
		case isFlash && !isHeavy:
			return 20
		case isFlash:
			return 30
		case isLow:
			return 40
		default:
			return 50
		}
	}
	if strings.Contains(bare, "haiku") {
		return 10
	}
	if strings.Contains(bare, "mini") {
		return 15
	}
	if strings.Contains(bare, "sonnet") {
		return 20
	}
	return 60
}

func pickBestWarmupModel(models []string, watchGroups string) string {
	candidates := make([]string, 0, len(models))
	for _, m := range models {
		if isSuitableWarmupModel(m, watchGroups) {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		si, sj := warmupModelScore(candidates[i]), warmupModelScore(candidates[j])
		if si != sj {
			return si < sj
		}
		return candidates[i] < candidates[j]
	})
	return candidates[0]
}

func isSnapshotFiveHourActive(snap *QuotaSnapshot, watchGroups string, now time.Time) bool {
	if snap == nil || len(snap.Groups) == 0 {
		return false
	}
	var keys []string
	switch watchGroups {
	case "gemini":
		keys = []string{"gemini"}
	case "claude_gpt":
		keys = []string{"claude_gpt"}
	default:
		if _, ok := snap.Groups["gemini"]; ok {
			keys = append(keys, "gemini")
		} else {
			for k := range snap.Groups {
				keys = append(keys, k)
			}
		}
	}
	for _, k := range keys {
		g, ok := snap.Groups[k]
		if !ok || g.FiveHour == nil {
			continue
		}
		if !g.FiveHour.ResetAt.After(now) {
			continue
		}
		if g.FiveHour.RemainingPercent < 99.9 {
			return true
		}
		if g.FiveHour.ResetAt.Sub(now) < warmupActiveMinLeft {
			return true
		}
	}
	return false
}

func targetGroupWeeklyWindow(snap *QuotaSnapshot, watchGroups string) *QuotaWindow {
	if snap == nil || len(snap.Groups) == 0 {
		return nil
	}
	switch watchGroups {
	case "gemini":
		if g, ok := snap.Groups["gemini"]; ok {
			return g.Weekly
		}
		return nil
	case "claude_gpt":
		if g, ok := snap.Groups["claude_gpt"]; ok {
			return g.Weekly
		}
		return nil
	default:
		if g, ok := snap.Groups["gemini"]; ok && g.Weekly != nil {
			return g.Weekly
		}
		for _, g := range snap.Groups {
			if g.Weekly != nil {
				return g.Weekly
			}
		}
		return nil
	}
}

func targetGroupWeeklyRemaining(rt *AccountRuntimeState, watchGroups string) float64 {
	if rt == nil || rt.Snapshot == nil {
		return 100.0
	}
	w := targetGroupWeeklyWindow(rt.Snapshot, watchGroups)
	if w == nil {
		return 100.0
	}
	return w.RemainingPercent
}

func isModelNotFoundError(lower string) bool {
	return strings.Contains(lower, "unknown model") ||
		strings.Contains(lower, "model not found") ||
		strings.Contains(lower, "unsupported model") ||
		strings.Contains(lower, "no such model")
}
