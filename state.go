package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	maxAuditEvents       = 200
	maxPersistedEvents   = 100
)

type ManagedDisabledRecord struct {
	AuthID       string    `json:"auth_id"`
	Source       string    `json:"source,omitempty"`     // "antigravity", "agy-relay", "ecpa-acp"
	AccountID    string    `json:"account_id,omitempty"` // raw ID inside source
	ACPRoot      string    `json:"acp_root,omitempty"`
	AuthIndex    string    `json:"auth_index"`
	FileName     string    `json:"file_name"`
	Email        string    `json:"email,omitempty"`
	GroupKey     string    `json:"group_key"`
	Reason       string    `json:"reason"` // "5h", "weekly", "5h+weekly"
	DisabledAt   time.Time `json:"disabled_at"`
	ResetAt      time.Time `json:"reset_at"`
	EnableAt     time.Time `json:"enable_at"`
	RemainingPct float64   `json:"remaining_pct"`
}

type AuditEvent struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"` // "info", "warn", "error"
	Action  string    `json:"action"`
	AuthID  string    `json:"auth_id,omitempty"`
	Email   string    `json:"email,omitempty"`
	Message string    `json:"message"`
}

type WarmupSettings struct {
	PreworkEnabled     bool      `json:"prework_enabled"`
	WeeklyResetEnabled bool      `json:"weekly_reset_enabled"`
	Timezone           string    `json:"timezone"`
	PreworkTime        string    `json:"prework_time"`
	PreworkDays        string    `json:"prework_days"`
	PreworkMode        string    `json:"prework_mode"` // "single", "all", "count"
	PreworkCount       int       `json:"prework_count"`
	StaggerMinutes     int       `json:"stagger_minutes"`
	Model              string    `json:"model,omitempty"`
	UpdatedAt          time.Time `json:"updated_at,omitempty"`
}

type AccountWarmupState struct {
	Paused              bool      `json:"paused,omitempty"`
	LastWarmupAt        time.Time `json:"last_warmup_at,omitempty"`
	LastWarmupReason    string    `json:"last_warmup_reason,omitempty"` // "prework", "weekly_reset", "manual"
	LastWarmupStatus    string    `json:"last_warmup_status,omitempty"` // "succeeded", "skipped_active", "failed", "dry_run", "quota_exhausted"
	LastWarmupModel     string    `json:"last_warmup_model,omitempty"`
	LastWarmupMessage   string    `json:"last_warmup_message,omitempty"`
	LastPreworkDate     string    `json:"last_prework_date,omitempty"`
	LastWeeklyResetAt   time.Time `json:"last_weekly_reset_at,omitempty"`
	LastWeeklyAttemptAt time.Time `json:"last_weekly_attempt_at,omitempty"`
	WeeklyRetryCount    int       `json:"weekly_retry_count,omitempty"`
}

type PreworkBatchState struct {
	RunKey      string    `json:"run_key"`
	Date        string    `json:"date"`
	TargetCount int       `json:"target_count"`
	Satisfied   int       `json:"satisfied"`
	TriedKeys   []string  `json:"tried_keys,omitempty"`
	NextSlotAt  time.Time `json:"next_slot_at"`
	Completed   bool      `json:"completed"`
}

type PendingWarmupTask struct {
	StateKey  string    `json:"state_key"`
	Reason    string    `json:"reason"` // "weekly_reset"
	NotBefore time.Time `json:"not_before"`
	ResetRef  time.Time `json:"reset_ref,omitempty"`
}

type persistedState struct {
	Version         int                              `json:"version"`
	ManagedDisabled map[string]ManagedDisabledRecord `json:"managed_disabled"`
	Runtime         map[string]AccountRuntimeState   `json:"runtime,omitempty"`
	Events          []AuditEvent                     `json:"events,omitempty"`
	WarmupSettings  *WarmupSettings                  `json:"warmup_settings,omitempty"`
	WarmupAccounts  map[string]AccountWarmupState    `json:"warmup_accounts,omitempty"`
	PreworkBatch    *PreworkBatchState               `json:"prework_batch,omitempty"`
	PendingWarmups  []PendingWarmupTask              `json:"pending_warmups,omitempty"`
}

