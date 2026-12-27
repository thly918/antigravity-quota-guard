package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"antigravity-quota-guard/cpasdk"
)

type hostCaller func(method string, request any, result any) error

type probeTask struct {
	source    string // sourceNative, sourceAgyRelay, sourceECPAACP
	stateKey  string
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
	agy   *agyRunner

	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup

	probeCh      chan probeTask
	warmupWakeCh chan struct{}
	warmupExecMu sync.Mutex

	postWarmupDelay    time.Duration
	weeklyBaseGraceDur time.Duration
	maxJitterDur       time.Duration
	retryStepDur       time.Duration

	mu                sync.Mutex
	runtime           map[string]*AccountRuntimeState // keyed by canonical stateKey
	lastTriggerAt     map[string]time.Time            // keyed by debounce key
	observedModels    map[string]string               // keyed by lowercase provider
	inFlight          map[string]bool
	enqueued          map[string]bool
	weeklyInitPending bool
}

func NewGuardEngine(cfg Config, call hostCaller, nowFn func() time.Time) *GuardEngine {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	store := NewStateStore(cfg.StateFile)
	hydrated := make(map[string]*AccountRuntimeState)
	for k, v := range store.RuntimeSnapshot() {
		vCopy := v
		hydrated[k] = &vCopy
	}
	return &GuardEngine{
		cfg:                cfg,
		call:               call,
		nowFn:              nowFn,
		store:              store,
		agy:                &agyRunner{},
		rootCtx:            ctx,
		rootCancel:         cancel,
		probeCh:            make(chan probeTask, 64),
		warmupWakeCh:       make(chan struct{}, 1),
		postWarmupDelay:    4 * time.Second,
		weeklyBaseGraceDur: 60 * time.Second,
		maxJitterDur:       90 * time.Second,
		retryStepDur:       3 * time.Minute,
		runtime:            hydrated,
		lastTriggerAt:      make(map[string]time.Time),
		observedModels:     make(map[string]string),
		inFlight:           make(map[string]bool),
		enqueued:           make(map[string]bool),
	}
}

func (e *GuardEngine) Start() {
	if !e.cfg.Enabled {
		return
	}
	ws := e.EffectiveWarmupSettings()
	e.logHost("info", "antigravity-quota-guard started", map[string]any{
		"version":                    pluginVersion,
		"watch_groups":               e.cfg.WatchGroups,
		"disable_on_weekly":          e.cfg.DisableOnWeeklyExhausted,
		"trigger_on_zero_tokens":     e.cfg.TriggerOnZeroTokens,
		"probe_on_startup":           e.cfg.ProbeOnStartup,
		"active_lazy_probe":          e.cfg.ActiveLazyProbe,
		"warmup_prework_enabled":     ws.PreworkEnabled,
		"warmup_prework_time":        ws.PreworkTime,
		"warmup_prework_mode":        ws.PreworkMode,
		"warmup_weekly_reset":        ws.WeeklyResetEnabled,
		"dry_run":                    e.cfg.DryRun,
		"managed_disabled_on_launch": len(e.store.ListDisabled()),
	})

	e.wg.Add(4)
	go e.initializeOnStart()
	go e.probeWorker()
	go e.resetTimerLoop()
	go e.warmupWorker()
}

