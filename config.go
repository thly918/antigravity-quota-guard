package main

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"antigravity-quota-guard/cpasdk"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Enabled                   bool   `yaml:"enabled" json:"enabled"`
	WatchGroups               string `yaml:"watch_groups" json:"watch_groups"`
	FiveHourThresholdPercent  int    `yaml:"five_hour_threshold_percent" json:"five_hour_threshold_percent"`
	WeeklyThresholdPercent    int    `yaml:"weekly_threshold_percent" json:"weekly_threshold_percent"`
	DisableOnWeeklyExhausted  bool   `yaml:"disable_on_weekly_exhausted" json:"disable_on_weekly_exhausted"`
	EnableBufferSeconds       int    `yaml:"enable_buffer_seconds" json:"enable_buffer_seconds"`
	ProbeCooldownSeconds      int    `yaml:"probe_cooldown_seconds" json:"probe_cooldown_seconds"`
	TriggerOnZeroTokens       bool   `yaml:"trigger_on_zero_tokens" json:"trigger_on_zero_tokens"`
	ProbeOnStartup            bool   `yaml:"probe_on_startup" json:"probe_on_startup"`
	ActiveLazyProbe           bool   `yaml:"active_lazy_probe" json:"active_lazy_probe"`
	LazyProbeIntervalMinutes  int    `yaml:"lazy_probe_interval_minutes" json:"lazy_probe_interval_minutes"`
	RequestTimeoutSeconds     int    `yaml:"request_timeout_seconds" json:"request_timeout_seconds"`
	DryRun                    bool   `yaml:"dry_run" json:"dry_run"`
	StateFile                 string `yaml:"state_file" json:"state_file"`
	ACPRootDir                string `yaml:"acp_root_dir" json:"acp_root_dir"`
	AgyBinaryPath             string `yaml:"agy_binary_path" json:"agy_binary_path"`
	WarmupPreworkEnabled      bool   `yaml:"warmup_prework_enabled" json:"warmup_prework_enabled"`
	WarmupWeeklyResetEnabled  bool   `yaml:"warmup_weekly_reset_enabled" json:"warmup_weekly_reset_enabled"`
	WarmupTimezone            string `yaml:"warmup_timezone" json:"warmup_timezone"`
	WarmupPreworkTime         string `yaml:"warmup_prework_time" json:"warmup_prework_time"`
	WarmupPreworkDays         string `yaml:"warmup_prework_days" json:"warmup_prework_days"`
	WarmupPreworkMode         string `yaml:"warmup_prework_mode" json:"warmup_prework_mode"`
	WarmupPreworkCount        int    `yaml:"warmup_prework_count" json:"warmup_prework_count"`
	WarmupStaggerMinutes      int    `yaml:"warmup_stagger_minutes" json:"warmup_stagger_minutes"`
	WarmupModel               string `yaml:"warmup_model" json:"warmup_model"`
}

func defaultConfig() Config {
	return Config{
		Enabled:                  true,
		WatchGroups:              "gemini",
		FiveHourThresholdPercent: 0,
		WeeklyThresholdPercent:   0,
		DisableOnWeeklyExhausted: true,
		EnableBufferSeconds:      20,
		ProbeCooldownSeconds:     30,
		TriggerOnZeroTokens:      true,
		ProbeOnStartup:           false,
		ActiveLazyProbe:          false,
		LazyProbeIntervalMinutes: 20,
		RequestTimeoutSeconds:    15,
		DryRun:                   false,
		StateFile:                "plugins/antigravity-quota-guard-state.json",
		WarmupPreworkEnabled:     false,
		WarmupWeeklyResetEnabled: false,
		WarmupTimezone:           "Asia/Shanghai",
		WarmupPreworkTime:        "05:00",
		WarmupPreworkDays:        "mon-fri",
		WarmupPreworkMode:        "single",
		WarmupPreworkCount:       2,
		WarmupStaggerMinutes:     15,
		WarmupModel:              "",
	}
}

