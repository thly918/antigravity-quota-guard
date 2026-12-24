package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const (
	sourceNative   = "antigravity"
	sourceAgyRelay = "agy-relay"
	sourceECPAACP  = "ecpa-acp"
)

type ACPAccount struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	Email          string `json:"email,omitempty"`
	Saved          *bool  `json:"saved,omitempty"`
	Isolated       bool   `json:"isolated,omitempty"`
	Enabled        *bool  `json:"enabled,omitempty"`
	Priority       uint32 `json:"priority,omitempty"`
	Weight         uint32 `json:"weight,omitempty"`
	MaxConcurrency uint32 `json:"maxConcurrency,omitempty"`
	ProxyURL       string `json:"proxyUrl,omitempty"`
}

func (a ACPAccount) isSaved() bool {
	if a.Saved == nil {
		return true
	}
	return *a.Saved
}

func (a ACPAccount) isEnabled() bool {
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
}

type ACPRegistry struct {
	Active   string       `json:"active"`
	Accounts []ACPAccount `json:"accounts"`
}

type ACPBridgeConfig struct {
	Enabled     bool `json:"enabled"`
	AccountPool bool `json:"accountPool"`
	AccountPoolSnake bool `json:"account_pool"`
}

func (b ACPBridgeConfig) poolEnabled() bool {
	return b.AccountPool || b.AccountPoolSnake
}

var acpFileMu sync.Mutex

func resolveACPRoot(configured string, hintPaths []string) string {
	if p := strings.TrimSpace(configured); p != "" {
		if isACPRootDir(p) {
			return filepath.Clean(p)
		}
		// Also accept a base dir where acp/antigravity is a child.
		child := filepath.Join(p, "acp", "antigravity")
		if isACPRootDir(child) {
			return filepath.Clean(child)
		}
		return filepath.Clean(p)
	}

	candidates := make([]string, 0, 16)
	addBase := func(base string) {
		base = strings.TrimSpace(base)
		if base == "" {
			return
		}
		candidates = append(candidates, filepath.Join(base, "acp", "antigravity"))
	}

	for _, envKey := range []string{"ECPA_DATA_DIR", "ECPA_CORE_DIR"} {
		addBase(os.Getenv(envKey))
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		addBase(exeDir)
		addBase(filepath.Dir(exeDir))
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		addBase(cwd)
		addBase(filepath.Dir(cwd))
	}
	for _, hp := range hintPaths {
		if hp == "" {
			continue
		}
		dir := filepath.Dir(hp)
		addBase(dir)
		addBase(filepath.Dir(dir))
	}
	if runtime.GOOS != "windows" {
		addBase("/data/cpa-core")
		addBase("/data/ecpa")
		addBase("/opt/ecpa")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addBase(home)
		addBase(filepath.Join(home, ".cli-proxy-api"))
		addBase(filepath.Join(home, ".ecpa"))
		if runtime.GOOS == "darwin" {
			addBase(filepath.Join(home, "Library", "Application Support", "com.cpa.gui"))
		}
	}

	seen := make(map[string]bool, len(candidates))
	for _, cand := range candidates {
		cleaned := filepath.Clean(cand)
		if seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		if isACPRootDir(cleaned) {
			return cleaned
		}
	}
	return ""
}

func isACPRootDir(dir string) bool {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return false
	}
	for _, marker := range []string{"accounts.json", "bridge.json", ".gemini"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

func readACPRegistry(root string) (ACPRegistry, bool, error) {
	if strings.TrimSpace(root) == "" {
		return ACPRegistry{}, false, errors.New("acp root directory is empty")
	}
	accountsPath := filepath.Join(root, "accounts.json")
	if info, err := os.Lstat(accountsPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return ACPRegistry{}, false, errors.New("accounts.json must not be a symlink")
		}
		data, errRead := os.ReadFile(accountsPath)
		if errRead != nil {
			return ACPRegistry{}, false, errRead
		}
		var reg ACPRegistry
		if errUnmarshal := json.Unmarshal(data, &reg); errUnmarshal != nil {
			return ACPRegistry{}, false, fmt.Errorf("parse acp accounts.json: %w", errUnmarshal)
		}
		return reg, true, nil
	} else if !os.IsNotExist(err) {
		return ACPRegistry{}, false, err
	}

	// Legacy default-only ACP profile without accounts.json yet.
	if hasACPToken(root) || isACPRootDir(root) {
		t := true
		return ACPRegistry{
			Active: "default",
			Accounts: []ACPAccount{{
				ID:             "default",
				Label:          "Default",
				Saved:          &t,
				Enabled:        &t,
				Weight:         1,
				MaxConcurrency: 1,
			}},
		}, false, nil
	}
	return ACPRegistry{}, false, os.ErrNotExist
}

