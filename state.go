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

type persistedState struct {
	Version         int                              `json:"version"`
	ManagedDisabled map[string]ManagedDisabledRecord `json:"managed_disabled"`
	Runtime         map[string]AccountRuntimeState   `json:"runtime,omitempty"`
	Events          []AuditEvent                     `json:"events,omitempty"`
}

type StateStore struct {
	mu       sync.RWMutex
	filePath string
	disabled map[string]ManagedDisabledRecord
	runtime  map[string]AccountRuntimeState
	events   []AuditEvent
}

func NewStateStore(filePath string) *StateStore {
	s := &StateStore{
		filePath: filePath,
		disabled: make(map[string]ManagedDisabledRecord),
		runtime:  make(map[string]AccountRuntimeState),
		events:   make([]AuditEvent, 0, 32),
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
