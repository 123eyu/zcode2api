package protocol

import (
	"maps"
	"math"
	"strings"
	"time"
	"zcode2api/internal/server/fault"
	"zcode2api/internal/server/shared"
)

// Store only counters reported by the provider. Missing and explicit zero have
// different meanings when a stream ends before the final usage event.
func ReportedUsage(u shared.M) shared.M {
	counts := shared.M{}
	add := func(key string, values ...any) {
		for _, value := range values {
			if n, ok := shared.ExactInteger(value); ok && n >= 0 {
				counts[key] = n
				return
			}
		}
	}
	add("inputTokens", u["inputTokens"], u["input_tokens"], u["prompt_tokens"])
	add("outputTokens", u["outputTokens"], u["output_tokens"], u["completion_tokens"])
	add("totalTokens", u["totalTokens"], u["total_tokens"])
	add("reasoningTokens", u["reasoningTokens"], shared.Obj(u["output_tokens_details"])["reasoning_tokens"], shared.Obj(u["completion_tokens_details"])["reasoning_tokens"])
	add("cacheReadTokens", u["cacheReadTokens"], u["cachedInputTokens"], u["cache_read_input_tokens"], shared.Obj(u["input_tokens_details"])["cached_tokens"], shared.Obj(u["prompt_tokens_details"])["cached_tokens"])
	add("cacheWriteTokens", u["cacheWriteTokens"], u["cacheCreationTokens"], u["cache_creation_input_tokens"])
	if u["inputTokens"] == nil && u["input_tokens"] != nil && counts["inputTokens"] != nil {
		// Anthropic input_tokens excludes the cache reads and writes.
		sum := sumTokens(counts["inputTokens"], u["cache_read_input_tokens"], u["cache_creation_input_tokens"])
		if sum != nil {
			counts["inputTokens"] = sum
		}
	}
	return counts
}

// Usage frames carry cumulative counters. A new input or output replaces
// earlier spellings of that counter and invalidates the previous frame's total.
func MergeUsageDelta(usage, delta shared.M) (hasOutputOrTotal bool) {
	counters := ReportedUsage(delta)
	if counters["inputTokens"] != nil {
		delete(usage, "inputTokens")
		delete(usage, "input_tokens")
		delete(usage, "prompt_tokens")
	}
	if counters["outputTokens"] != nil {
		delete(usage, "outputTokens")
		delete(usage, "output_tokens")
		delete(usage, "completion_tokens")
	}
	hasOutputOrTotal = counters["outputTokens"] != nil || counters["totalTokens"] != nil
	if hasOutputOrTotal || counters["inputTokens"] != nil {
		delete(usage, "totalTokens")
		delete(usage, "total_tokens")
	}
	mergeUsageFields(usage, delta)
	return hasOutputOrTotal
}

// Later frames may contain null optional counters or only part of a details
// object. Preserve the reported values and allow an explicit zero to replace them.
func mergeUsageFields(usage, delta shared.M) {
	for key, value := range delta {
		if value == nil {
			continue
		}
		if previous, ok := usage[key].(shared.M); ok {
			if fields, ok := value.(shared.M); ok {
				merged := maps.Clone(previous)
				mergeUsageFields(merged, fields)
				value = merged
			}
		}
		usage[key] = value
	}
}

func sumTokens(values ...any) any {
	var sum int64
	known := false
	for _, value := range values {
		n, ok := shared.ExactInteger(value)
		if !ok || n < 0 {
			continue
		}
		if n > math.MaxInt64-sum {
			return nil
		}
		sum += n
		known = true
	}
	if known {
		return sum
	}
	return nil
}

// Count the known portion once. Cache and reasoning counters are subsets of
// input and output respectively. An explicit provider total takes precedence.
func CountedTokens(u shared.M) any {
	if total := u["totalTokens"]; total != nil {
		return total
	}
	input := u["inputTokens"]
	if input == nil {
		input = sumTokens(u["cacheReadTokens"], u["cacheWriteTokens"])
	}
	return sumTokens(input, shared.First(u["outputTokens"], u["reasoningTokens"]))
}

func chatUsage(u shared.M) shared.M {
	return shared.M{"prompt_tokens": shared.Integer(u["inputTokens"]), "completion_tokens": shared.Integer(u["outputTokens"]), "total_tokens": shared.Integer(CountedTokens(u)), "prompt_tokens_details": shared.M{"cached_tokens": shared.Integer(u["cacheReadTokens"])}, "completion_tokens_details": shared.M{"reasoning_tokens": shared.Integer(u["reasoningTokens"])}}
}

