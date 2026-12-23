package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"antigravity-quota-guard/cpasdk"
)

var antigravityQuotaURLs = []string{
	"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal:retrieveUserQuotaSummary",
	"https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
}

const (
	antigravityPrimaryUA = "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
	antigravityLegacyUA  = "antigravity/hub/2.23.0 darwin/arm64"
)

type QuotaWindow struct {
	Kind             string    `json:"kind"` // "5h" or "weekly"
	RemainingPercent float64   `json:"remaining_percent"`
	ResetAt          time.Time `json:"reset_at,omitempty"`
}

type GroupQuota struct {
	GroupKey    string       `json:"group_key"` // "gemini", "claude_gpt", or normalized label
	DisplayName string       `json:"display_name"`
	FiveHour    *QuotaWindow `json:"five_hour,omitempty"`
	Weekly      *QuotaWindow `json:"weekly,omitempty"`
}

type QuotaSnapshot struct {
	ObservedAt time.Time             `json:"observed_at"`
	Groups     map[string]GroupQuota `json:"groups"`
}

type ValidationRequiredError struct {
	Reason  string
	Message string
}

func (e *ValidationRequiredError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Reason, e.Message)
	}
	return e.Reason
}

type ExhaustionDecision struct {
	ShouldDisable bool
	GroupKey      string
	Reason        string // "5h", "weekly", "5h+weekly"
	ResetAt       time.Time
	RemainingPct  float64
}

func evaluateExhaustion(snap QuotaSnapshot, cfg Config, now time.Time) ExhaustionDecision {
	var targetKeys []string
	switch cfg.WatchGroups {
	case "gemini":
		targetKeys = []string{"gemini"}
	case "claude_gpt":
		targetKeys = []string{"claude_gpt"}
	default:
		for k := range snap.Groups {
			targetKeys = append(targetKeys, k)
		}
	}

	var best ExhaustionDecision
	for _, key := range targetKeys {
		group, ok := snap.Groups[key]
		if !ok {
			continue
		}
		decision := evaluateGroupExhaustion(group, cfg, now)
		if !decision.ShouldDisable {
			continue
		}
		if !best.ShouldDisable || decision.ResetAt.After(best.ResetAt) {
			best = decision
		}
	}
	return best
}

func evaluateGroupExhaustion(group GroupQuota, cfg Config, now time.Time) ExhaustionDecision {
	weeklyHit := false
	var weeklyReset time.Time
	var weeklyRem float64
	if cfg.DisableOnWeeklyExhausted && group.Weekly != nil {
		if group.Weekly.RemainingPercent <= float64(cfg.WeeklyThresholdPercent)+1e-9 && group.Weekly.ResetAt.After(now) {
			weeklyHit = true
			weeklyReset = group.Weekly.ResetAt
			weeklyRem = group.Weekly.RemainingPercent
		}
	}

	fiveHourHit := false
	var fiveHourReset time.Time
	var fiveHourRem float64
	if group.FiveHour != nil {
		if group.FiveHour.RemainingPercent <= float64(cfg.FiveHourThresholdPercent)+1e-9 && group.FiveHour.ResetAt.After(now) {
			fiveHourHit = true
			fiveHourReset = group.FiveHour.ResetAt
			fiveHourRem = group.FiveHour.RemainingPercent
		}
	}

	switch {
	case weeklyHit && fiveHourHit:
		reset := weeklyReset
		if fiveHourReset.After(reset) {
			reset = fiveHourReset
		}
		return ExhaustionDecision{
			ShouldDisable: true,
			GroupKey:      group.GroupKey,
			Reason:        "5h+weekly",
			ResetAt:       reset,
			RemainingPct:  math.Min(weeklyRem, fiveHourRem),
		}
	case weeklyHit:
		// Antigravity may report 5h remainingFraction=1.0 even when weekly is 0.
		return ExhaustionDecision{
			ShouldDisable: true,
			GroupKey:      group.GroupKey,
			Reason:        "weekly",
			ResetAt:       weeklyReset,
			RemainingPct:  weeklyRem,
		}
	case fiveHourHit:
		return ExhaustionDecision{
			ShouldDisable: true,
			GroupKey:      group.GroupKey,
			Reason:        "5h",
			ResetAt:       fiveHourReset,
			RemainingPct:  fiveHourRem,
		}
	default:
		return ExhaustionDecision{}
	}
}