func parseConfig(raw []byte) (Config, error) {
	cfg := defaultConfig()
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return cfg, nil
	}
	if err := yaml.Unmarshal(trimmed, &cfg); err != nil {
		return Config{}, fmt.Errorf("invalid plugin config yaml: %w", err)
	}
	cfg.WatchGroups = strings.ToLower(strings.TrimSpace(cfg.WatchGroups))
	if cfg.WatchGroups == "" {
		cfg.WatchGroups = "gemini"
	}
	switch cfg.WatchGroups {
	case "gemini", "all", "claude_gpt":
	default:
		return Config{}, fmt.Errorf("watch_groups must be one of gemini, all, claude_gpt (got %q)", cfg.WatchGroups)
	}
	if cfg.FiveHourThresholdPercent < 0 || cfg.FiveHourThresholdPercent > 99 {
		return Config{}, fmt.Errorf("five_hour_threshold_percent must be between 0 and 99")
	}
	if cfg.WeeklyThresholdPercent < 0 || cfg.WeeklyThresholdPercent > 99 {
		return Config{}, fmt.Errorf("weekly_threshold_percent must be between 0 and 99")
	}
	if cfg.EnableBufferSeconds < 0 || cfg.EnableBufferSeconds > 600 {
		return Config{}, fmt.Errorf("enable_buffer_seconds must be between 0 and 600")
	}
	if cfg.ProbeCooldownSeconds < 5 || cfg.ProbeCooldownSeconds > 3600 {
		return Config{}, fmt.Errorf("probe_cooldown_seconds must be between 5 and 3600")
	}
	if cfg.LazyProbeIntervalMinutes < 5 || cfg.LazyProbeIntervalMinutes > 240 {
		return Config{}, fmt.Errorf("lazy_probe_interval_minutes must be between 5 and 240")
	}
	if cfg.RequestTimeoutSeconds < 3 || cfg.RequestTimeoutSeconds > 60 {
		return Config{}, fmt.Errorf("request_timeout_seconds must be between 3 and 60")
	}
	cfg.StateFile = strings.TrimSpace(cfg.StateFile)
	if cfg.StateFile == "" {
		cfg.StateFile = defaultConfig().StateFile
	}
	cfg.ACPRootDir = strings.TrimSpace(cfg.ACPRootDir)
	cfg.AgyBinaryPath = strings.TrimSpace(cfg.AgyBinaryPath)
	cfg.WarmupTimezone = strings.TrimSpace(cfg.WarmupTimezone)
	if cfg.WarmupTimezone == "" {
		cfg.WarmupTimezone = "Asia/Shanghai"
	}
	if _, err := time.LoadLocation(cfg.WarmupTimezone); err != nil {
		return Config{}, fmt.Errorf("invalid warmup_timezone %q: %w", cfg.WarmupTimezone, err)
	}
	_, _, normTime, err := normalizePreworkTime(cfg.WarmupPreworkTime)
	if err != nil {
		return Config{}, fmt.Errorf("invalid warmup_prework_time: %w", err)
	}
	cfg.WarmupPreworkTime = normTime
	_, normDays, err := parseWarmupWeekdays(cfg.WarmupPreworkDays)
	if err != nil {
		return Config{}, fmt.Errorf("invalid warmup_prework_days: %w", err)
	}
	cfg.WarmupPreworkDays = normDays
	normMode, err := normalizeWarmupMode(cfg.WarmupPreworkMode)
	if err != nil {
		return Config{}, fmt.Errorf("invalid warmup_prework_mode: %w", err)
	}
	cfg.WarmupPreworkMode = normMode
	if cfg.WarmupPreworkCount < 1 || cfg.WarmupPreworkCount > 50 {
		return Config{}, fmt.Errorf("warmup_prework_count must be between 1 and 50")
	}
	if cfg.WarmupStaggerMinutes < 1 || cfg.WarmupStaggerMinutes > 180 {
		return Config{}, fmt.Errorf("warmup_stagger_minutes must be between 1 and 180")
	}
	cfg.WarmupModel = strings.TrimSpace(cfg.WarmupModel)
	return cfg, nil
}

func normalizePreworkTime(raw string) (hour, min int, formatted string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = "05:00"
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, 0, "", fmt.Errorf("expected HH:MM (got %q)", raw)
	}
	h, errH := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, errM := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, "", fmt.Errorf("time must be 00:00 to 23:59 (got %q)", raw)
	}
	return h, m, fmt.Sprintf("%02d:%02d", h, m), nil
}