func readACPBridgeConfig(root string) ACPBridgeConfig {
	if strings.TrimSpace(root) == "" {
		return ACPBridgeConfig{}
	}
	data, err := os.ReadFile(filepath.Join(root, "bridge.json"))
	if err != nil {
		return ACPBridgeConfig{}
	}
	var cfg ACPBridgeConfig
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

func acpAccountProfileDir(root string, acc ACPAccount) (profileDir string, isolated bool) {
	if acc.ID == "default" {
		return root, false
	}
	base := filepath.Join(root, "accounts", acc.ID)
	if acc.Isolated {
		return filepath.Join(base, "isolated-home"), true
	}
	return base, false
}

func hasACPToken(home string) bool {
	if home == "" {
		return false
	}
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	for _, name := range []string{"antigravity-oauth-token-unified", "antigravity-oauth-token"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() && info.Size() > 0 {
			return true
		}
	}
	return false
}

func setACPAccountEnabled(root, accountID string, enabled bool) error {
	acpFileMu.Lock()
	defer acpFileMu.Unlock()

	if strings.TrimSpace(root) == "" {
		return errors.New("acp root directory is empty")
	}
	accountsPath := filepath.Join(root, "accounts.json")
	if info, err := os.Lstat(accountsPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("refusing to write symlinked accounts.json")
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	var top map[string]json.RawMessage
	if data, err := os.ReadFile(accountsPath); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &top); err != nil {
			return fmt.Errorf("parse accounts.json: %w", err)
		}
	} else if os.IsNotExist(err) {
		// Initialize minimal default registry when accounts.json didn't exist yet.
		t := true
		def := ACPRegistry{
			Active: "default",
			Accounts: []ACPAccount{{
				ID:             "default",
				Label:          "Default",
				Saved:          &t,
				Enabled:        &t,
				Weight:         1,
				MaxConcurrency: 1,
			}},
		}
		rawDef, _ := json.Marshal(def)
		_ = json.Unmarshal(rawDef, &top)
	} else {
		return err
	}

	var rawAccounts []map[string]json.RawMessage
	if err := json.Unmarshal(top["accounts"], &rawAccounts); err != nil {
		return fmt.Errorf("parse accounts list: %w", err)
	}

	found := false
	enabledRaw, _ := json.Marshal(enabled)
	for i := range rawAccounts {
		var id string
		if err := json.Unmarshal(rawAccounts[i]["id"], &id); err == nil && id == accountID {
			rawAccounts[i]["enabled"] = enabledRaw
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("acp account %q not found in accounts.json", accountID)
	}

	encodedAccounts, err := json.Marshal(rawAccounts)
	if err != nil {
		return err
	}
	top["accounts"] = encodedAccounts
	out, err := json.Marshal(top)
	if err != nil {
		return err
	}

	var randBuf [8]byte
	_, _ = rand.Read(randBuf[:])
	tmpPath := filepath.Join(root, ".accounts-guard-"+hex.EncodeToString(randBuf[:])+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create temp accounts.json: %w", err)
	}
	if _, err := f.Write(out); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, accountsPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("atomic replace accounts.json: %w", err)
	}
	return nil
}

func acpAccountKey(id string) string {
	return sourceECPAACP + ":" + id
}

func agyRelayAccountKey(authID string) string {
	return sourceAgyRelay + ":" + authID
}

func extractAgyRelayHome(raw json.RawMessage) string {
	var doc struct {
		Home string `json:"home"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return strings.TrimSpace(doc.Home)
}
