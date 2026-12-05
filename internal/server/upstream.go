package server

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	accountdata "zcode2api/internal/server/account"
	captchasdk "zcode2api/internal/server/captcha"
	"zcode2api/internal/server/fault"
	childproc "zcode2api/internal/server/process"
	wire "zcode2api/internal/server/protocol"
	routing "zcode2api/internal/server/proxy"
	"zcode2api/internal/server/shared"
)

type contentBuffer struct{ text, thinking, signature, partial strings.Builder }

type inferenceSource struct {
	SessionType string
	QuerySource string
	Template    wire.SystemTemplate
}

type inferOptions struct {
	Key, Body                                shared.M
	Upstream                                 *wire.PreparedRequest
	KeyHash                                  string
	Tools                                    *wire.ToolCatalog
	AnthropicBeta                            []string
	Source                                   inferenceSource
	Protocol, Model, Level, ID, IP, Affinity string
	SessionID                                string
	RetryAccount                             string // Preference for this request's next ordinary retry.
	Sticky                                   float64
	Stream                                   bool
	OnEvent                                  func(wire.Event) error
	OnAdmitted                               func()
	Timing                                   *requestTiming
	Admission                                time.Duration
	BudgetDeadline                           time.Time
	Throttle                                 *throttleWindow
	Recovery                                 *poolRecoveryLease
}

type requestTiming struct {
	start, preparing, sent    time.Time
	prepare, queue, retry     time.Duration
	upstreamFirst             *int64
	first, reason, text, last *int64
	attemptTrace              []attemptTrace
	attemptSteps              int
	logID, loggedMS           int64
}

type attemptTrace struct {
	Number    int                    `json:"number"`
	AccountID string                 `json:"account_id"`
	Stage     string                 `json:"stage"`
	Delivery  fault.InferenceOutcome `json:"delivery"`
	TraceID   string                 `json:"trace_id,omitempty"`
	Status    int                    `json:"http_status,omitempty"`
	Code      string                 `json:"error_code,omitempty"`
}

func (t *requestTiming) finishStep(step attemptTrace, failure *fault.Failure) {
	const limit = 8
	t.attemptSteps++
	step.Number = t.attemptSteps
	if failure != nil {
		fault.Classify(failure)
		step.Code = failure.Code
		if step.Code == "" || len(step.Code) > 96 {
			step.Code = failure.Kind
		}
	}
	// Keep the first failures and the final outcome. Sequence numbers expose gaps.
	if len(t.attemptTrace) == limit {
		t.attemptTrace[limit-1] = step
	} else {
		t.attemptTrace = append(t.attemptTrace, step)
	}
}

func (t *requestTiming) observeOutput(kind string) {
	v := time.Since(t.start).Milliseconds()
	if t.first == nil {
		t.first = &v
		upstream := time.Since(t.sent).Milliseconds()
		t.upstreamFirst = &upstream
	}
	t.last = &v
	if kind == "reasoning_delta" && t.reason == nil {
		t.reason = &v
	}
	if kind == "text_delta" && t.text == nil {
		t.text = &v
	}
}

func (t *requestTiming) snapshot() shared.M {
	value := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	var generation any
	if t.first != nil {
		generation = *t.last - *t.first
	}
	return shared.M{"origin": "gateway_entry", "prepare_ms": t.prepare.Milliseconds(), "queue_ms": t.queue.Milliseconds(), "retry_ms": t.retry.Milliseconds(), "ttft_ms": value(t.first), "upstream_ttft_ms": value(t.upstreamFirst), "first_reasoning_ms": value(t.reason), "first_text_ms": value(t.text), "generation_ms": generation, "total_ms": time.Since(t.start).Milliseconds()}
}

func (a *App) upstreamHeaders(token, session, id string, source inferenceSource) http.Header {
	version := wire.ZCodeVersion()
	clientPlatform := platform()
	osCategory := runtime.GOOS
	if osCategory == "darwin" {
		osCategory = "macos"
	}
	clientOSVersion := childproc.OSVersion()
	tz := os.Getenv("TZ")
	if tz == "" {
		tz = time.Now().Location().String()
		if tz == "Local" {
			_, offset := time.Now().Zone()
			if offset == 8*3600 {
				tz = "Asia/Shanghai"
			}
		}
	}
	h := http.Header{}
	for k, v := range map[string]string{"authorization": "Bearer " + token, "x-api-key": token, "content-type": "application/json", "anthropic-version": "2023-06-01", "user-agent": "ZCode/" + version, "x-zcode-app-version": version, "x-platform": clientPlatform, "x-client-language": "zh-CN", "x-client-timezone": tz, "x-os-category": osCategory, "x-os-version": clientOSVersion, "x-release-channel": "production", "http-referer": "https://zcode.z.ai", "x-title": "Z Code@electron", "x-zcode-agent": "glm", "x-session-id": session, "x-request-id": id, "x-query-id": shared.UUIDv7(), "x-zcode-trace-id": shared.UUID(), "x-zcode-session-type": source.SessionType} {
		h.Set(k, v)
	}
	if source.QuerySource != "" {
		h.Set("X-Zcode-Query-Source", source.QuerySource)
	}
	return h
}