func fetchAntigravityQuota(ctx context.Context, call hostCaller, accessToken, projectID string, now time.Time) (QuotaSnapshot, error) {
	accessToken = strings.TrimSpace(accessToken)
	projectID = strings.TrimSpace(projectID)
	if accessToken == "" {
		return QuotaSnapshot{}, errors.New("missing access_token in antigravity credential")
	}
	if projectID == "" {
		return QuotaSnapshot{}, errors.New("missing project_id in antigravity credential")
	}

	reqBody, _ := json.Marshal(map[string]string{"project": projectID})
	merged := make(map[string]GroupQuota)
	var lastErr error
	var validationErr *ValidationRequiredError
	hadSuccess := false

	for _, endpoint := range antigravityQuotaURLs {
		resp, err := postAntigravityEndpoint(ctx, call, endpoint, accessToken, reqBody)
		if err != nil {
			if ctx.Err() != nil {
				return QuotaSnapshot{}, ctx.Err()
			}
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return QuotaSnapshot{}, fmt.Errorf("antigravity quota returned 401 unauthorized (token expired or revoked)")
		}
		if resp.StatusCode == http.StatusForbidden {
			if ve := parseValidationError(resp.Body); ve != nil {
				validationErr = ve
				break
			}
			lastErr = fmt.Errorf("antigravity quota returned 403 forbidden")
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("antigravity quota returned HTTP %d", resp.StatusCode)
			continue
		}

		groups, errParse := parseAntigravityPayload(resp.Body)
		if errParse != nil {
			lastErr = errParse
			continue
		}
		hadSuccess = true
		mergeGroups(merged, groups)
		if g, ok := merged["gemini"]; ok && (g.FiveHour != nil || g.Weekly != nil) {
			break
		}
	}

	if len(merged) > 0 {
		return QuotaSnapshot{ObservedAt: now.UTC(), Groups: merged}, nil
	}
	if validationErr != nil {
		return QuotaSnapshot{}, validationErr
	}
	if hadSuccess {
		return QuotaSnapshot{}, errors.New("antigravity quota response contained no recognized quota groups")
	}
	if lastErr == nil {
		lastErr = errors.New("antigravity quota unavailable")
	}
	return QuotaSnapshot{}, lastErr
}

func postAntigravityEndpoint(ctx context.Context, call hostCaller, endpoint, accessToken string, body []byte) (cpasdk.HTTPResponse, error) {
	resp, err := hostHTTPDo(ctx, call, http.MethodPost, endpoint, http.Header{
		"Authorization": {"Bearer " + accessToken},
		"Content-Type":  {"application/json"},
		"Accept":        {"application/json"},
		"User-Agent":    {antigravityPrimaryUA},
	}, body)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		return resp, err
	}
	// If it's a Google account validation / TOS error, do not retry with legacy UA.
	if parseValidationError(resp.Body) != nil {
		return resp, nil
	}
	legacy, errLegacy := hostHTTPDo(ctx, call, http.MethodPost, endpoint, http.Header{
		"Authorization": {"Bearer " + accessToken},
		"Content-Type":  {"application/json"},
		"Accept":        {"application/json"},
		"User-Agent":    {antigravityLegacyUA},
	}, body)
	if errLegacy != nil {
		return resp, nil
	}
	return legacy, nil
}

func hostHTTPDo(ctx context.Context, call hostCaller, method, url string, headers http.Header, body []byte) (cpasdk.HTTPResponse, error) {
	var op struct {
		OperationID string `json:"operation_id"`
	}
	if err := call(cpasdk.MethodHostHTTPOperationOpen, struct{}{}, &op); err != nil {
		return cpasdk.HTTPResponse{}, err
	}
	if op.OperationID == "" {
		return cpasdk.HTTPResponse{}, errors.New("host returned empty operation_id")
	}

	done := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-ctx.Done():
			_ = call(cpasdk.MethodHostHTTPCancel, map[string]string{"operation_id": op.OperationID}, nil)
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-joined
	}()

	var resp cpasdk.HTTPResponse
	err := call(cpasdk.MethodHostHTTPDo, map[string]any{
		"operation_id": op.OperationID,
		"method":       method,
		"url":          url,
		"headers":      headers,
		"body":         body,
	}, &resp)
	if err != nil {
		return cpasdk.HTTPResponse{}, err
	}
	if ctx.Err() != nil {
		return cpasdk.HTTPResponse{}, ctx.Err()
	}
	if len(resp.Body) > 2<<20 {
		return cpasdk.HTTPResponse{}, errors.New("quota response body too large")
	}
	return resp, nil
}