type StateStore struct {
	mu             sync.RWMutex
	filePath       string
	disabled       map[string]ManagedDisabledRecord
	runtime        map[string]AccountRuntimeState
	events         []AuditEvent
	warmupSettings *WarmupSettings
	warmupAccounts map[string]AccountWarmupState
	preworkBatch   *PreworkBatchState
	pendingWarmups []PendingWarmupTask
}

func NewStateStore(filePath string) *StateStore {
	s := &StateStore{
		filePath:       filePath,
		disabled:       make(map[string]ManagedDisabledRecord),
		runtime:        make(map[string]AccountRuntimeState),
		events:         make([]AuditEvent, 0, 32),
		warmupAccounts: make(map[string]AccountWarmupState),
	}
	s.load()
	return s
}

func (s *StateStore) load() {
	if s.filePath == "" {
		return
	}
	data, err := os.ReadFile(s.filePath)
	if err != nil || len(data) == 0 {
		return
	}
	var ps persistedState
	if err := json.Unmarshal(data, &ps); err != nil {
		return
	}
	if ps.ManagedDisabled != nil {
		s.disabled = ps.ManagedDisabled
	}
	if ps.Runtime != nil {
		s.runtime = ps.Runtime
	}
	if len(ps.Events) > 0 {
		if len(ps.Events) > maxAuditEvents {
			ps.Events = ps.Events[len(ps.Events)-maxAuditEvents:]
		}
		s.events = append([]AuditEvent(nil), ps.Events...)
	}
	if ps.WarmupSettings != nil {
		ws := *ps.WarmupSettings
		s.warmupSettings = &ws
	}
	if ps.WarmupAccounts != nil {
		s.warmupAccounts = ps.WarmupAccounts
	}
	if ps.PreworkBatch != nil {
		s.preworkBatch = clonePreworkBatch(ps.PreworkBatch)
	}
	if len(ps.PendingWarmups) > 0 {
		s.pendingWarmups = append([]PendingWarmupTask(nil), ps.PendingWarmups...)
	}
}

func clonePreworkBatch(b *PreworkBatchState) *PreworkBatchState {
	if b == nil {
		return nil
	}
	cp := *b
	if len(b.TriedKeys) > 0 {
		cp.TriedKeys = append([]string(nil), b.TriedKeys...)
	}
	return &cp
}

// EnsureInitialized creates parent directories and writes an initial state file
// if one does not yet exist, surfacing filesystem permission errors early.
func (s *StateStore) EnsureInitialized() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.filePath == "" {
		return nil
	}
	if _, err := os.Stat(s.filePath); err == nil {
		return nil
	}
	if err := s.saveLocked(); err != nil {
		return fmt.Errorf("initialize state file %s: %w", s.filePath, err)
	}
	return nil
}

func (s *StateStore) saveLocked() error {
	if s.filePath == "" {
		return nil
	}
	dir := filepath.Dir(s.filePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	persistedEvents := s.events
	if len(persistedEvents) > maxPersistedEvents {
		persistedEvents = persistedEvents[len(persistedEvents)-maxPersistedEvents:]
	}
	payload, err := json.MarshalIndent(persistedState{
		Version:         1,
		ManagedDisabled: s.disabled,
		Runtime:         s.runtime,
		Events:          persistedEvents,
		WarmupSettings:  s.warmupSettings,
		WarmupAccounts:  s.warmupAccounts,
		PreworkBatch:    s.preworkBatch,
		PendingWarmups:  s.pendingWarmups,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.filePath)
}

func (s *StateStore) SetDisabled(rec ManagedDisabledRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disabled[rec.AuthID] = rec
	return s.saveLocked()
}

func (s *StateStore) RemoveDisabled(authID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.disabled[authID]; !ok {
		return nil
	}
	delete(s.disabled, authID)
	return s.saveLocked()
}

func (s *StateStore) GetDisabled(authID string) (ManagedDisabledRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.disabled[authID]
	return rec, ok
}

func (s *StateStore) ListDisabled() []ManagedDisabledRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ManagedDisabledRecord, 0, len(s.disabled))
	for _, rec := range s.disabled {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].EnableAt.Before(out[j].EnableAt)
	})
	return out
}