func requestMetadataUserID(deviceMid, session string) string {
	return shared.JSON(shared.M{
		"device_id":    deviceMid,
		"account_uuid": "",
		"session_id":   session,
	})
}

func anthropicBetaHeader(values []string, webSearch bool) string {
	seen := map[string]bool{}
	var flags []string
	for _, value := range values {
		for flag := range strings.SplitSeq(value, ",") {
			flag = strings.TrimSpace(flag)
			if flag != "" && !seen[flag] {
				seen[flag] = true
				flags = append(flags, flag)
			}
		}
	}
	if webSearch && !seen[wire.NativeWebSearchBeta] {
		flags = append(flags, wire.NativeWebSearchBeta)
	}
	return strings.Join(flags, ",")
}

var errStopSSE = errors.New("message_stop")

func watchStreamIdle(timeout time.Duration, cancel context.CancelCauseFunc) (func(), func()) {
	if timeout <= 0 {
		noop := func() {}
		return noop, noop
	}
	var mu sync.Mutex
	var timer *time.Timer
	deadline := time.Now().Add(timeout)
	mu.Lock()
	timer = time.AfterFunc(timeout, func() {
		mu.Lock()
		defer mu.Unlock()
		if deadline.IsZero() {
			return
		}
		// A timer callback can run after fresh output has moved the deadline.
		if remaining := time.Until(deadline); remaining > 0 {
			timer.Reset(remaining)
			return
		}
		deadline = time.Time{}
		cancel(&fault.Failure{Kind: "timeout", Code: "stream_idle_timeout", Message: "上游长时间未返回有效内容"})
	})
	mu.Unlock()
	progress := func() {
		mu.Lock()
		if now := time.Now(); now.Before(deadline) {
			deadline = now.Add(timeout)
		}
		mu.Unlock()
	}
	stop := func() {
		mu.Lock()
		deadline = time.Time{}
		timer.Stop()
		mu.Unlock()
	}
	return progress, stop
}

type attemptUsage struct {
	AccountID string   `json:"account_id"`
	State     string   `json:"state"`
	Usage     shared.M `json:"usage,omitempty"`
}

func (attempt *attemptUsage) record(raw shared.M, finalUsage bool) {
	if len(raw) == 0 {
		return
	}
	reported := wire.ReportedUsage(raw)
	if len(reported) == 0 {
		return
	}
	attempt.Usage, attempt.State = reported, "partial"
	if finalUsage && (reported["totalTokens"] != nil || reported["inputTokens"] != nil && reported["outputTokens"] != nil) {
		attempt.State = "complete"
	}
}

func readModelErrorBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(body)) > limit {
		return body[:limit], errors.New("上游错误响应体超过读取上限")
	}
	return body, err
}

// Execution evidence is meaningful even when the response ends prematurely.
func modelErrorOutcome(f *fault.Failure, rawUsage shared.M, complete bool) fault.InferenceOutcome {
	counts := wire.ReportedUsage(rawUsage)
	if shared.Integer(counts["outputTokens"]) > 0 || shared.Integer(counts["reasoningTokens"]) > 0 {
		return fault.InferenceStarted
	}
	for _, n := range shared.Obj(rawUsage["server_tool_use"]) {
		if shared.Integer(n) > 0 {
			return fault.InferenceStarted
		}
	}
	if !complete {
		return fault.InferenceUnknown
	}
	for _, n := range counts {
		if shared.Integer(n) > 0 {
			return fault.InferenceUnknown
		}
	}
	switch fault.Classify(f).Kind {
	case "auth", "quota", "busy", "rate_limit", "permission", "invalid", "context", "risk", "account_risk":
		return fault.InferenceRejected
	case "overload":
		// Retry-After also applies to future requests. Only an explicit
		// provider refusal tells us what happened to this generation.
		switch f.Code {
		case "1312", "engine_overloaded_error", "overloaded_error":
			return fault.InferenceRejected
		}
	}
	if f.Status == http.StatusProxyAuthRequired {
		return fault.InferenceRejected
	}
	return fault.InferenceUnknown
}