func parseWarmupWeekdays(raw string) (map[time.Weekday]bool, string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		s = "mon-fri"
	}
	days := make(map[time.Weekday]bool)
	switch s {
	case "mon-fri", "weekdays":
		for d := time.Monday; d <= time.Friday; d++ {
			days[d] = true
		}
		return days, "mon-fri", nil
	case "daily", "all", "everyday":
		for d := time.Sunday; d <= time.Saturday; d++ {
			days[d] = true
		}
		return days, "daily", nil
	case "weekends", "sat-sun":
		days[time.Saturday] = true
		days[time.Sunday] = true
		return days, "weekends", nil
	}
	tokens := strings.Split(s, ",")
	canonical := make([]string, 0, len(tokens))
	seen := make(map[time.Weekday]bool)
	for _, tok := range tokens {
		t := strings.TrimSpace(tok)
		if t == "" {
			continue
		}
		var wd time.Weekday
		var name string
		switch t {
		case "mon", "monday", "1":
			wd, name = time.Monday, "mon"
		case "tue", "tues", "tuesday", "2":
			wd, name = time.Tuesday, "tue"
		case "wed", "wednesday", "3":
			wd, name = time.Wednesday, "wed"
		case "thu", "thur", "thurs", "thursday", "4":
			wd, name = time.Thursday, "thu"
		case "fri", "friday", "5":
			wd, name = time.Friday, "fri"
		case "sat", "saturday", "6":
			wd, name = time.Saturday, "sat"
		case "sun", "sunday", "0", "7":
			wd, name = time.Sunday, "sun"
		default:
			return nil, "", fmt.Errorf("unknown weekday token %q", t)
		}
		days[wd] = true
		if !seen[wd] {
			seen[wd] = true
			canonical = append(canonical, name)
		}
	}
	if len(days) == 0 {
		return nil, "", fmt.Errorf("no valid weekdays in %q", raw)
	}
	return days, strings.Join(canonical, ","), nil
}

func normalizeWarmupMode(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return "single", nil
	}
	switch m {
	case "single", "all", "count":
		return m, nil
	default:
		return "", fmt.Errorf("must be one of single, all, count (got %q)", raw)
	}
}

