# Antigravity Quota Guard

[English](./README.md) | [简体中文](./README.zh-CN.md)

A zero-idle, 429 event-driven native CLIProxyAPI (CPA) v8 C ABI plugin that automatically disables Google Antigravity credentials when their Gemini 5-hour or weekly quota is exhausted and automatically re-enables them once the upstream reset window arrives.

## Design Goals

- **Zero background polling when idle**: Avoids periodic 24/7 quota polling to minimize Google account risk.
- **429-triggered single confirmation**: Observes completed requests via `usage.handle`. Only when an Antigravity credential receives HTTP `429` does the plugin send a debounced single probe to `retrieveUserQuotaSummary` to distinguish genuine quota exhaustion from transient rate limits.
- **Gemini pool focus by default**: Defaults to `watch_groups: gemini` (ignores Claude/GPT pool unless configured otherwise).
- **Both 5-hour and weekly quota awareness**: Checks the weekly window first (handling Antigravity's behavior where 5h can still report `100%` when weekly quota is `0%`). When both are exhausted, disables until the later reset time.
- **True `disabled: true/false` lifecycle via `host.auth.save`**: Patches only the `"disabled"` JSON field while preserving tokens, proxy settings, priority, and metadata. Re-enables locally with **zero network requests** when `resetTime + enable_buffer_seconds` elapses, and calls `host.routing.reset_cooldown`.
- **Never touches manually disabled credentials**: Tracks plugin-managed disables in an atomic local JSON state file (persists across restarts). Manually disabled credentials are never auto-enabled.
- **Optional active lazy probe (off by default)**: When `active_lazy_probe: true`, probes only credentials that just handled real traffic after `lazy_probe_interval_minutes`.
- **Circuit breaker**: Stops probing any credential that returns `403 VALIDATION_REQUIRED` or `TOS_VIOLATION`.

## Security & Management Routes

- The only unauthenticated resource is the static dashboard shell at `/v0/resource/plugins/antigravity-quota-guard/status`. It contains no credential data and does not read secrets from parent frames or browser storage.
- All dynamic operations are protected by CPA's authenticated Management API:
  - `GET /v0/management/plugins/antigravity-quota-guard/status`
  - `POST /v0/management/plugins/antigravity-quota-guard/check` (`{"auth_id":"..."}`)
  - `POST /v0/management/plugins/antigravity-quota-guard/enable` (`{"auth_id":"..."}`)
- OAuth tokens (`access_token` / `refresh_token`) are never logged, persisted by the plugin, or returned in status/error responses.

## Configuration

Configure via the EasyCLIProxyAPI / CPAMC visual plugin configuration dialog or `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    antigravity-quota-guard:
      enabled: true
      watch_groups: "gemini"
      five_hour_threshold_percent: 0
      disable_on_weekly_exhausted: true
      weekly_threshold_percent: 0
      enable_buffer_seconds: 20
      probe_cooldown_seconds: 30
      active_lazy_probe: false
      lazy_probe_interval_minutes: 20
      request_timeout_seconds: 15
      dry_run: false
      state_file: "plugins/antigravity-quota-guard-state.json"
```

## Supported Platforms

Pre-built GitHub Release binaries are published for all 6 platforms with `checksums.txt`:

- Linux (`amd64`, `arm64`) — `.so`
- macOS (`amd64`, `arm64`) — `.dylib`
- Windows (`amd64`, `arm64`) — `.dll`

## License

MIT