func (s *StateStore) SetRuntime(key string, st AccountRuntimeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtime[key] = st
	_ = s.saveLocked()
}

func (s *StateStore) RuntimeSnapshot() map[string]AccountRuntimeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]AccountRuntimeState, len(s.runtime))
	for k, v := range s.runtime {
		out[k] = v
	}
	return out
}

func (s *StateStore) AddEvent(ev AuditEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	s.events = append(s.events, ev)
	if len(s.events) > maxAuditEvents {
		s.events = append([]AuditEvent(nil), s.events[len(s.events)-maxAuditEvents:]...)
	}
	_ = s.saveLocked()
}

func (s *StateStore) Events() []AuditEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AuditEvent, len(s.events))
	// Return newest first.
	for i := range s.events {
		out[i] = s.events[len(s.events)-1-i]
	}
	return out
}

func (s *StateStore) GetWarmupSettings() (WarmupSettings, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.warmupSettings == nil {
		return WarmupSettings{}, false
	}
	return *s.warmupSettings, true
}

func (s *StateStore) SetWarmupSettings(ws WarmupSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := ws
	s.warmupSettings = &cp
	return s.saveLocked()
}

func (s *StateStore) GetAccountWarmup(key string) AccountWarmupState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.warmupAccounts[key]
}

func (s *StateStore) SetAccountWarmup(key string, st AccountWarmupState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warmupAccounts == nil {
		s.warmupAccounts = make(map[string]AccountWarmupState)
	}
	s.warmupAccounts[key] = st
	_ = s.saveLocked()
}

func (s *StateStore) WarmupAccountsSnapshot() map[string]AccountWarmupState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]AccountWarmupState, len(s.warmupAccounts))
	for k, v := range s.warmupAccounts {
		out[k] = v
	}
	return out
}

func (s *StateStore) GetPreworkBatch() *PreworkBatchState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clonePreworkBatch(s.preworkBatch)
}

func (s *StateStore) SetPreworkBatch(b *PreworkBatchState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.preworkBatch = clonePreworkBatch(b)
	_ = s.saveLocked()
}

func (s *StateStore) ListPendingWarmups() []PendingWarmupTask {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pendingWarmups) == 0 {
		return nil
	}
	out := make([]PendingWarmupTask, len(s.pendingWarmups))
	copy(out, s.pendingWarmups)
	return out
}

func (s *StateStore) UpsertPendingWarmup(task PendingWarmupTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.pendingWarmups {
		if s.pendingWarmups[i].StateKey == task.StateKey && s.pendingWarmups[i].Reason == task.Reason {
			s.pendingWarmups[i] = task
			_ = s.saveLocked()
			return
		}
	}
	s.pendingWarmups = append(s.pendingWarmups, task)
	_ = s.saveLocked()
}

func (s *StateStore) RemovePendingWarmup(stateKey, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingWarmups) == 0 {
		return
	}
	kept := s.pendingWarmups[:0]
	changed := false
	for _, t := range s.pendingWarmups {
		if t.StateKey == stateKey && t.Reason == reason {
			changed = true
			continue
		}
		kept = append(kept, t)
	}
	if !changed {
		return
	}
	s.pendingWarmups = append([]PendingWarmupTask(nil), kept...)
	_ = s.saveLocked()
}