func (e *GuardEngine) initializeOnStart() {
	defer e.wg.Done()
	now := e.now()

	if err := e.store.EnsureInitialized(); err != nil {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "warn",
			Action:  "init_warning",
			Message: fmt.Sprintf("状态文件初始化失败（重启后托管计时可能丢失）: %v", err),
		})
	}

	var list cpasdk.HostAuthListResponse
	if e.call != nil {
		_ = e.call(cpasdk.MethodHostAuthList, struct{}{}, &list)
	}
	acpRoot := e.discoverACPRoot(list.Files)
	acpCount := 0
	if acpRoot != "" {
		if reg, _, err := readACPRegistry(acpRoot); err == nil {
			for _, acc := range reg.Accounts {
				if acc.isSaved() {
					acpCount++
				}
			}
		}
	}
	relayCount := 0
	nativeCount := 0
	for _, f := range list.Files {
		if f.RuntimeOnly {
			continue
		}
		prov := firstNonEmptyStr(f.Provider, f.Type)
		if isAgyRelayProvider(prov) {
			relayCount++
		} else if isAntigravityProvider(prov) {
			nativeCount++
		}
	}

	agyInfo := "未检测"
	if acpCount > 0 || relayCount > 0 || e.cfg.AgyBinaryPath != "" {
		inspectCtx, cancel := context.WithTimeout(e.rootCtx, 5*time.Second)
		bin, ver, _, err := e.agy.inspect(inspectCtx, e.cfg.AgyBinaryPath)
		cancel()
		if err == nil {
			agyInfo = fmt.Sprintf("%s (%s)", bin, ver)
		} else {
			agyInfo = "不可用: " + err.Error()
		}
	}

	managedCount := len(e.store.ListDisabled())
	e.store.AddEvent(AuditEvent{
		Time:   now,
		Level:  "info",
		Action: "startup_initialized",
		Message: fmt.Sprintf(
			"插件初始化完成 v%s：发现 AgyRelay=%d / ECPA ACP=%d / Native=%d，恢复托管禁用=%d，agy=%s，0-Token触发=%v",
			pluginVersion, relayCount, acpCount, nativeCount, managedCount, agyInfo, e.cfg.TriggerOnZeroTokens,
		),
	})

	// Immediately reconcile any managed disables whose reset window elapsed offline.
	newlyEnabled := e.ReconcileDueEnabled(e.rootCtx)
	e.evaluateWarmupSchedules(newlyEnabled)

	if e.cfg.ProbeOnStartup {
		_, _ = e.ProbeAllEnabled(e.rootCtx, "startup", 2*time.Second)
	} else if e.EffectiveWarmupSettings().WeeklyResetEnabled {
		e.probeMissingSnapshots(e.rootCtx, "weekly_init", 2*time.Second)
	}
}

type ProbeAllSummary struct {
	Probed  int      `json:"probed"`
	Failed  int      `json:"failed"`
	Skipped int      `json:"skipped"`
	Errors  []string `json:"errors,omitempty"`
}