func responsesUsage(u shared.M) shared.M {
	return shared.M{"input_tokens": shared.Integer(u["inputTokens"]), "output_tokens": shared.Integer(u["outputTokens"]), "total_tokens": shared.Integer(CountedTokens(u)), "input_tokens_details": shared.M{"cached_tokens": shared.Integer(u["cacheReadTokens"])}, "output_tokens_details": shared.M{"reasoning_tokens": shared.Integer(u["reasoningTokens"])}}
}

func lengthFinish(s string) bool {
	s = strings.ToLower(s)
	return s == "model_context_window_exceeded" || strings.Contains(s, "length") || strings.Contains(s, "max_tokens") || strings.Contains(s, "max_output_tokens")
}

func (r *Result) Incomplete() bool {
	return lengthFinish(r.FinishReason) || r.FinishReason == "refusal" || r.FinishReason == "pause_turn"
}

func (r *Result) outputStatus() string {
	if r.Incomplete() {
		return "incomplete"
	}
	return "completed"
}

func chatFinishReason(r *Result) string {
	if r.FinishReason == "refusal" {
		return "content_filter"
	}
	if r.Incomplete() {
		return "length"
	}
	if len(r.Calls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func BuildResponse(protocol string, r *Result, model, id string) shared.M {
	if protocol == "anthropic" {
		if len(r.IncompleteCalls) > 0 {
			return shared.Merge(r.Native, shared.M{"content": r.completeNativeContent()})
		}
		return r.Native
	}
	if protocol == "chat" {
		m := shared.M{"role": "assistant", "content": shared.Nullable(r.Text)}
		if r.Reasoning != "" {
			m["reasoning_content"] = r.Reasoning
		}
		if len(r.Calls) > 0 {
			m["tool_calls"] = r.Calls
		}
		return shared.M{"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model, "choices": []any{shared.M{"index": 0, "message": m, "finish_reason": chatFinishReason(r)}}, "usage": chatUsage(r.Usage)}
	}
	return responsesResult(r, model, id, time.Now().Unix(), r.Output)
}

func responsesResult(r *Result, model, id string, created int64, output []any) shared.M {
	var incomplete any
	if r.Incomplete() {
		details := shared.M{}
		switch {
		case r.FinishReason == "refusal":
			details["reason"] = "content_filter"
		case lengthFinish(r.FinishReason):
			details["reason"] = "max_output_tokens"
		}
		incomplete = details
	}
	return shared.M{"id": id, "object": "response", "created_at": created, "status": r.outputStatus(), "model": model, "output": output, "output_text": r.Text, "incomplete_details": incomplete, "usage": responsesUsage(r.Usage)}
}

func ErrorShape(f *fault.Failure, protocol string) (int, shared.M) {
	status, typ := 502, "server_error"
	switch f.Kind {
	case "key_denied":
		status, typ = f.Status, "permission_error"
		switch status {
		case 401:
			typ = "authentication_error"
		case 429:
			typ = "insufficient_quota"
			if protocol == "anthropic" {
				typ = "rate_limit_error"
			}
		}
	case "exhausted", "account_unavailable":
		status = 503
	case "permission":
		status, typ = 403, "permission_error"
	case "canceled":
		status, typ = 499, "canceled"
	case "busy", "overload":
		status = 529
	case "rate_limit":
		status, typ = 429, "rate_limit_error"
	case "quota":
		status, typ = 403, "insufficient_quota"
	case "auth":
		status, typ = 401, "authentication_error"
	case "context":
		status, typ = 400, "context_length_exceeded"
	case "invalid":
		status, typ = 400, "invalid_request_error"
		if f.LocalOnly && f.Status > 0 {
			status = f.Status
		}
	case "timeout":
		status, typ = 504, "timeout"
	}
	if f.Status > 0 && f.Kind == "" {
		status = f.Status
		if status == 401 {
			typ = "authentication_error"
		}
	}
	if protocol == "anthropic" {
		if typ == "server_error" {
			typ = "api_error"
		}
		switch f.Kind {
		case "exhausted", "account_unavailable", "busy", "overload":
			typ = "overloaded_error"
		case "quota", "context":
			typ = "invalid_request_error"
		case "canceled", "timeout", "risk", "account_risk", "unknown", "server", "network":
			typ = "api_error"
		}
		if status == 413 {
			typ = "request_too_large"
		}
	}
	if f.Code == "account_pool_cooling" {
		status = 503
	}
	shape := shared.M{"type": typ, "code": shared.Fallback(f.Code, f.Kind), "message": f.Message}
	if f.InferenceOutcome == fault.InferenceUnknown {
		shape["message"] = f.Message + "（上游可能已执行，网关未重发本次尝试）"
	}
	if f.RetryAfter > 0 {
		// Streaming headers are already committed. Carry the same delay in the
		// error event so streaming clients can also avoid immediate retries.
		shape["retry_after"] = max(1, int(math.Ceil(f.RetryAfter.Seconds())))
	}
	return status, shape
}