func (a *App) inferHTTP(parent context.Context, account shared.M, o inferOptions, attempts *[]attemptUsage) (result *wire.Result, failure *fault.Failure) {
	initial := attemptTrace{AccountID: shared.Str(account["id"]), Stage: "admission", Delivery: fault.InferenceNotSent}
	step := initial
	defer func() { o.Timing.finishStep(step, failure) }()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	params := shared.Obj(a.configValue("http"))
	timers := []*time.Timer{}
	timer := func(code, label string, d time.Duration) *time.Timer {
		if d <= 0 {
			return nil
		}
		t := time.AfterFunc(d, func() { cancel(&fault.Failure{Kind: "timeout", Code: code, Message: label}) })
		timers = append(timers, t)
		return t
	}
	timer("inference_timeout", "上游推理超时", shared.Ms(params["total_timeout_ms"]))
	firstTimer := timer("first_token_timeout", "上游首字超时", shared.Ms(params["first_token_timeout_ms"]))
	refreshIdle, stopIdle := watchStreamIdle(shared.Ms(params["idle_timeout_ms"]), cancel)
	defer stopIdle()
	admission := timer("retry_budget_exhausted", "故障重试超时", o.Admission)
	defer func() {
		for _, t := range timers {
			t.Stop()
		}
	}()
	admit := func() {
		if step.Delivery == fault.InferenceStarted {
			return
		}
		step.Delivery = fault.InferenceStarted
		if o.OnAdmitted != nil {
			o.OnAdmitted()
		}
		if firstTimer != nil {
			firstTimer.Stop()
		}
		if admission != nil {
			admission.Stop()
		}
	}
	var usage shared.M
	var attempt *attemptUsage
	var res *http.Response
	upstreamAttempted := false
	requestDetail := shared.M{}
	var requestSecrets []string
	defer func() {
		if failure == nil {
			return
		}
		failure.InferenceOutcome = step.Delivery
		if failure.GatewayAdmissionFailure() {
			return
		}
		failure.Detail = fault.FailureDetail(failure)
		failure.Detail["inference_outcome"] = string(step.Delivery)
		if failure.SharedRestriction {
			failure.Detail["shared_restriction"] = true
		}
		for key, value := range requestDetail {
			failure.Detail[key] = value
		}
		if !failure.LocalOnly && !shared.Truth(failure.Detail["local_cooldown"]) {
			failure.Detail["upstream_attempted"] = upstreamAttempted
			failure.Detail["upstream_response_received"] = res != nil
		}
		if res != nil && !failure.LocalOnly {
			failure.Detail["http_status"] = res.StatusCode
			failure.Detail["response_headers"] = fault.FailureResponseHeaders(res.Header, requestSecrets...)
		}
		if len(usage) > 0 {
			// Preserve reported usage without filling in missing counters.
			failure.Detail["partial_usage"] = fault.FailureBody(shared.JSON(usage), requestSecrets...)
		}
		// Upstream errors occasionally echo a credential in free-form text.
		for _, key := range []string{"message", "body", "partial_usage"} {
			if value, ok := failure.Detail[key].(string); ok {
				for _, secret := range requestSecrets {
					if secret != "" {
						value = strings.ReplaceAll(value, secret, "[REDACTED]")
					}
				}
				failure.Detail[key] = value
			}
		}
		defer func() { failure.Message = fault.ConciseFailureMessage(failure) }()
		if step.Delivery == fault.InferenceStarted {
			failure.Detail["upstream_execution_started"] = true
		}
		// Keep a known refusal for account health even if cancellation races
		// with reading it. infer still honors cancellation before any replay.
		if step.Delivery == fault.InferenceRejected || failure.Kind == "auth" || failure.Kind == "quota" || failure.SharedRestriction {
			return
		}
		if parent.Err() != nil {
			failure.Kind, failure.Code, failure.Message = "canceled", "canceled", "客户端已断开"
			return
		}
		if cause, ok := context.Cause(ctx).(*fault.Failure); ok {
			failure.Kind, failure.Code, failure.Message = cause.Kind, cause.Code, cause.Message
			failure.Retryable = true
			failure.Detail["kind"], failure.Detail["code"], failure.Detail["message"] = cause.Kind, cause.Code, cause.Message
		}
	}()
	r := &wire.Result{Calls: []any{}, Usage: shared.M{}}
	metadata := maps.Clone(shared.Obj(o.Upstream.Body["metadata"]))
	metadata["user_id"] = requestMetadataUserID(
		shared.Str(account["device_mid"]),
		o.SessionID,
	)
	upstreamBody := shared.Merge(o.Upstream.Body, shared.M{"metadata": metadata})
	webSearchBeta := wire.NeedsWebSearchBeta(upstreamBody, o.Protocol)
	beta := anthropicBetaHeader(o.AnthropicBeta, webSearchBeta)
	requestID := shared.UUID()
	ctx, release, e := a.pinOutboundProxy(ctx, account)
	if e != nil {
		return nil, routing.AsProxyFailure(e)
	}
	defer release()
	scope := a.upstreamScope(ctx, account, a.origin, true)
	scope.inference = true
	scope.model = a.modelCooldownKey(shared.Str(account["id"]), o.Model)
	ctx, finish, gateFailure := a.beginUpstreamRequest(ctx, scope)
	if gateFailure != nil {
		return nil, gateFailure
	}
	defer func() { a.prepareProxyFailover(ctx, failure) }()
	defer func() { finish(failure) }()
	var verification captchaVerification
	defer func() {
		if failure != nil {
			a.rejectCaptchaVerification(verification)
		}
	}()
	client, e := a.client(ctx)
	if e != nil {
		return nil, &fault.Failure{Kind: "invalid", Message: e.Error()}
	}
	for verificationAttempt := 0; ; verificationAttempt++ {
		step.Stage = "verification"
		var f *fault.Failure
		verification, f = a.captchaHeaders(ctx, account, captchasdk.CaptchaPurposeInference, verificationAttempt > 0)
		if f != nil {
			return nil, f
		}
		req, err := http.NewRequestWithContext(ctx, "POST", a.origin+"/api/v1/zcode-plan/anthropic/v1/messages", strings.NewReader(shared.JSON(upstreamBody)))
		if err != nil {
			return nil, &fault.Failure{Message: err.Error()}
		}
		step.Stage = "credential"
		current, token, tokenFailure := a.currentAccountCredential(ctx, shared.Str(account["id"]), true)
		if tokenFailure != nil {
			return nil, tokenFailure
		}
		if !sameAccountSnapshot(current, account) {
			return nil, &fault.Failure{Kind: "server", Code: "account_snapshot_changed", Retryable: true, LocalOnly: true, Message: "账号凭据或出站配置已更新，需重新调度"}
		}
		if accountdata.LoginJWTExpiredAt(accountdata.JwtExpiresAt(token), shared.NowMS()) {
			return nil, &fault.Failure{Kind: "auth", Code: "login_expired", Status: 401, Message: "ZCode 登录已过期，请重新授权"}
		}
		if failure := validateCaptchaRequestToken(verification, account, token); failure != nil {
			return nil, failure
		}
		req.Header = a.upstreamHeaders(token, o.SessionID, requestID, o.Source)
		if beta != "" {
			req.Header.Set("Anthropic-Beta", beta)
		}
		// Keep the source header and metadata tied to the account's existing
		// device identity, as the official client does.
		if device := shared.Str(account["device_mid"]); device != "" {
			req.Header.Set("X-Device-Mid", device)
		}
		for key, values := range verification.Headers {
			req.Header[key] = values
		}
		step.Stage = "key_admission"
		if denied := a.authorizeDispatch(ctx, o, shared.Str(account["id"])); denied != nil {
			return nil, denied
		}
		requestDetail = shared.M{"request_id": req.Header.Get("X-Request-Id"), "trace_id": req.Header.Get("X-Zcode-Trace-Id"), "query_id": req.Header.Get("X-Query-Id"), "session_id": o.SessionID, "session_type": o.Source.SessionType, "query_source": o.Source.QuerySource, "template_mode": o.Source.Template.Mode}
		requestSecrets = append(requestSecrets, token, req.Header.Get("X-Aliyun-Captcha-Verify-Param"))
		r.TraceID = req.Header.Get("X-Zcode-Trace-Id")
		step.Stage, step.Delivery, step.TraceID = "transport", fault.InferenceUnknown, r.TraceID
		*attempts = append(*attempts, attemptUsage{AccountID: shared.Str(account["id"]), State: "unknown"})
		attempt = &(*attempts)[len(*attempts)-1]
		upstreamAttempted = true
		o.Timing.sent = time.Now()
		// The configured net/http Transport calls GotConn before it can write
		// the model POST, including on reused connections and HTTP/2 streams.
		var gotConn atomic.Bool
		trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) }}
		res, e = client.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
		if e != nil {
			if _, standard := client.Transport.(*http.Transport); standard && !gotConn.Load() {
				step.Delivery = fault.InferenceNotSent
			}
			return nil, routing.TransportFailure(ctx, e)
		}
		step.Stage, step.Status = "http_response", res.StatusCode
		refreshIdle()
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			// Accepted requests use the first-token timeout. Error responses and
			// verification retries must still fit within the admission budget.
			if admission != nil {
				admission.Stop()
			}
			break
		}
		b, readError := readModelErrorBody(res.Body, 1<<20)
		res.Body.Close()
		payload, parsed := shared.Parse(string(b), nil).(shared.M)
		rawUsage := shared.Obj(payload["usage"])
		attempt.record(rawUsage, false)
		if readError != nil {
			failure := routing.TransportFailure(ctx, readError)
			failure.Detail = fault.FailureDetail(failure)
			failure.Detail["body"] = fault.FailureBody(string(b), requestSecrets...)
			switch res.StatusCode {
			case http.StatusTooManyRequests:
				failure.Kind, failure.Code, failure.Status, failure.Message = "rate_limit", "rate_limit_error", res.StatusCode, "请求频率受限"
				failure.RetryAfter = fault.RetryAfter(res.Header.Get("Retry-After"), time.Now())
			case http.StatusServiceUnavailable, 529:
				failure.Kind, failure.Code, failure.Status, failure.Message = "overload", "overloaded_error", res.StatusCode, "上游服务过载"
				failure.RetryAfter = fault.RetryAfter(res.Header.Get("Retry-After"), time.Now())
			}
			failure.Detail["model_http_status"] = res.StatusCode
			step.Delivery = modelErrorOutcome(failure, rawUsage, false)
			return nil, failure
		}
		failure := fault.ParsedHTTPFailure(res, b, payload, requestSecrets...)
		failure.Detail["model_http_status"] = res.StatusCode
		// A 429 body may end in the middle of its usage object even with
		// a clean HTTP EOF. Keep the rate limit and withhold replay.
		complete := res.StatusCode != http.StatusTooManyRequests || parsed
		step.Delivery = modelErrorOutcome(failure, rawUsage, complete)
		captchaMode := shared.Str(shared.Fallback(shared.Obj(a.configValue("http", "captcha"))["mode"], "off"))
		if captchasdk.CaptchaExpired(failure) {
			failure.Kind, failure.Retryable = "risk", false
			if verification.Headers.Get("X-Aliyun-Captcha-Verify-Param") != "" {
				a.rejectCaptchaVerification(verification)
				if failure.Code == "F014" || failure.Code == "F020" {
					a.invalidateCaptchaScene(a.captchaSceneKey(ctx))
				}
			} else {
				a.prepareCaptchaChallenge(ctx)
			}
			if verificationAttempt == 0 && captchaMode != "off" && step.Delivery == fault.InferenceRejected {
				o.Timing.finishStep(step, failure)
				step = initial
				res, upstreamAttempted, requestDetail = nil, false, nil
				continue
			}
		}
		return nil, failure
	}
	r.HTTPStatus = res.StatusCode
	defer res.Body.Close()
	if !strings.Contains(res.Header.Get("Content-Type"), "text/event-stream") {
		body, readError := readModelErrorBody(res.Body, fault.FailureBodyLimit)
		if len(body) == 0 && readError == nil {
			return nil, &fault.Failure{Status: http.StatusBadGateway, Code: "upstream_empty_response", Message: "上游结束响应，但未返回任何内容"}
		}
		payload := shared.Obj(shared.Parse(string(body), nil))
		rawUsage := shared.Obj(payload["usage"])
		attempt.record(rawUsage, false)
		if readError == nil {
			code := payload["code"]
			if len(shared.Obj(payload["error"])) > 0 || shared.Str(payload["type"]) == "error" || code != nil && !shared.CodeIs(code, 0) && !shared.CodeIs(code, 200) {
				// A successful HTTP status can still carry a business refusal.
				failure := fault.ParsedHTTPFailure(res, body, payload, requestSecrets...)
				failure.Detail["model_http_status"] = res.StatusCode
				step.Delivery = modelErrorOutcome(failure, rawUsage, true)
				return nil, failure
			}
		}
		detail := shared.M{"body": fault.FailureBody(string(body), requestSecrets...)}
		if readError != nil {
			detail["read_error"] = fault.BoundedFailureText(readError.Error())
		}
		failure := &fault.Failure{Status: 502, Code: "upstream_invalid_content_type", Message: "上游未返回 SSE 响应", Detail: detail}
		step.Delivery = modelErrorOutcome(failure, rawUsage, readError == nil)
		return nil, failure
	}
	content := map[int]shared.M{}
	step.Stage = "stream"
	openBlocks := map[int]*contentBuffer{}
	calls := map[int]shared.M{}
	toolIDs := map[string]bool{}
	var text, reasoning strings.Builder
	nativePending := []wire.Frame{}
	pendingBytes := 0
	stopped, finalUsage := false, false
	usage = shared.M{}
	defer func() {
		if failure != nil {
			attempt.record(usage, stopped && finalUsage)
		}
	}()
	hasOutput := false
	lastContentIndex := -1
	emptyCallIndices := []int{}
	var incompleteEvents []wire.Event
	// A retried non-streaming request starts with a fresh output. Streaming
	// requests feed the same assembler through Stream.OnEvent.
	var responseOutput *wire.ResponseOutput
	if o.Protocol == "responses" && !o.Stream {
		responseOutput = wire.NewResponseOutput(o.Tools)
	}
	nativeOutput := func() {
		if o.Protocol == "anthropic" {
			o.Timing.observeOutput("native_event")
		}
		refreshIdle()
		admit()
	}
	emit := func(ev wire.Event) error {
		visibleOutput := ev.HasText() || ev.Type == "tool_start" || ev.Type == "web_search_start"
		if visibleOutput {
			o.Timing.observeOutput(ev.Type)
			refreshIdle()
			admit()
		} else if ev.Type == "tool_delta" && ev.Delta != "" || ev.Type == "tool_end" ||
			ev.Type == "web_search_query" || ev.Type == "web_search_result" {
			refreshIdle()
		}
		if responseOutput != nil {
			return responseOutput.OnEvent(ev)
		}
		if o.OnEvent == nil {
			return nil
		}
		return o.OnEvent(ev)
	}
	finishTool := func(idx int, block shared.M, raw string) error {
		arguments := shared.First(block["input"], shared.M{})
		if o.Tools != nil {
			if err := o.Tools.ValidateCall(ctx, shared.Str(block["name"]), arguments); err != nil {
				return err
			}
		}
		if raw == "" {
			raw = shared.JSON(arguments)
			if err := emit(wire.Event{Type: "tool_delta", Index: idx, Delta: raw}); err != nil {
				return err
			}
		}
		hasOutput = true
		if o.Protocol == "chat" {
			calls[idx] = o.Tools.ChatCall(block, raw)
		}
		return emit(wire.Event{Type: "tool_end", Index: idx, Delta: raw, Block: block})
	}
	markIncompleteTool := func(idx int, block shared.M, partial string) {
		if r.IncompleteCalls == nil {
			r.IncompleteCalls = map[string]bool{}
		}
		r.IncompleteCalls[shared.Str(block["id"])] = true
		if block["type"] == "tool_use" {
			// Chat can expose partial function arguments. A custom call needs
			// a complete, validated input string, including for an empty input.
			if o.Protocol == "chat" && o.Tools.ByName[shared.Str(block["name"])].Kind == "function" {
				calls[idx] = o.Tools.ChatCall(block, partial)
			}
			if o.Protocol == "responses" {
				incompleteEvents = append(incompleteEvents, wire.Event{Type: "tool_incomplete", Index: idx, Delta: partial})
			}
		}
	}
	streamActivity := false
	e = wire.ReadSSE(res.Body, func(f wire.Frame) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Data == "" {
			return nil
		}
		v := shared.Parse(f.Data, nil)
		event, ok := v.(map[string]any)
		if !ok {
			return &fault.Failure{Status: 502, Code: "upstream_invalid_sse_json", Message: "上游 SSE JSON 无效", Detail: shared.M{"body": fault.FailureBody(f.Data, requestSecrets...)}}
		}
		typ := shared.Str(event["type"])
		idx := int(shared.Integer(event["index"]))
		if typ == "error" {
			wire.MergeUsageDelta(usage, shared.Obj(event["usage"]))
			failure := fault.ProviderFailure(event, 502, "", requestSecrets...)
			outcome := modelErrorOutcome(failure, usage, true)
			if step.Delivery != fault.InferenceStarted && (!streamActivity || outcome == fault.InferenceStarted) {
				step.Delivery = outcome
			}
			failure.Detail["body"] = fault.FailureBody(f.Data, requestSecrets...)
			return failure
		}
		if typ != "ping" {
			streamActivity = true
		}
		if typ == "message_start" {
			r.Native = shared.Clone(shared.Obj(event["message"]))
			maps.Copy(usage, shared.Obj(r.Native["usage"]))
			if len(r.Native) > 0 {
				a.acceptCaptchaVerification(ctx, &verification)
			}
		}
		if typ == "content_block_start" {
			block := shared.Obj(event["content_block"])
			// Hosted calls and opaque native output are execution evidence for
			// every client protocol, even when there is no public event to emit.
			switch shared.Str(block["type"]) {
			case "", "text", "thinking", "tool_use":
			default:
				if block["type"] == "server_tool_use" || len(block) > 1 {
					nativeOutput()
				}
			}
			if _, exists := content[idx]; exists {
				return fault.ProviderFailure(shared.M{"message": "上游内容块重复开始"}, 502, "")
			}
			lastContentIndex = idx
			b := shared.Clone(block)
			content[idx] = b
			buffer := &contentBuffer{}
			buffer.text.WriteString(shared.Str(b["text"]))
			buffer.thinking.WriteString(shared.Str(b["thinking"]))
			buffer.signature.WriteString(shared.Str(b["signature"]))
			openBlocks[idx] = buffer
			kind := shared.Str(b["type"])
			if wire.IsToolUseBlock(kind) {
				id, _ := b["id"].(string)
				name, _ := b["name"].(string)
				if strings.TrimSpace(id) == "" || toolIDs[id] || strings.TrimSpace(name) == "" {
					admit()
					return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_call", Message: "上游工具调用缺少 ID 或名称，或重复使用了 ID"}
				}
				toolIDs[id] = true
				if !o.Upstream.AllowsTool(name) {
					admit()
					return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_call", Message: "上游调用了本轮指定范围以外的工具"}
				}
				if kind == "tool_use" && o.Protocol != "anthropic" {
					if d := o.Tools.ByName[name]; d.Kind != "function" && d.Kind != "custom" {
						admit()
						return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_call", Message: "上游工具调用引用了未声明的工具"}
					}
				}
				if kind == "tool_use" {
					if e := emit(wire.Event{Type: "tool_start", Index: idx, ID: id, Name: name, Block: b}); e != nil {
						return e
					}
				}
			}
			if o.Protocol == "responses" && webSearchBeta && b["type"] == "server_tool_use" && b["name"] == "web_search" {
				id := shared.Str(b["id"])
				hasOutput = true
				if e := emit(wire.Event{Type: "web_search_start", ID: id}); e != nil {
					return e
				}
			}
			if shared.Truth(b["text"]) {
				s := shared.Str(b["text"])
				text.WriteString(s)
				if e := emit(wire.Event{Type: "text_delta", Index: idx, Text: s}); e != nil {
					return e
				}
			}
			if shared.Truth(b["thinking"]) {
				s := shared.Str(b["thinking"])
				reasoning.WriteString(s)
				if e := emit(wire.Event{Type: "reasoning_delta", Index: idx, Text: s}); e != nil {
					return e
				}
			}
		}
		if typ == "content_block_delta" {
			buffer := openBlocks[idx]
			if buffer == nil {
				return fault.ProviderFailure(shared.M{"message": "上游内容块缺少 start 事件"}, 502, "")
			}
			b := content[idx]
			d := shared.Obj(event["delta"])
			switch shared.Str(d["type"]) {
			case "text_delta":
				s := shared.Str(d["text"])
				buffer.text.WriteString(s)
				text.WriteString(s)
				if e := emit(wire.Event{Type: "text_delta", Index: idx, Text: s}); e != nil {
					return e
				}
			case "thinking_delta":
				s := shared.Str(d["thinking"])
				buffer.thinking.WriteString(s)
				reasoning.WriteString(s)
				if e := emit(wire.Event{Type: "reasoning_delta", Index: idx, Text: s}); e != nil {
					return e
				}
			case "signature_delta":
				if signature := shared.Str(d["signature"]); signature != "" {
					buffer.signature.WriteString(signature)
					nativeOutput()
				}
			case "citations_delta":
				b["citations"] = append(shared.Arr(b["citations"]), d["citation"])
			case "input_json_delta":
				s := shared.Str(d["partial_json"])
				buffer.partial.WriteString(s)
				if (b["type"] == "server_tool_use" || b["type"] == "mcp_tool_use") && s != "" {
					refreshIdle()
				}
				if b["type"] == "tool_use" {
					if e := emit(wire.Event{Type: "tool_delta", Index: idx, Delta: s}); e != nil {
						return e
					}
				}
			}
		}
		if typ == "content_block_stop" {
			buffer := openBlocks[idx]
			if buffer == nil {
				return fault.ProviderFailure(shared.M{"message": "上游内容块缺少 start 事件"}, 502, "")
			}
			delete(openBlocks, idx)
			b := content[idx]
			for field, value := range map[string]*strings.Builder{"text": &buffer.text, "thinking": &buffer.thinking, "signature": &buffer.signature} {
				if value.Len() > 0 || b[field] != nil {
					b[field] = value.String()
				}
			}
			kind := shared.Str(b["type"])
			partial := buffer.partial.String()
			inputComplete := true
			if wire.IsToolUseBlock(kind) {
				input, ok := b["input"].(shared.M)
				if partial != "" {
					input, ok = shared.Parse(partial, nil).(shared.M)
					if !ok {
						// A token limit may split a JSON object between deltas.
						inputComplete = false
						markIncompleteTool(idx, b, partial)
					} else {
						b["input"] = input
					}
				} else if b["input"] != nil && !ok {
					return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_input", Message: "上游工具调用的 input 必须为 JSON 对象"}
				}
				if partial == "" && len(input) == 0 {
					// Resolve the ambiguous empty placeholder at message_stop.
					emptyCallIndices = append(emptyCallIndices, idx)
				} else if kind == "tool_use" && inputComplete {
					if e := finishTool(idx, b, partial); e != nil {
						return e
					}
				}
			}
			if o.Protocol == "responses" {
				switch kind {
				case "server_tool_use":
					if b["name"] != "web_search" || !inputComplete {
						break
					}
					input := shared.Obj(b["input"])
					query, _ := input["search_query"].(string)
					if strings.TrimSpace(query) == "" {
						query, _ = input["query"].(string)
					}
					if e := emit(wire.Event{Type: "web_search_query", ID: shared.Str(b["id"]), Text: strings.TrimSpace(query)}); e != nil {
						return e
					}
				case "web_search_tool_result":
					if e := emit(wire.Event{Type: "web_search_result", ID: shared.Str(b["tool_use_id"]), Block: b}); e != nil {
						return e
					}
				case "text", "thinking":
					if e := emit(wire.Event{Type: "content_end", Index: idx, Block: b}); e != nil {
						return e
					}
				}
			}
		}
		if typ == "message_delta" || typ == "message_stop" {
			if delta := shared.Obj(event["usage"]); len(delta) > 0 && wire.MergeUsageDelta(usage, delta) {
				finalUsage = true
			}
		}
		if typ == "message_delta" {
			if r.Native == nil {
				return fault.ProviderFailure(shared.M{"message": "上游缺少 message_start"}, 502, "")
			}
			maps.Copy(r.Native, shared.Obj(event["delta"]))
		}
		if typ == "message_stop" {
			if r.Native == nil {
				return &fault.Failure{Status: http.StatusBadGateway, Code: "truncated_stream", Message: "上游事件流缺少 message_start"}
			}
			if len(openBlocks) > 0 {
				return fault.ProviderFailure(shared.M{"message": "上游事件流提前结束，内容块未关闭"}, 502, "")
			}
			// Final usage may still be available even if the terminal message is malformed.
			stopped = true
			r.FinishReason, _ = r.Native["stop_reason"].(string)
			if strings.TrimSpace(r.FinishReason) == "" {
				return &fault.Failure{
					Kind: "server", Status: http.StatusBadGateway, Code: "upstream_missing_stop_reason",
					Message: "上游结束响应时缺少有效的 stop_reason",
					Detail:  shared.M{"has_output_text": text.Len() > 0, "has_reasoning_text": reasoning.Len() > 0, "tool_calls_seen": len(toolIDs)},
				}
			}
			if len(r.IncompleteCalls) > 0 && !r.Incomplete() {
				return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_input", Message: "上游工具参数 JSON 不完整", Detail: shared.M{"stop_reason": r.FinishReason, "incomplete_tool_calls": len(r.IncompleteCalls)}}
			}
			for _, idx := range emptyCallIndices {
				block := content[idx]
				// A paused hosted turn can be resumed with its native call intact.
				pausedHostedCall := r.FinishReason == "pause_turn" && block["type"] != "tool_use" && block["input"] != nil
				if idx == lastContentIndex && r.Incomplete() && !pausedHostedCall {
					markIncompleteTool(idx, block, "")
					continue
				}
				if block["input"] == nil {
					block["input"] = shared.M{}
				}
				if block["type"] == "tool_use" {
					if e := finishTool(idx, block, ""); e != nil {
						return e
					}
				}
			}
			for _, event := range incompleteEvents {
				if e := emit(event); e != nil {
					return e
				}
			}
			hasOutput = hasOutput || text.Len() > 0 || reasoning.Len() > 0 || len(r.IncompleteCalls) > 0
			if !hasOutput && o.Protocol == "anthropic" {
				for _, block := range content {
					switch shared.Str(block["type"]) {
					case "", "text", "thinking", "tool_use":
						continue
					}
					if len(block) > 1 {
						hasOutput = true
						break
					}
				}
			}
			if !hasOutput && !r.Incomplete() && r.FinishReason != "stop_sequence" {
				return &fault.Failure{Status: http.StatusBadGateway, Code: "upstream_empty_response", Message: "上游结束响应，但未返回任何内容", Detail: shared.M{"stop_reason": r.FinishReason}}
			}
			admit()
		}
		if o.Stream && o.Protocol == "anthropic" {
			nativePending = append(nativePending, f)
			pendingBytes += len(f.Raw)
			if step.Delivery != fault.InferenceStarted && pendingBytes > 1<<20 {
				return fault.ProviderFailure(shared.M{"message": "上游 SSE 前导事件超过 1MB"}, 502, "")
			}
			if step.Delivery == fault.InferenceStarted {
				for _, p := range nativePending {
					if e := emit(wire.Event{Type: "native_event", Frame: p}); e != nil {
						return e
					}
				}
				nativePending = nil
				pendingBytes = 0
			}
		}
		if stopped {
			return errStopSSE
		}
		return nil
	})
	if e != nil && e != errStopSSE {
		if f, ok := e.(*fault.Failure); ok {
			return nil, f
		}
		return nil, &fault.Failure{Kind: "network", Code: "upstream_stream_error", Message: e.Error(), Retryable: true}
	}
	if !stopped {
		return nil, &fault.Failure{Status: 502, Code: "truncated_stream", Kind: "server", Message: "上游事件流提前结束，缺少 message_stop", Retryable: true}
	}
	indices := []int{}
	for i := range content {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	blocks := []any{}
	for _, i := range indices {
		blocks = append(blocks, content[i])
		if call := calls[i]; call != nil {
			r.Calls = append(r.Calls, call)
		}
	}
	r.Native["content"], r.Native["usage"] = blocks, usage
	r.Text, r.Reasoning = text.String(), reasoning.String()
	if responseOutput != nil {
		r.Output = responseOutput.Finish(r)
	}
	attempt.record(usage, finalUsage)
	r.Usage = attempt.Usage
	if hasOutput {
		switch {
		case attempt.State != "complete" || r.Usage["inputTokens"] == nil || r.Usage["outputTokens"] == nil:
			r.UsageWarning = "upstream_usage_missing"
		case shared.Num(r.Usage["outputTokens"]) == 0:
			r.UsageWarning = "upstream_usage_zero"
		}
	}
	return r, nil
}