// ProbeAllEnabled sequentially probes every currently enabled Antigravity account
// with a stagger delay between accounts to avoid burst traffic.
func (e *GuardEngine) ProbeAllEnabled(ctx context.Context, trigger string, stagger time.Duration) (ProbeAllSummary, error) {
	var summary ProbeAllSummary
	var list cpasdk.HostAuthListResponse
	if e.call != nil {
		if err := e.call(cpasdk.MethodHostAuthList, struct{}{}, &list); err != nil {
			return summary, err
		}
	}

	type target struct {
		source    string
		stateKey  string
		authID    string
		authIndex string
	}
	targets := make([]target, 0)

	acpRoot := e.discoverACPRoot(list.Files)
	if acpRoot != "" {
		if reg, _, err := readACPRegistry(acpRoot); err == nil {
			for _, acc := range reg.Accounts {
				if !acc.isSaved() {
					continue
				}
				if !acc.isEnabled() {
					summary.Skipped++
					continue
				}
				targets = append(targets, target{
					source:   sourceECPAACP,
					stateKey: acpAccountKey(acc.ID),
					authID:   acc.ID,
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
			if f.Disabled {
				summary.Skipped++
				continue
			}
			targets = append(targets, target{
				source:    sourceAgyRelay,
				stateKey:  agyRelayAccountKey(f.ID),
				authID:    f.ID,
				authIndex: f.AuthIndex,
			})
		case isAntigravityProvider(prov):
			if f.Disabled {
				summary.Skipped++
				continue
			}
			targets = append(targets, target{
				source:    sourceNative,
				stateKey:  f.ID,
				authID:    f.ID,
				authIndex: f.AuthIndex,
			})
		}
	}

	for idx, t := range targets {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		if idx > 0 && stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				return summary, ctx.Err()
			case <-timer.C:
			}
		}
		var err error
		switch t.source {
		case sourceECPAACP:
			_, err = e.ProbeACPAccount(ctx, t.authID, trigger)
		case sourceAgyRelay:
			_, err = e.ProbeAgyRelayAccount(ctx, t.authID, t.authIndex, trigger)
		default:
			_, err = e.ProbeOne(ctx, t.authID, t.authIndex, trigger)
		}
		if err != nil {
			summary.Failed++
			summary.Errors = append(summary.Errors, fmt.Sprintf("%s: %v", t.stateKey, err))
		} else {
			summary.Probed++
		}
	}
	return summary, nil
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
	// Skip non-generation requests such as count_tokens.
	if rec.Generate != nil && !*rec.Generate {
		return
	}

	now := e.now()
	cooldown := time.Duration(e.cfg.ProbeCooldownSeconds) * time.Second
	lazyInterval := time.Duration(e.cfg.LazyProbeIntervalMinutes) * time.Minute

	isACP := isECPAACPProvider(rec.Provider, rec.Model)
	isRelay := !isACP && isAgyRelayProvider(rec.Provider)
	isNative := !isACP && !isRelay && isAntigravityProvider(rec.Provider)
	if !isACP && !isRelay && !isNative {
		return
	}

	bareModel := strings.ToLower(strings.TrimSpace(rec.Model))
	bareModel = strings.TrimPrefix(bareModel, "acp/")
	bareModel = strings.TrimPrefix(bareModel, "agy-relay/")
	if !e.modelMatchesWatchGroups(bareModel) {
		return
	}
	if !rec.Failed && !isZeroTokenRecord(rec) && strings.TrimSpace(rec.Model) != "" {
		provKey := strings.ToLower(strings.TrimSpace(rec.Provider))
		e.mu.Lock()
		if e.observedModels == nil {
			e.observedModels = make(map[string]string)
		}
		e.observedModels[provKey] = strings.TrimSpace(rec.Model)
		e.mu.Unlock()
	}

	trigger := ""
	minInterval := cooldown
	switch {
	case rec.Failed && rec.Failure.StatusCode == 429:
		trigger = "429"
	case rec.Failed && looksLikeQuotaError(rec.Failure.Body):
		trigger = "error_quota"
	case limitHeadersExhausted(rec.ResponseHeaders, e.cfg):
		trigger = "limit_header"
	case e.cfg.TriggerOnZeroTokens && !rec.Failed && (isRelay || isNative) && isZeroTokenRecord(rec):
		// agy CLI / cpa-agy-relay may return "Individual quota reached... Resets in ..."
		// as a 200 OK assistant message with 0 input/output/total tokens.
		trigger = "zero_token"
	case e.cfg.ActiveLazyProbe && !rec.Failed:
		trigger = "lazy"
		minInterval = lazyInterval
	default:
		return
	}

	switch {
	case isACP:
		e.maybeEnqueueProbe(probeTask{
			source:   sourceECPAACP,
			stateKey: sourceECPAACP + ":pool",
			trigger:  trigger,
		}, minInterval, now)

	case isRelay:
		id := firstNonEmptyStr(rec.AuthID, rec.AuthIndex)
		if id == "" {
			return
		}
		e.maybeEnqueueProbe(probeTask{
			source:    sourceAgyRelay,
			stateKey:  agyRelayAccountKey(id),
			authID:    rec.AuthID,
			authIndex: rec.AuthIndex,
			trigger:   trigger,
		}, minInterval, now)

	case isNative:
		id := firstNonEmptyStr(rec.AuthID, rec.AuthIndex)
		if id == "" {
			return
		}
		e.maybeEnqueueProbe(probeTask{
			source:    sourceNative,
			stateKey:  id,
			authID:    rec.AuthID,
			authIndex: rec.AuthIndex,
			trigger:   trigger,
		}, minInterval, now)
	}
}

func (e *GuardEngine) maybeEnqueueProbe(task probeTask, minInterval time.Duration, now time.Time) {
	key := firstNonEmptyStr(task.stateKey, task.authID, task.authIndex)
	if key == "" {
		return
	}

	e.mu.Lock()
	if st := e.runtime[key]; st != nil && st.CircuitBroken {
		e.mu.Unlock()
		return
	}
	if lastAt, ok := e.lastTriggerAt[key]; ok && now.Sub(lastAt) < minInterval {
		e.mu.Unlock()
		return
	}
	if e.inFlight[key] || e.enqueued[key] {
		e.mu.Unlock()
		return
	}
	e.enqueued[key] = true
	e.lastTriggerAt[key] = now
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
			key := firstNonEmptyStr(task.stateKey, task.authID, task.authIndex)
			e.mu.Lock()
			delete(e.enqueued, key)
			e.inFlight[key] = true
			e.mu.Unlock()

			switch {
			case task.source == sourceECPAACP && task.stateKey == sourceECPAACP+":pool":
				e.probeACPPool(e.rootCtx, task.trigger)
				e.mu.Lock()
				e.ensureRuntimeLocked(key).LastProbeAt = e.now()
				e.mu.Unlock()
			case task.source == sourceECPAACP:
				_, _ = e.ProbeACPAccount(e.rootCtx, strings.TrimPrefix(task.stateKey, sourceECPAACP+":"), task.trigger)
			case task.source == sourceAgyRelay:
				_, _ = e.ProbeAgyRelayAccount(e.rootCtx, task.authID, task.authIndex, task.trigger)
			default:
				_, _ = e.ProbeOne(e.rootCtx, task.authID, task.authIndex, task.trigger)
			}

			e.mu.Lock()
			delete(e.inFlight, key)
			e.mu.Unlock()
		}
	}
}

