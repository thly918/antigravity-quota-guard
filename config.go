package main

import (
	"bytes"
	"fmt"
	"strings"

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
	return cfg, nil
}

func configFields() []cpasdk.ConfigField {
	return []cpasdk.ConfigField{
		{
			Name:        "watch_groups",
			Type:        cpasdk.ConfigFieldTypeEnum,
			Default:     "gemini",
			EnumValues:  []string{"gemini", "all", "claude_gpt"},
			Description: "监控的反重力配额池（默认 gemini，忽略 Claude/GPT 池）。",
		},
		{
			Name:        "five_hour_threshold_percent",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     0,
			Description: "5 小时剩余额度 ≤ 此百分比时自动禁用（0-99，默认 0 表示用尽触发）。",
		},
		{
			Name:        "disable_on_weekly_exhausted",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     true,
			Description: "周限额耗尽时同步自动禁用并按周重置时间恢复（避免 5h 假满额反复撞 429）。",
		},
		{
			Name:        "weekly_threshold_percent",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     0,
			Description: "周剩余额度 ≤ 此百分比时自动禁用（0-99，默认 0）。",
		},
		{
			Name:        "enable_buffer_seconds",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     20,
			Description: "重置时间到达后的延迟启用缓冲秒数（0-600，防时钟偏差）。",
		},
		{
			Name:        "probe_cooldown_seconds",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     30,
			Description: "同一账号触发额度确认的最小防抖间隔秒数（5-3600）。",
		},
		{
			Name:        "trigger_on_zero_tokens",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     true,
			Description: "当 AgyRelay/反重力 返回 HTTP 200 但 0 Token（如 CLI 将 Individual quota reached 当普通文本返回）时，自动触发单次额度确认并禁用。",
		},
		{
			Name:        "probe_on_startup",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "可选：插件启动初始化时，对已启用的反重力账号错峰执行一次额度检测（账号间隔 2 秒，默认关闭以保持启动零网络请求）。",
		},
		{
			Name:        "active_lazy_probe",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "可选：开启活跃流量低频懒探测（仅在账号有真实请求时按间隔顺手查一次；默认关闭以保持纯 429 极低风控）。",
		},
		{
			Name:        "lazy_probe_interval_minutes",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     20,
			Description: "活跃流量懒探测的最小间隔分钟数（5-240，仅 active_lazy_probe=true 时生效）。",
		},
		{
			Name:        "request_timeout_seconds",
			Type:        cpasdk.ConfigFieldTypeInteger,
			Default:     15,
			Description: "单次反重力额度查询超时秒数（3-60）。",
		},
		{
			Name:        "dry_run",
			Type:        cpasdk.ConfigFieldTypeBoolean,
			Default:     false,
			Description: "试运行模式：只检测与记录日志，不实际修改账号 disabled 状态。",
		},
		{
			Name:        "state_file",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "plugins/antigravity-quota-guard-state.json",
			Description: "持久化托管禁用状态的文件路径（重启后自动恢复计时，不误动手动禁用账号）。",
		},
		{
			Name:        "acp_root_dir",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "",
			Description: "可选：ECPA ACP 数据目录路径（如 /data/cpa-core/acp/antigravity）；留空自动探测。",
		},
		{
			Name:        "agy_binary_path",
			Type:        cpasdk.ConfigFieldTypeString,
			Default:     "",
			Description: "可选：官方 agy CLI 可执行文件路径（如 /opt/ecpa/agy）；留空自动探测。",
		},
	}
}