func parseAntigravityPayload(raw []byte) (map[string]GroupQuota, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decode antigravity quota json: %w", err)
	}
	groupsRaw, ok := root["groups"].([]any)
	if !ok {
		return nil, nil
	}
	out := make(map[string]GroupQuota)
	for _, item := range groupsRaw {
		rec, ok := item.(map[string]any)
		if !ok {
			continue
		}
		displayName := firstNonEmptyStr(asStr(rec["displayName"]), asStr(rec["display_name"]))
		groupKey := normalizeGroupKey(displayName)
		if groupKey == "" {
			continue
		}
		gq := GroupQuota{
			GroupKey:    groupKey,
			DisplayName: displayName,
		}
		bucketsRaw, _ := rec["buckets"].([]any)
		for _, bItem := range bucketsRaw {
			b, ok := bItem.(map[string]any)
			if !ok {
				continue
			}
			kind := normalizeWindowKind(
				firstNonEmptyStr(asStr(b["displayName"]), asStr(b["display_name"]), asStr(b["description"])),
				asStr(b["window"]),
			)
			if kind != "5h" && kind != "weekly" {
				continue
			}
			frac, okFrac := asFraction(b["remainingFraction"], b["remaining_fraction"])
			if !okFrac {
				continue
			}
			resetAt := parseResetTime(b["resetTime"], b["reset_time"])
			win := &QuotaWindow{
				Kind:             kind,
				RemainingPercent: math.Round(frac*10000) / 100,
				ResetAt:          resetAt,
			}
			if kind == "5h" && gq.FiveHour == nil {
				gq.FiveHour = win
			} else if kind == "weekly" && gq.Weekly == nil {
				gq.Weekly = win
			}
		}
		if gq.FiveHour != nil || gq.Weekly != nil {
			out[groupKey] = gq
		}
	}
	return out, nil
}

func mergeGroups(dst, src map[string]GroupQuota) {
	for k, v := range src {
		existing, ok := dst[k]
		if !ok {
			dst[k] = v
			continue
		}
		if existing.FiveHour == nil && v.FiveHour != nil {
			existing.FiveHour = v.FiveHour
		}
		if existing.Weekly == nil && v.Weekly != nil {
			existing.Weekly = v.Weekly
		}
		dst[k] = existing
	}
}

func normalizeGroupKey(displayName string) string {
	n := strings.ToLower(strings.TrimSpace(displayName))
	switch {
	case n == "gemini models" || strings.Contains(n, "gemini"):
		return "gemini"
	case n == "claude and gpt models" || strings.Contains(n, "claude") || strings.Contains(n, "gpt"):
		return "claude_gpt"
	default:
		return n
	}
}

func normalizeWindowKind(label, window string) string {
	n := strings.ToLower(strings.TrimSpace(label))
	n = strings.TrimSuffix(n, "remaining")
	n = strings.TrimRight(strings.TrimSpace(n), "-:")
	n = strings.TrimSpace(n)
	switch {
	case n == "5-hour limit" || n == "5 hour limit" || n == "five-hour limit" || n == "five hour limit":
		return "5h"
	case n == "weekly limit" || n == "week limit":
		return "weekly"
	}
	w := strings.ToLower(strings.TrimSpace(window))
	switch w {
	case "5h", "five-hour", "five_hour":
		return "5h"
	case "weekly", "week", "7d":
		return "weekly"
	default:
		return w
	}
}

func parseValidationError(body []byte) *ValidationRequiredError {
	if len(body) == 0 {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	errObj, _ := payload["error"].(map[string]any)
	var details []any
	if errObj != nil {
		details, _ = errObj["details"].([]any)
	}
	if len(details) == 0 {
		details, _ = payload["details"].([]any)
	}
	for _, raw := range details {
		d, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		reason := strings.ToUpper(strings.TrimSpace(asStr(d["reason"])))
		if reason == "VALIDATION_REQUIRED" || reason == "TOS_VIOLATION" {
			msg := ""
			if errObj != nil {
				msg = asStr(errObj["message"])
			}
			return &ValidationRequiredError{Reason: reason, Message: msg}
		}
	}
	return nil
}

func asStr(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func asFraction(vals ...any) (float64, bool) {
	for _, v := range vals {
		if v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if !math.IsNaN(n) && !math.IsInf(n, 0) {
				return clamp01(n), true
			}
		case int:
			return clamp01(float64(n)), true
		}
	}
	return 0, false
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func parseResetTime(vals ...any) time.Time {
	for _, v := range vals {
		s := asStr(v)
		if s == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func extractAntigravityMaterial(raw json.RawMessage) (accessToken, projectID string) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", ""
	}
	accessToken = firstNonEmptyStr(
		asStr(doc["access_token"]),
		asStr(doc["accessToken"]),
		asStr(doc["token"]),
	)
	projectID = firstNonEmptyStr(
		asStr(doc["project_id"]),
		asStr(doc["projectId"]),
		asStr(doc["quota_project_id"]),
		asStr(doc["project"]),
	)
	if projectID == "" {
		for _, nestedKey := range []string{"installed", "web"} {
			if nested, ok := doc[nestedKey].(map[string]any); ok {
				projectID = firstNonEmptyStr(asStr(nested["project_id"]), asStr(nested["projectId"]))
				if projectID != "" {
					break
				}
			}
		}
	}
	return accessToken, projectID
}

func patchDisabledJSON(raw json.RawMessage, disabled bool) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("parse auth json: %w", err)
	}
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	val, _ := json.Marshal(disabled)
	fields["disabled"] = val
	out, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode auth json: %w", err)
	}
	return out, nil
}