func (e *GuardEngine) resetTimerLoop() {
	defer e.wg.Done()
	newlyEnabled := e.ReconcileDueEnabled(e.rootCtx)
	e.evaluateWarmupSchedules(newlyEnabled)

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.rootCtx.Done():
			return
		case <-ticker.C:
			newlyEnabled := e.ReconcileDueEnabled(e.rootCtx)
			e.evaluateWarmupSchedules(newlyEnabled)
		}
	}
}

func (e *GuardEngine) discoverACPRoot(authFiles []cpasdk.HostAuthFileEntry) string {
	hints := make([]string, 0, len(authFiles))
	for _, f := range authFiles {
		if f.Path != "" {
			hints = append(hints, f.Path)
		}
	}
	return resolveACPRoot(e.cfg.ACPRootDir, hints)
}

// ReconcileDueEnabled performs zero-network local checks and re-enables accounts
// whose managed reset window has passed (both CPA auth files and ECPA ACP accounts).
// It returns records that were auto-enabled during this pass.
func (e *GuardEngine) ReconcileDueEnabled(ctx context.Context) []ManagedDisabledRecord {
	records := e.store.ListDisabled()
	if len(records) == 0 {
		return nil
	}
	now := e.now()
	var newlyEnabled []ManagedDisabledRecord

	var authList cpasdk.HostAuthListResponse
	authListed := false
	byID := make(map[string]cpasdk.HostAuthFileEntry)
	byName := make(map[string]cpasdk.HostAuthFileEntry)

	ensureAuthList := func() bool {
		if authListed {
			return true
		}
		if e.call == nil || e.call(cpasdk.MethodHostAuthList, struct{}{}, &authList) != nil {
			return false
		}
		authListed = true
		for _, f := range authList.Files {
			if f.ID != "" {
				byID[f.ID] = f
			}
			if f.Name != "" {
				byName[f.Name] = f
			}
		}
		return true
	}

	for _, rec := range records {
		if ctx.Err() != nil {
			return newlyEnabled
		}
		src := rec.Source
		if src == "" {
			if strings.HasPrefix(rec.AuthID, sourceECPAACP+":") {
				src = sourceECPAACP
			} else if strings.HasPrefix(rec.AuthID, sourceAgyRelay+":") {
				src = sourceAgyRelay
			} else {
				src = sourceNative
			}
		}

		if src == sourceECPAACP {
			if e.reconcileDueACP(rec, now) {
				newlyEnabled = append(newlyEnabled, rec)
			}
			continue
		}

		if !ensureAuthList() {
			continue
		}
		rawID := firstNonEmptyStr(rec.AccountID, strings.TrimPrefix(rec.AuthID, sourceAgyRelay+":"), rec.AuthID)
		entry, ok := byID[rawID]
		if !ok && rec.FileName != "" {
			entry, ok = byName[rec.FileName]
		}
		if !ok {
			_ = e.store.RemoveDisabled(rec.AuthID)
			continue
		}
		if !entry.Disabled {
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
			continue
		}
		newlyEnabled = append(newlyEnabled, rec)
	}
	return newlyEnabled
}

func (e *GuardEngine) reconcileDueACP(rec ManagedDisabledRecord, now time.Time) bool {
	root := firstNonEmptyStr(rec.ACPRoot, e.discoverACPRoot(nil))
	if root == "" {
		return false
	}
	reg, _, err := readACPRegistry(root)
	if err != nil {
		return false
	}
	accID := firstNonEmptyStr(rec.AccountID, strings.TrimPrefix(rec.AuthID, sourceECPAACP+":"))
	var target *ACPAccount
	for i := range reg.Accounts {
		if reg.Accounts[i].ID == accID {
			target = &reg.Accounts[i]
			break
		}
	}
	if target == nil {
		_ = e.store.RemoveDisabled(rec.AuthID)
		return false
	}
	if target.isEnabled() {
		_ = e.store.RemoveDisabled(rec.AuthID)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "manual_enabled_detected",
			AuthID:  rec.AuthID,
			Email:   firstNonEmptyStr(target.Email, target.Label),
			Message: "检测到 ECPA ACP 账号已被手动启用，已移出插件托管禁用列表",
		})
		return false
	}
	if now.Before(rec.EnableAt) {
		return false
	}
	if err := setACPAccountEnabled(root, accID, true); err != nil {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "error",
			Action:  "auto_enable_failed",
			AuthID:  rec.AuthID,
			Email:   firstNonEmptyStr(target.Email, target.Label),
			Message: fmt.Sprintf("ECPA ACP 自动启用失败: %v", err),
		})
		return false
	}
	_ = e.store.RemoveDisabled(rec.AuthID)
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "info",
		Action:  "auto_enabled",
		AuthID:  rec.AuthID,
		Email:   firstNonEmptyStr(target.Email, target.Label),
		Message: "ECPA ACP 账号重置时间到达，已自动重新启用",
	})
	e.logHost("info", "re-enabled ECPA ACP account", map[string]any{
		"account_id": accID,
		"email":      target.Email,
	})
	return true
}

