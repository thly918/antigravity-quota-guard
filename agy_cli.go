package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type agyUsageOutput struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string `json:"name"`
		Data struct {
			Groups []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Buckets     []struct {
					ID                string   `json:"id"`
					Name              string   `json:"name"`
					Description       string   `json:"description"`
					Window            string   `json:"window"`
					Disabled          bool     `json:"disabled"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyRunner struct {
	mu           sync.Mutex
	cachedBin    string
	cachedVer    string
	cachedArgs   []string
	cachedExpiry time.Time
}

type agyExecOptions struct {
	ProfileDir string
	Isolated   bool
	ProxyURL   string
}

func resolveAgyBinary(configured string) (string, error) {
	if p := strings.TrimSpace(configured); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("configured agy_binary_path not found: %s", p)
	}
	if p, err := exec.LookPath("agy"); err == nil && p != "" {
		return p, nil
	}

	var candidates []string
	if runtime.GOOS == "windows" {
		if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
			candidates = append(candidates,
				filepath.Join(localApp, "Programs", "antigravity", "agy.exe"),
				filepath.Join(localApp, "antigravity", "agy.exe"),
			)
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "agy.exe"),
				filepath.Join(home, ".antigravity", "bin", "agy.exe"),
			)
		}
	} else {
		candidates = append(candidates,
			"/opt/ecpa/agy",
			"/opt/ecpa/agy-host/agy",
			"/data/agy-relay-bin/agy",
			"/usr/local/bin/agy",
			"/usr/bin/agy",
			"/opt/homebrew/bin/agy",
		)
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "agy"),
				filepath.Join(home, ".antigravity", "bin", "agy"),
				filepath.Join(home, "bin", "agy"),
			)
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		name := "agy"
		if runtime.GOOS == "windows" {
			name = "agy.exe"
		}
		candidates = append(candidates,
			filepath.Join(exeDir, name),
			filepath.Join(exeDir, "agy-host", name),
		)
	}

	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c, nil
		}
	}
	return "", errors.New("agy CLI binary not found (set agy_binary_path in plugin config)")
}

func agyQuotaCommandArgs(version string) ([]string, error) {
	v := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(version), "v"))
	// Handle output like "1.5.25" or "agy 1.5.25".
	if fields := strings.Fields(v); len(fields) > 0 {
		v = strings.TrimPrefix(fields[len(fields)-1], "v")
	}
	// Strip any pre-release/build suffix after '-' or '+'.
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("unrecognized agy version %q", strings.TrimSpace(version))
	}
	var rel [3]int
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return nil, fmt.Errorf("unrecognized agy version %q", strings.TrimSpace(version))
		}
		rel[i] = n
	}
	if compareSemver(rel, [3]int{1, 5, 22}) >= 0 {
		return []string{"usage", "--json"}, nil
	}
	if compareSemver(rel, [3]int{1, 1, 11}) >= 0 {
		return []string{"-p", "/usage", "--output-format", "json"}, nil
	}
	return nil, fmt.Errorf("agy >= 1.1.11 required for quota checks (found %s)", strings.TrimSpace(version))
}

func compareSemver(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

func (r *agyRunner) inspect(ctx context.Context, configuredBin string) (binPath, version string, args []string, err error) {
	binPath, err = resolveAgyBinary(configuredBin)
	if err != nil {
		return "", "", nil, err
	}

	r.mu.Lock()
	if r.cachedBin == binPath && len(r.cachedArgs) > 0 && time.Now().Before(r.cachedExpiry) {
		v := r.cachedVer
		a := append([]string(nil), r.cachedArgs...)
		r.mu.Unlock()
		return binPath, v, a, nil
	}
	r.mu.Unlock()

	vCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vCtx, binPath, "--version").CombinedOutput()
	if err != nil {
		return binPath, "", nil, fmt.Errorf("run agy --version failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	version = strings.TrimSpace(string(out))
	args, err = agyQuotaCommandArgs(version)
	if err != nil {
		return binPath, version, nil, err
	}

	r.mu.Lock()
	r.cachedBin = binPath
	r.cachedVer = version
	r.cachedArgs = append([]string(nil), args...)
	r.cachedExpiry = time.Now().Add(10 * time.Minute)
	r.mu.Unlock()
	return binPath, version, args, nil
}

func (r *agyRunner) FetchQuota(ctx context.Context, configuredBin string, opts agyExecOptions, now time.Time) (QuotaSnapshot, error) {
	binPath, _, args, err := r.inspect(ctx, configuredBin)
	if err != nil {
		return QuotaSnapshot{}, err
	}

	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Env = buildAgyEnv(os.Environ(), opts)
	if opts.ProfileDir != "" {
		ws := filepath.Join(opts.ProfileDir, "workspace")
		if info, err := os.Stat(ws); err == nil && info.IsDir() {
			cmd.Dir = ws
		} else if info, err := os.Stat(opts.ProfileDir); err == nil && info.IsDir() {
			cmd.Dir = opts.ProfileDir
		}
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return QuotaSnapshot{}, ctx.Err()
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if len(errMsg) > 240 {
			errMsg = errMsg[:240]
		}
		if strings.Contains(strings.ToUpper(errMsg), "VALIDATION_REQUIRED") {
			return QuotaSnapshot{}, &ValidationRequiredError{Reason: "VALIDATION_REQUIRED", Message: errMsg}
		}
		if strings.Contains(strings.ToUpper(errMsg), "TOS_VIOLATION") {
			return QuotaSnapshot{}, &ValidationRequiredError{Reason: "TOS_VIOLATION", Message: errMsg}
		}
		if errMsg != "" {
			return QuotaSnapshot{}, fmt.Errorf("agy usage failed: %w (%s)", err, errMsg)
		}
		return QuotaSnapshot{}, fmt.Errorf("agy usage failed: %w", err)
	}

	return parseAgyUsageSnapshot(stdout.Bytes(), now)
}

func buildAgyEnv(base []string, opts agyExecOptions) []string {
	stripPrefixes := []string{"GEMINI_", "GOOGLE_", "GCLOUD_", "VERTEX_", "CLIPROXYAPI_"}
	stripKeys := map[string]bool{}
	if opts.ProfileDir != "" {
		stripKeys["GEMINI_CLI_HOME"] = true
		if opts.Isolated {
			for _, k := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "APPDATA", "LOCALAPPDATA", "SSH_CONNECTION"} {
				stripKeys[k] = true
			}
		}
	}
	proxy := strings.TrimSpace(opts.ProxyURL)
	if proxy != "" {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			stripKeys[k] = true
		}
	}

	env := make([]string, 0, len(base)+12)
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := entry[:eq]
		upperKey := strings.ToUpper(key)
		if stripKeys[key] || stripKeys[upperKey] {
			continue
		}
		skip := false
		for _, p := range stripPrefixes {
			if strings.HasPrefix(upperKey, p) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		env = append(env, entry)
	}

	if opts.ProfileDir != "" {
		env = append(env, "GEMINI_CLI_HOME="+opts.ProfileDir)
		if opts.Isolated {
			env = append(env,
				"HOME="+opts.ProfileDir,
				"SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0",
				"XDG_CONFIG_HOME="+filepath.Join(opts.ProfileDir, ".config"),
				"XDG_DATA_HOME="+filepath.Join(opts.ProfileDir, ".local", "share"),
				"XDG_CACHE_HOME="+filepath.Join(opts.ProfileDir, ".cache"),
			)
			if runtime.GOOS == "windows" {
				env = append(env,
					"USERPROFILE="+opts.ProfileDir,
					"APPDATA="+filepath.Join(opts.ProfileDir, "AppData", "Roaming"),
					"LOCALAPPDATA="+filepath.Join(opts.ProfileDir, "AppData", "Local"),
				)
			}
		}
	}

	if proxy != "" && !strings.EqualFold(proxy, "direct") {
		env = append(env,
			"HTTP_PROXY="+proxy,
			"HTTPS_PROXY="+proxy,
			"ALL_PROXY="+proxy,
			"http_proxy="+proxy,
			"https_proxy="+proxy,
			"all_proxy="+proxy,
		)
	}
	return env
}

func parseAgyUsageSnapshot(raw []byte, now time.Time) (QuotaSnapshot, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return QuotaSnapshot{}, errors.New("agy usage returned empty output")
	}
	var out agyUsageOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		// Fall back to last non-empty JSON line if CLI printed log preamble.
		lines := bytes.Split(trimmed, []byte("\n"))
		var lastErr error = err
		parsed := false
		for i := len(lines) - 1; i >= 0; i-- {
			line := bytes.TrimSpace(lines[i])
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			if e := json.Unmarshal(line, &out); e == nil {
				parsed = true
				break
			} else {
				lastErr = e
			}
		}
		if !parsed {
			return QuotaSnapshot{}, fmt.Errorf("decode agy usage json: %w", lastErr)
		}
	}
	if !strings.EqualFold(out.Status, "SUCCESS") {
		msg := strings.TrimSpace(out.Error)
		if strings.Contains(strings.ToUpper(msg), "VALIDATION_REQUIRED") {
			return QuotaSnapshot{}, &ValidationRequiredError{Reason: "VALIDATION_REQUIRED", Message: msg}
		}
		if strings.Contains(strings.ToUpper(msg), "TOS_VIOLATION") {
			return QuotaSnapshot{}, &ValidationRequiredError{Reason: "TOS_VIOLATION", Message: msg}
		}
		return QuotaSnapshot{}, fmt.Errorf("agy usage returned status %q: %s", out.Status, msg)
	}
	if out.Command == nil || !strings.EqualFold(out.Command.Name, "usage") {
		return QuotaSnapshot{}, errors.New("agy output did not contain a usage command report")
	}

	groups := make(map[string]GroupQuota)
	for _, g := range out.Command.Data.Groups {
		key := normalizeGroupKey(g.Name)
		if key == "" {
			continue
		}
		gq := GroupQuota{
			GroupKey:    key,
			DisplayName: g.Name,
		}
		for _, b := range g.Buckets {
			if b.Disabled || b.RemainingFraction == nil {
				continue
			}
			kind := normalizeWindowKind(firstNonEmptyStr(b.Name, b.Description), b.Window)
			if kind != "5h" && kind != "weekly" {
				continue
			}
			frac := clamp01(*b.RemainingFraction)
			win := &QuotaWindow{
				Kind:             kind,
				RemainingPercent: math.Round(frac*10000) / 100,
				ResetAt:          parseResetTime(b.ResetTime),
			}
			if kind == "5h" && gq.FiveHour == nil {
				gq.FiveHour = win
			} else if kind == "weekly" && gq.Weekly == nil {
				gq.Weekly = win
			}
		}
		if gq.FiveHour != nil || gq.Weekly != nil {
			groups[key] = gq
		}
	}
	if len(groups) == 0 {
		return QuotaSnapshot{}, errors.New("agy usage report contained no recognized quota windows")
	}
	return QuotaSnapshot{
		ObservedAt: now.UTC(),
		Groups:     groups,
	}, nil
}
