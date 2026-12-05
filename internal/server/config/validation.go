package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
	captchasdk "zcode2api/internal/server/captcha"
	wire "zcode2api/internal/server/protocol"
	routing "zcode2api/internal/server/proxy"
	"zcode2api/internal/server/shared"
)

const MaxUsageLogRetentionDays = (1<<63 - 1) / int64(24*time.Hour)

func ValidUsageLogRetentionDays(value any) bool {
	return shared.IntegerInRange(value, 1, MaxUsageLogRetentionDays)
}

func GitHubUpdateMirror(value any) (string, error) {
	base, ok := value.(string)
	if ok {
		base = strings.TrimSpace(base)
		if base == "" {
			return "", nil
		}
		u, err := url.Parse(base)
		if err == nil && len(base) <= 2048 && u.Scheme == "https" && u.Hostname() != "" &&
			u.User == nil && !u.ForceQuery && !strings.ContainsAny(base, "?#") {
			return strings.TrimRight(u.String(), "/"), nil
		}
	}
	return "", fmt.Errorf("GitHub 镜像基址须为 HTTPS URL，可留空，基址中请勿填写凭据、查询参数或片段")
}

func ValidateSettings(b shared.M) error {
	if value, present := b["github_update_mirror"]; present {
		if _, err := GitHubUpdateMirror(value); err != nil {
			return err
		}
	}
	if value, present := b["usage_log_retention_days"]; present && !ValidUsageLogRetentionDays(value) {
		return fmt.Errorf("调用记录保留天数须为 1 到 %d 之间的整数", MaxUsageLogRetentionDays)
	}
	if value, present := b["zcode_template_mode"]; present {
		mode, ok := value.(string)
		if !ok || (mode != wire.TemplateMain && mode != wire.TemplateSubagent) {
			return fmt.Errorf("模板模式仅支持 main 或 subagent")
		}
	}
	for _, key := range []string{
		"zcode_subagent_insert_enabled", "zcode_subagent_harness_enabled", "zcode_subagent_files_enabled", "zcode_subagent_comments_enabled",
		"zcode_subagent_finishing_work_enabled", "zcode_subagent_memory_notes_enabled",
	} {
		if value, present := b[key]; present {
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s 必须为布尔值", key)
			}
		}
	}
	if value, present := b["zcode_subagent_template"]; present {
		custom, ok := value.(string)
		if !ok || len(custom) > wire.MaxCustomTemplateBytes {
			return fmt.Errorf("自定义模板必须为不超过 256 KiB 的文本")
		}
	}
	if value, present := b["outbound_proxy"]; present {
		if err := routing.ValidateOutboundProxyFields(value); err != nil {
			return err
		}
	}
	// Older settings clients may still include this fixed field when saving.
	if v, ok := b["inference_driver"]; ok && shared.Str(v) != InferenceDriver {
		return fmt.Errorf("网关仅支持 HTTP 直连")
	}
	if v, ok := b["http"]; ok {
		h, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("http 必须为配置对象")
		}
		for _, k := range []string{"first_token_timeout_ms", "idle_timeout_ms", "total_timeout_ms"} {
			if v, ok := h[k]; ok {
				_, isFloat := v.(float64)
				_, isJSONNumber := v.(json.Number)
				n, isNumber := shared.Num(v), isFloat || isJSONNumber
				minimum := float64(1)
				if k == "total_timeout_ms" {
					minimum = 0
				}
				if !isNumber || n < minimum {
					return fmt.Errorf("%s 超时设置无效", k)
				}
			}
		}
		if v, ok := h["captcha"]; ok {
			if err := captchasdk.ValidateCaptchaOptions(v); err != nil {
				return err
			}
		}
	}
	if v, ok := b["poll_interval_sec"]; ok && shared.Num(v) < 1 {
		return fmt.Errorf("poll_interval_sec 必须大于等于 1")
	}
	if v, ok := b["poll_concurrency"]; ok && !shared.IntegerInRange(v, 1, shared.AccountOperationConcurrency) {
		return fmt.Errorf("poll_concurrency 必须是 1 到 %d 的整数", shared.AccountOperationConcurrency)
	}
	if enabled, present := b["daily_claim_enabled"]; present {
		if _, ok := enabled.(bool); !ok {
			return fmt.Errorf("daily_claim_enabled 必须为布尔值")
		}
	}
	if v, present := b["daily_claim_time"]; present && !validDailyClaimTime(shared.Str(v)) {
		return fmt.Errorf("daily_claim_time 须为 00:00–23:59 的 HH:MM 时间")
	}
	if v, present := b["conversation_affinity_minutes"]; present && (shared.Num(v) < 0 || shared.Num(v) > 10080) {
		return fmt.Errorf("conversation_affinity_minutes 须为 0 到 10080 的分钟数")
	}
	if v, ok := b["default_reasoning_level"]; ok && !ValidLevel(shared.Str(v)) {
		return fmt.Errorf("思考档位须为 low/high/max")
	}
	for _, k := range []string{"aliases", "retry"} {
		if v, ok := b[k]; ok {
			if _, ok := v.(map[string]any); !ok {
				return fmt.Errorf("%s 必须为配置对象", k)
			}
		}
	}
	for name, value := range shared.Obj(b["aliases"]) {
		id := wire.CanonicalModel(shared.Str(value))
		if id == "" {
			return fmt.Errorf("别名 %q 的目标模型不受支持", name)
		}
		if model := wire.CanonicalModel(name); model != "" && model != id {
			return fmt.Errorf("%s 只能映射到同名上游模型", name)
		}
	}
	return nil
}

func ValidLevel(s string) bool { return s == "low" || s == "high" || s == "max" }

func thinkingOff(value any) bool {
	switch v := value.(type) {
	case bool:
		return !v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "none", "disabled", "off", "false":
			return true
		}
	}
	return false
}

func Effort(b shared.M) (string, error) {
	reasoningOptions := shared.Obj(b["reasoning"])
	reasoning := reasoningOptions["effort"]
	if s, ok := b["reasoning"].(string); ok {
		reasoning = s
	}
	thinking := shared.Obj(b["thinking"])
	for _, value := range []any{thinking["type"], thinking["enabled"], b["thinking"], b["enable_thinking"], b["reasoning"], reasoningOptions["enabled"]} {
		if thinkingOff(value) {
			return "none", nil
		}
	}
	shorthand, _ := b["thinking"].(string)
	levels := []any{shared.Obj(b["output_config"])["effort"], b["reasoning_effort"], b["thinking_level"], b["reasoningLevel"], reasoning}
	if shorthand != "" {
		levels = append(levels, shorthand)
	}
	// A second spelling of effort must not mask an explicit request to turn thinking off.
	for _, value := range levels {
		if thinkingOff(value) {
			return "none", nil
		}
	}
	raw := shared.First(levels...)
	if raw == nil {
		switch shared.Str(thinking["type"]) {
		case "enabled", "adaptive":
			n := shared.Num(thinking["budget_tokens"])
			if n >= 24000 {
				return "max", nil
			}
			if n >= 8000 || n == 0 {
				return "high", nil
			}
			return "low", nil
		}
		return "", nil
	}
	switch strings.TrimSpace(shared.Lower(raw)) {
	case "low", "minimal":
		return "low", nil
	case "max", "xhigh":
		return "max", nil
	case "high", "medium", "default", "enabled":
		return "high", nil
	}
	return "", fmt.Errorf("无法识别请求的思考档位，可使用 low、high、max 或 none")
}