func (e *GuardEngine) probeACPPool(ctx context.Context, trigger string) {
	var authList cpasdk.HostAuthListResponse
	if e.call != nil {
		_ = e.call(cpasdk.MethodHostAuthList, struct{}{}, &authList)
	}
	root := e.discoverACPRoot(authList.Files)
	if root == "" {
		return
	}
	reg, _, err := readACPRegistry(root)
	if err != nil {
		return
	}
	bridge := readACPBridgeConfig(root)
	for _, acc := range reg.Accounts {
		if ctx.Err() != nil {
			return
		}
		if !acc.isSaved() || !acc.isEnabled() {
			continue
		}
		if !bridge.poolEnabled() && acc.ID != reg.Active {
			continue
		}
		stateKey := acpAccountKey(acc.ID)
		e.mu.Lock()
		st := e.runtime[stateKey]
		skip := st != nil && st.CircuitBroken
		e.mu.Unlock()
		if skip {
			continue
		}
		_, _ = e.ProbeACPAccount(ctx, acc.ID, trigger)
	}
}

func (e *GuardEngine) ProbeACPAccount(ctx context.Context, accountID, trigger string) (*QuotaSnapshot, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(maxInt(e.cfg.RequestTimeoutSeconds, 20))*time.Second)
	defer cancel()

	var authList cpasdk.HostAuthListResponse
	if e.call != nil {
		_ = e.call(cpasdk.MethodHostAuthList, struct{}{}, &authList)
	}
	root := e.discoverACPRoot(authList.Files)
	if root == "" {
		return nil, fmt.Errorf("未找到 ECPA ACP 目录（可在插件配置中填写 acp_root_dir）")
	}
	reg, _, err := readACPRegistry(root)
	if err != nil {
		return nil, err
	}
	var target *ACPAccount
	for i := range reg.Accounts {
		if reg.Accounts[i].ID == accountID {
			target = &reg.Accounts[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("ECPA ACP account %q not found", accountID)
	}
	stateKey := acpAccountKey(target.ID)
	display := firstNonEmptyStr(target.Email, target.Label, target.ID)

	profileDir, isolated := acpAccountProfileDir(root, *target)
	now := e.now()
	snap, err := e.agy.FetchQuota(timeoutCtx, e.cfg.AgyBinaryPath, agyExecOptions{
		ProfileDir: profileDir,
		Isolated:   isolated,
		ProxyURL:   target.ProxyURL,
	}, now)
	if err != nil {
		e.recordProbeError(stateKey, trigger, err)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "warn",
			Action:  "probe_failed",
			AuthID:  stateKey,
			Email:   display,
			Message: fmt.Sprintf("[%s] ECPA ACP 额度探测失败（不禁用）: %v", trigger, err),
		})
		return nil, err
	}

	e.recordProbeSuccess(stateKey, trigger, snap, now)
	decision := evaluateExhaustion(snap, e.cfg, now)
	if !decision.ShouldDisable {
		if trigger == "429" {
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  "429_transient_ignored",
				AuthID:  stateKey,
				Email:   display,
				Message: "ECPA ACP 收到 429 但目标池仍有剩余额度，保持启用不禁用",
			})
		}
		return &snap, nil
	}

	if !target.isEnabled() {
		return &snap, nil
	}
	enableAt := decision.ResetAt.Add(time.Duration(e.cfg.EnableBufferSeconds) * time.Second)
	if e.cfg.DryRun {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "info",
			Action:  "dry_run_would_disable",
			AuthID:  stateKey,
			Email:   display,
			Message: fmt.Sprintf("[试运行] ECPA ACP %s 池 %s 限额已达阈值(剩余 %.1f%%)，将禁用至 %s", decision.GroupKey, decision.Reason, decision.RemainingPct, enableAt.Local().Format("2006-01-02 15:04:05")),
		})
		return &snap, nil
	}

	if err := setACPAccountEnabled(root, target.ID, false); err != nil {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "error",
			Action:  "auto_disable_failed",
			AuthID:  stateKey,
			Email:   display,
			Message: fmt.Sprintf("ECPA ACP 自动禁用失败: %v", err),
		})
		return &snap, err
	}

	_ = e.store.SetDisabled(ManagedDisabledRecord{
		AuthID:       stateKey,
		Source:       sourceECPAACP,
		AccountID:    target.ID,
		ACPRoot:      root,
		FileName:     "accounts.json#" + target.ID,
		Email:        display,
		GroupKey:     decision.GroupKey,
		Reason:       decision.Reason,
		DisabledAt:   now,
		ResetAt:      decision.ResetAt,
		EnableAt:     enableAt,
		RemainingPct: decision.RemainingPct,
	})
	e.store.AddEvent(AuditEvent{
		Time:    now,
		Level:   "warn",
		Action:  "auto_disabled",
		AuthID:  stateKey,
		Email:   display,
		Message: fmt.Sprintf("ECPA ACP %s 池触发 %s 限额（剩余 %.1f%%），已自动禁用，预计 %s 自动启用", decision.GroupKey, decision.Reason, decision.RemainingPct, enableAt.Local().Format("2006-01-02 15:04:05")),
	})
	e.logHost("warn", "auto-disabled ECPA ACP account", map[string]any{
		"account_id": target.ID,
		"group":      decision.GroupKey,
		"reason":     decision.Reason,
		"enable_at":  enableAt.Format(time.RFC3339),
	})
	return &snap, nil
}