func configFields() []cpasdk.ConfigField {
	return []cpasdk.ConfigField{
		{
			Name:        "watch_groups",
			Type:        cpasdk.ConfigFieldTypeEnum,
			Default:     "gemini",
			EnumValues:  []string{"gemini", "all", "claude_gpt"},
			Description: "监控的反重力配额池（默认 gemini，忽略 Claude/GPT 池）。 / Quota pool to watch (default gemini; Claude/GPT ignored).",
		},
		{
			Name:        "five_hour_threshold_percent",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     0,
			Description: "5 小时剩余额度 ≤ 此百分比时自动禁用（0-99，默认 0 表示用尽触发）。 / Disable when 5h remaining is at or below this percent (0-99, default 0 = exhausted).",
		},
		{
			Name:        "disable_on_weekly_exhausted",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     true,
			Description: "周限额耗尽时同步自动禁用并按周重置时间恢复（避免 5h 假满额反复撞 429）。 / Also disable on weekly exhaustion and re-enable at weekly reset (avoids fake-full 5h 429 loops).",
		},
		{
			Name:        "weekly_threshold_percent",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     0,
			Description: "周剩余额度 ≤ 此百分比时自动禁用（0-99，默认 0）。 / Disable when weekly remaining is at or below this percent (0-99, default 0).",
		},
		{
			Name:        "enable_buffer_seconds",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     20,
			Description: "重置时间到达后的延迟启用缓冲秒数（0-600，防时钟偏差）。 / Extra seconds after reset time before re-enabling (0-600, clock skew guard).",
		},
		{
			Name:        "probe_cooldown_seconds",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     30,
			Description: "同一账号触发额度确认的最小防抖间隔秒数（5-3600）。 / Minimum debounce seconds between quota confirmations per account (5-3600).",
		},
		{
			Name:        "trigger_on_zero_tokens",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     true,
			Description: "当 AgyRelay/反重力 返回 HTTP 200 但 0 Token（如 CLI 将 Individual quota reached 当普通文本返回）时，自动触发单次额度确认并禁用。 / When AgyRelay/Antigravity returns HTTP 200 with 0 tokens (CLI returns Individual quota reached as plain text), run one quota confirmation and disable if exhausted.",
		},
		{
			Name:        "probe_on_startup",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "可选：插件启动初始化时，对已启用的反重力账号错峰执行一次额度检测（账号间隔 2 秒，默认关闭以保持启动零网络请求）。 / Optional: on startup, probe enabled accounts once, 2s apart (off by default to keep startup zero-request).",
		},
		{
			Name:        "active_lazy_probe",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "可选：开启活跃流量低频懒探测（仅在账号有真实请求时按间隔顺手查一次；默认关闭以保持纯 429 极低风控）。 / Optional: lazily probe accounts with real traffic at an interval (off by default for minimal risk).",
		},
		{
			Name:        "lazy_probe_interval_minutes",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     20,
			Description: "活跃流量懒探测的最小间隔分钟数（5-240，仅 active_lazy_probe=true 时生效）。 / Minimum minutes between lazy probes (5-240, only when active_lazy_probe is on).",
		},
		{
			Name:        "request_timeout_seconds",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     15,
			Description: "单次反重力额度查询超时秒数（3-60）。 / Timeout in seconds for a single quota query (3-60).",
		},
		{
			Name:        "dry_run",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "试运行模式：只检测与记录日志，不实际修改账号 disabled 状态。 / Dry run: only detect and log, never change account disabled state.",
		},
		{
			Name:        "state_file",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "plugins/antigravity-quota-guard-state.json",
			Description: "持久化托管禁用状态的文件路径（重启后自动恢复计时，不误动手动禁用账号）。 / State file path persisting managed disables (restart-safe, never touches manually disabled accounts).",
		},
		{
			Name:        "acp_root_dir",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "",
			Description: "可选：ECPA ACP 数据目录路径（如 /data/cpa-core/acp/antigravity）；留空自动探测。 / Optional: ECPA ACP data dir (e.g. /data/cpa-core/acp/antigravity); empty = auto-detect.",
		},
		{
			Name:        "agy_binary_path",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "",
			Description: "可选：官方 agy CLI 可执行文件路径（如 /opt/ecpa/agy）；留空自动探测。 / Optional: official agy CLI path (e.g. /opt/ecpa/agy); empty = auto-detect.",
		},
		{
			Name:        "warmup_prework_enabled",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "开启上班前 5 小时自动预热（也可在插件看板页面实时切换并持久化）。 / Enable pre-work 5h auto warmup (also switchable live on the plugin dashboard).",
		},
		{
			Name:        "warmup_weekly_reset_enabled",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "开启周限额刷新自动预热（周限到期恢复或自然重置后自动启动新周期，零空转）。 / Enable weekly-reset auto warmup (starts the new cycle after weekly reset, zero idle polling).",
		},
		{
			Name:        "warmup_timezone",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "Asia/Shanghai",
			Description: "上班前自动预热使用的 IANA 时区（默认 Asia/Shanghai）。 / IANA timezone for pre-work warmup (default Asia/Shanghai).",
		},
		{
			Name:        "warmup_prework_time",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "05:00",
			Description: "上班前自动预热触发时间，24 小时制 HH:MM（默认 05:00）。 / Pre-work warmup time, 24h HH:MM (default 05:00).",
		},
		{
			Name:        "warmup_prework_days",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "mon-fri",
			Description: "上班前自动预热生效星期：mon-fri 工作日、daily 每天、weekends 周末，或逗号分隔星期。 / Pre-work warmup days: mon-fri, daily, weekends, or comma-separated weekdays.",
		},
		{
			Name:        "warmup_prework_mode",
			Type:        cpasdk.ConfigFieldTypeEnum,
			Default:     "single",
			EnumValues:  []string{"single", "all", "count"},
			Description: "上班前预热账号模式：single 仅预热 1 个号，all 预热全部参与号，count 预热指定数量。 / Accounts to warm up before work: single = 1 account, all = all participating, count = fixed number.",
		},
		{
			Name:        "warmup_prework_count",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     2,
			Description: "当 warmup_prework_mode 为 count 时预热的账号数量（1-50，默认 2）。 / Number of accounts when warmup_prework_mode is count (1-50, default 2).",
		},
		{
			Name:        "warmup_stagger_minutes",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     15,
			Description: "多账号自动预热错峰间隔分钟数（1-180，默认 15 分钟）。 / Stagger minutes between accounts for multi-account warmup (1-180, default 15).",
		},
		{
			Name:        "warmup_model",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "",
			Description: "可选：自动预热指定模型 ID；留空自动选择 Gemini 池轻量模型。 / Optional: model ID for warmup; empty = auto-pick a light Gemini model.",
		},
	}
}