func (e *GuardEngine) ProbeAgyRelayAccount(ctx context.Context, authID, authIndex, trigger string) (*QuotaSnapshot, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(maxInt(e.cfg.RequestTimeoutSeconds, 20))*time.Second)
	defer cancel()

	entry, err := e.findHostAuth(authID, authIndex, isAgyRelayProvider)
	if err != nil {
		return nil, err
	}
	if entry.RuntimeOnly || entry.AuthIndex == "" {
		return nil, nil
	}
	// Allow manual inspection of already-disabled accounts, but skip automatic probes.
	if entry.Disabled && trigger != "manual" {
		return nil, nil
	}

	var doc cpasdk.HostAuthGetResponse
	if err := e.call(cpasdk.MethodHostAuthGet, cpasdk.HostAuthGetRequest{AuthIndex: entry.AuthIndex}, &doc); err != nil {
		e.recordProbeError(agyRelayAccountKey(entry.ID), trigger, err)
		return nil, err
	}
	homeDir := extractAgyRelayHome(doc.JSON)
	stateKey := agyRelayAccountKey(entry.ID)
	now := e.now()
	snap, err := e.agy.FetchQuota(timeoutCtx, e.cfg.AgyBinaryPath, agyExecOptions{
		ProfileDir: homeDir,
		Isolated:   homeDir != "",
	}, now)
	if err != nil {
		e.recordProbeError(stateKey, trigger, err)
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "warn",
			Action:  "probe_failed",
			AuthID:  stateKey,
			Email:   entry.Email,
			Message: fmt.Sprintf("[%s] AgyRelay 额度探测失败（不禁用）: %v", trigger, err),
		})
		return nil, err
	}

	e.recordProbeSuccess(stateKey, trigger, snap, now)
	if entry.Disabled {
		return &snap, nil
	}
	return e.applyHostAuthDecision(entry, sourceAgyRelay, stateKey, snap, trigger, now)
}

func (e *GuardEngine) ProbeOne(ctx context.Context, authID, authIndex, trigger string) (*QuotaSnapshot, error) {
	if strings.HasPrefix(authID, sourceECPAACP+":") {
		return e.ProbeACPAccount(ctx, strings.TrimPrefix(authID, sourceECPAACP+":"), trigger)
	}
	if strings.HasPrefix(authID, sourceAgyRelay+":") {
		return e.ProbeAgyRelayAccount(ctx, strings.TrimPrefix(authID, sourceAgyRelay+":"), authIndex, trigger)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(e.cfg.RequestTimeoutSeconds)*time.Second)
	defer cancel()

	entry, err := e.findHostAuth(authID, authIndex, isAntigravityProvider)
	if err != nil {
		return nil, err
	}
	if entry.RuntimeOnly || entry.AuthIndex == "" {
		return nil, nil
	}
	if entry.Disabled && trigger != "manual" {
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

	e.recordProbeSuccess(entry.ID, trigger, snap, now)
	if entry.Disabled {
		return &snap, nil
	}
	return e.applyHostAuthDecision(entry, sourceNative, entry.ID, snap, trigger, now)
}

func (e *GuardEngine) applyHostAuthDecision(entry cpasdk.HostAuthFileEntry, source, stateKey string, snap QuotaSnapshot, trigger string, now time.Time) (*QuotaSnapshot, error) {
	decision := evaluateExhaustion(snap, e.cfg, now)
	if !decision.ShouldDisable {
		if trigger == "429" || trigger == "error_quota" || trigger == "zero_token" || trigger == "limit_header" {
			e.store.AddEvent(AuditEvent{
				Time:    now,
				Level:   "info",
				Action:  trigger + "_transient_ignored",
				AuthID:  stateKey,
				Email:   entry.Email,
				Message: fmt.Sprintf("[%s] 触发额度确认但目标池仍有剩余额度，保持启用不禁用", trigger),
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
			AuthID:  stateKey,
			Email:   entry.Email,
			Message: fmt.Sprintf("[试运行] %s 池 %s 限额已达阈值(剩余 %.1f%%)，将禁用至 %s", decision.GroupKey, decision.Reason, decision.RemainingPct, enableAt.Local().Format("2006-01-02 15:04:05")),
		})
		return &snap, nil
	}

	if err := e.disableCredential(entry, source, stateKey, decision, now, enableAt); err != nil {
		e.store.AddEvent(AuditEvent{
			Time:    now,
			Level:   "error",
			Action:  "auto_disable_failed",
			AuthID:  stateKey,
			Email:   entry.Email,
			Message: fmt.Sprintf("自动禁用失败: %v", err),
		})
		return &snap, err
	}
	return &snap, nil
}

func (e *GuardEngine) disableCredential(entry cpasdk.HostAuthFileEntry, source, stateKey string, decision ExhaustionDecision, now, enableAt time.Time) error {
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
		AuthID:       stateKey,
		Source:       source,
		AccountID:    entry.ID,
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
		AuthID:  stateKey,
		Email:   entry.Email,
		Message: fmt.Sprintf("%s 池触发 %s 限额（剩余 %.1f%%），已自动禁用，预计 %s 自动启用", decision.GroupKey, decision.Reason, decision.RemainingPct, enableAt.Local().Format("2006-01-02 15:04:05")),
	})
	e.logHost("warn", "auto-disabled antigravity account", map[string]any{
		"source":    source,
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
		AuthID:  stateKey,
		Email:   entry.Email,
		Message: reason,
	})
	e.logHost("info", "re-enabled antigravity account", map[string]any{
		"auth_id": entry.ID,
		"reason":  reason,
	})
	return nil
}

func (e *GuardEngine) ManualEnable(ctx context.Context, stateKey string) error {
	_, wasManaged := e.store.GetDisabled(stateKey)

	if strings.HasPrefix(stateKey, sourceECPAACP+":") {
		accID := strings.TrimPrefix(stateKey, sourceECPAACP+":")
		var authList cpasdk.HostAuthListResponse
		if e.call != nil {
			_ = e.call(cpasdk.MethodHostAuthList, struct{}{}, &authList)
		}
		root := ""
		if rec, ok := e.store.GetDisabled(stateKey); ok && rec.ACPRoot != "" {
			root = rec.ACPRoot
		}
		if root == "" {
			root = e.discoverACPRoot(authList.Files)
		}
		if root == "" {
			return fmt.Errorf("未找到 ECPA ACP 目录")
		}
		if err := setACPAccountEnabled(root, accID, true); err != nil {
			return err
		}
		_ = e.store.RemoveDisabled(stateKey)
		e.clearCircuitBreaker(stateKey)
		msg := "在插件面板手动启用 ECPA ACP 账号（原为手动禁用）"
		if wasManaged {
			msg = "手动立即启用 ECPA ACP 账号并移出托管列表"
		}
		e.store.AddEvent(AuditEvent{
			Time:    e.now(),
			Level:   "info",
			Action:  "manual_enabled",
			AuthID:  stateKey,
			Message: msg,
		})
		return nil
	}
	if strings.HasPrefix(stateKey, sourceAgyRelay+":") {
		rawID := strings.TrimPrefix(stateKey, sourceAgyRelay+":")
		entry, err := e.findHostAuth(rawID, rawID, isAgyRelayProvider)
		if err != nil {
			return err
		}
		msg := "在插件面板手动启用 AgyRelay 账号（原为手动禁用）"
		if wasManaged {
			msg = "手动立即启用 AgyRelay 账号并移出托管列表"
		}
		if err := e.enableCredential(ctx, entry, stateKey, msg); err != nil {
			return err
		}
		e.clearCircuitBreaker(stateKey)
		return nil
	}

	entry, err := e.findHostAuth(stateKey, stateKey, isAntigravityProvider)
	if err != nil {
		return err
	}
	msg := "在插件面板手动启用账号（原为手动禁用）"
	if wasManaged {
		msg = "手动立即启用并移出托管列表"
	}
	if err := e.enableCredential(ctx, entry, entry.ID, msg); err != nil {
		return err
	}
	e.clearCircuitBreaker(entry.ID)
	return nil
}

func (e *GuardEngine) findHostAuth(authID, authIndex string, match func(string) bool) (cpasdk.HostAuthFileEntry, error) {
	var list cpasdk.HostAuthListResponse
	if err := e.call(cpasdk.MethodHostAuthList, struct{}{}, &list); err != nil {
		return cpasdk.HostAuthFileEntry{}, err
	}
	for _, f := range list.Files {
		if !match(firstNonEmptyStr(f.Provider, f.Type)) {
			continue
		}
		if (authID != "" && f.ID == authID) || (authIndex != "" && f.AuthIndex == authIndex) || (authID != "" && f.Name == authID) {
			return f, nil
		}
	}
	return cpasdk.HostAuthFileEntry{}, fmt.Errorf("antigravity credential not found")
}

func (e *GuardEngine) recordProbeSuccess(stateKey, trigger string, snap QuotaSnapshot, now time.Time) {
	e.mu.Lock()
	st := e.ensureRuntimeLocked(stateKey)
	st.LastProbeAt = now
	st.LastTrigger = trigger
	st.LastError = ""
	st.CircuitBroken = false
	st.CircuitReason = ""
	snapCopy := snap
	st.Snapshot = &snapCopy
	persisted := *st
	e.mu.Unlock()
	e.store.SetRuntime(stateKey, persisted)
}

func (e *GuardEngine) recordProbeError(stateKey, trigger string, err error) {
	now := e.now()
	e.mu.Lock()
	st := e.ensureRuntimeLocked(stateKey)
	st.LastProbeAt = now
	st.LastTrigger = trigger
	st.LastError = err.Error()
	if ve, ok := err.(*ValidationRequiredError); ok {
		st.CircuitBroken = true
		st.CircuitReason = ve.Error()
	}
	persisted := *st
	e.mu.Unlock()
	e.store.SetRuntime(stateKey, persisted)
}

func (e *GuardEngine) clearCircuitBreaker(stateKey string) {
	e.mu.Lock()
	st, ok := e.runtime[stateKey]
	if !ok {
		e.mu.Unlock()
		return
	}
	st.CircuitBroken = false
	st.CircuitReason = ""
	st.LastError = ""
	persisted := *st
	e.mu.Unlock()
	e.store.SetRuntime(stateKey, persisted)
}

func (e *GuardEngine) ensureRuntimeLocked(stateKey string) *AccountRuntimeState {
	st, ok := e.runtime[stateKey]
	if !ok {
		st = &AccountRuntimeState{}
		e.runtime[stateKey] = st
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

func isAgyRelayProvider(provider string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	return p == "agy-relay" || p == "cpa-agy-relay"
}

func isECPAACPProvider(provider, model string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	if strings.Contains(p, "ecpa-antigravity-acp") {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(m, "acp/")
}

func isZeroTokenRecord(rec cpasdk.UsageRecord) bool {
	return rec.Detail.TotalTokens == 0 &&
		rec.Detail.InputTokens == 0 &&
		rec.Detail.OutputTokens == 0 &&
		rec.Detail.ReasoningTokens == 0 &&
		rec.Detail.CacheReadTokens == 0 &&
		rec.Detail.CacheCreationTokens == 0
}

func looksLikeQuotaError(body string) bool {
	lower := strings.ToLower(strings.TrimSpace(body))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"individual quota reached",
		"quota reached",
		"quota exceeded",
		"resource_exhausted",
		"rate limit",
		"too many requests",
		"resets in ",
		"upgrade your subscription",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func limitHeadersExhausted(h http.Header, cfg Config) bool {
	if len(h) == 0 {
		return false
	}
	groupHeader := strings.TrimSpace(h.Get("X-AGY-Limit-Group"))
	if groupHeader != "" && cfg.WatchGroups != "all" {
		if normalizeGroupKey(groupHeader) != cfg.WatchGroups {
			return false
		}
	}
	if pct, ok := parsePercentHeader(h.Get("X-AGY-Limit-5h-Remaining")); ok {
		if pct <= float64(cfg.FiveHourThresholdPercent)+1e-9 {
			return true
		}
	}
	if cfg.DisableOnWeeklyExhausted {
		if pct, ok := parsePercentHeader(h.Get("X-AGY-Limit-Weekly-Remaining")); ok {
			if pct <= float64(cfg.WeeklyThresholdPercent)+1e-9 {
				return true
			}
		}
	}
	return false
}

func parsePercentHeader(raw string) (float64, bool) {
	s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%"))
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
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
