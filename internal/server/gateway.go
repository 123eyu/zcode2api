package server

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	settings "zcode2api/internal/server/config"
	"zcode2api/internal/server/fault"
	wire "zcode2api/internal/server/protocol"
	"zcode2api/internal/server/shared"
)

func (a *App) GatewayHandler() http.Handler {
	return a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "authorization, content-type, x-api-key, anthropic-version, anthropic-beta, x-session-id, thread-id, session-id, x-zcode-instruction-mode, x-zcode-session-type, x-zcode-query-source, x-zcode-template-mode, x-zcode-reuse-tools")
		w.Header().Set("Access-Control-Expose-Headers", "X-Zcode-Instruction-Mode, X-Zcode-Compatibility, X-Zcode-Grammar-Validation, X-Zcode-Session-Type, X-Zcode-Query-Source, X-Zcode-Template-Mode, X-Zcode-Tools-Reused, X-Zcode-Token-Count, Retry-After, X-Retry-Attempts")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, PUT, DELETE, OPTIONS")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/v1/") || r.URL.Path == "/v1/v1" {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/v1")
		}
		if a.health(w, r, "gateway") {
			return
		}
		protocol := "chat"
		if strings.HasPrefix(r.URL.Path, "/v1/messages") {
			protocol = "anthropic"
		} else if strings.HasPrefix(r.URL.Path, "/v1/responses") {
			protocol = "responses"
		}
		k, f := a.authenticate(r)
		if f != nil {
			a.rejectBeforeBody(w, r, f, protocol)
			return
		}
		path := r.URL.Path
		switch {
		case r.Method == "GET" && (path == "/v1/models" || strings.HasPrefix(path, "/v1/models/")):
			aliases := shared.Obj(a.configValue("aliases"))
			models, err := a.models(r.Context(), k, aliases)
			if err != nil {
				a.log.Printf("read gateway model catalog: %v", err)
				a.sendFailure(w, gatewayStorageUnavailable("暂时无法读取模型列表"), protocol)
				return
			}
			if path != "/v1/models" {
				target := resolveModel(strings.TrimPrefix(path, "/v1/models/"), aliases)
				for _, v := range models {
					if v["id"] == target {
						w.Header().Set("X-Upstream-Model", target)
						writeJSON(w, 200, v)
						return
					}
				}
				writeJSON(w, 404, shared.M{"error": shared.M{"type": "not_found_error", "code": "model_not_found", "message": "模型不存在或当前密钥不可访问"}})
				return
			}
			var firstID, lastID any
			if len(models) > 0 {
				firstID = models[0]["id"]
				lastID = models[len(models)-1]["id"]
			}
			writeJSON(w, 200, shared.M{"object": "list", "data": models, "has_more": false, "first_id": firstID, "last_id": lastID})
			return
		case r.Method == "GET" && path == "/v1/usage":
			var remain any
			if k["quota_limit"] != nil {
				remain = max(int64(0), shared.Integer(k["quota_limit"])-shared.Integer(k["used_units"]))
			}
			writeJSON(w, 200, shared.M{"key": shared.M{"id": k["id"], "name": k["name"], "created_at": k["created_at"]}, "used_units": k["used_units"], "quota_limit": k["quota_limit"], "remaining": remain, "expires_at": k["expires_at"], "last_used_at": k["last_used_at"], "server_time": shared.NowMS()})
			return
		case strings.HasPrefix(path, "/v1/responses/") && (r.Method == "GET" || r.Method == "DELETE"):
			id := strings.TrimPrefix(path, "/v1/responses/")
			keyID := shared.Str(k["id"])
			if r.Method == "DELETE" {
				writeJSON(w, 200, shared.M{"id": id, "object": "response", "deleted": a.responses.delete(id, keyID)})
				return
			}
			entry, ok := a.responses.get(id, keyID, true)
			if ok {
				writeJSON(w, 200, entry.Response)
			} else {
				writeJSON(w, 404, shared.M{"error": shared.M{"type": "invalid_request_error", "code": "response_not_found", "message": fmt.Sprintf("响应不存在（仅保留最近 %d 条，重启后失效）", maxStoredResponses)}})
			}
			return
		case r.Method == "POST" && (path == "/v1/chat/completions" || path == "/v1/messages" || path == "/v1/responses" || path == "/v1/messages/count_tokens"):
			if path != "/v1/messages/count_tokens" {
				if failure := keyQuotaFailure(k); failure != nil {
					a.rejectBeforeBody(w, r, failure, protocol)
					return
				}
			}
			preparing := time.Now()
			body, e := readBody(w, r)
			if e != nil {
				a.sendFailure(w, e.(*fault.Failure), protocol)
				return
			}
			requestedModel := shared.Str(body["model"])
			aliases := shared.Obj(a.configValue("aliases"))
			model := resolveModel(requestedModel, aliases)
			if model == "" {
				a.sendFailure(w, &fault.Failure{Kind: "invalid", Code: "unsupported_model", Message: "网关仅支持 " + strings.Join(wire.SupportedModels(), "、")}, protocol)
				return
			}
			w.Header().Set("X-Upstream-Model", model)
			if wire.ModelSuffix.MatchString(requestedModel) {
				w.Header().Set("X-Model-Context-Hint", "not-enforced")
			}
			if !modelAllowed(k, model, aliases) {
				a.sendFailure(w, &fault.Failure{Kind: "permission", Code: "model_not_allowed", Message: "模型不在该密钥白名单"}, protocol)
				return
			}
			level, err := a.effectiveEffort(body, k)
			if err != nil {
				a.sendFailure(w, &fault.Failure{Kind: "invalid", Code: "invalid_reasoning_effort", Message: err.Error()}, protocol)
				return
			}
			if path == "/v1/messages/count_tokens" {
				a.handleCountTokens(w, r, body, model, level)
				return
			}
			a.handleInference(w, r, body, k, protocol, model, level, &requestTiming{start: started, preparing: preparing})
			return
		}
		writeJSON(w, 404, shared.M{"error": shared.M{"type": "invalid_request_error", "code": "not_found", "message": "未知路径 " + r.Method + " " + path}})
	}))
}

func (a *App) models(ctx context.Context, k, aliases shared.M) ([]shared.M, error) {
	pools, err := a.accountPools(ctx, shared.Str(k["group_order"]), "a.id,a.capabilities")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	wildcard := false
	for _, pool := range pools {
		for _, account := range pool.accounts {
			models := shared.Arr(shared.Parse(account.row["capabilities"], nil))
			wildcard = wildcard || len(models) == 0
			for _, id := range models {
				ids[shared.Lower(id)] = true
			}
		}
	}
	aliasesByTarget := map[string][]string{}
	for alias := range aliases {
		target := resolveModel(alias, aliases)
		aliasesByTarget[target] = append(aliasesByTarget[target], alias)
	}
	out := []shared.M{}
	for _, target := range wire.SupportedModels() {
		if (!wildcard && !ids[strings.ToLower(target)]) || !modelAllowed(k, target, aliases) {
			continue
		}
		matches := aliasesByTarget[target]
		if matches == nil {
			matches = []string{}
		}
		sort.Strings(matches)
		out = append(out, shared.M{"id": target, "object": "model", "type": "model", "created": 0, "created_at": "1970-01-01T00:00:00Z", "display_name": target, "owned_by": "zcode-start-plan", "aliases": matches, "context_window": wire.ContextWindow, "max_output_tokens": wire.MaxOutputTokens})
	}
	sort.Slice(out, func(i, j int) bool {
		return shared.Str(out[i]["id"]) < shared.Str(out[j]["id"])
	})
	return out, nil
}

func (a *App) handleCountTokens(w http.ResponseWriter, r *http.Request, body shared.M, model, level string) {
	const protocol = "anthropic"
	source, err := a.parseInferenceSource(r)
	if err != nil {
		a.sendFailure(w, err.(*fault.Failure), protocol)
		return
	}
	tools, err := wire.NewToolCatalog(r.Context(), a.root, body["tools"], protocol)
	if err != nil {
		a.sendFailure(w, err.(*fault.Failure), protocol)
		return
	}
	upstream, err := wire.BuildRequest(wire.ForTokenCount, body, protocol, model, level, tools, &wire.InstructionContext{}, source.Template)
	if err != nil {
		a.sendFailure(w, err.(*fault.Failure), protocol)
		return
	}
	setCompatibilityHeader(w, upstream)
	w.Header().Set("X-Zcode-Token-Count", "estimated")
	writeJSON(w, 200, shared.M{"input_tokens": wire.EstimateInputTokens(upstream.Body)})
}

func setCompatibilityHeader(w http.ResponseWriter, upstream *wire.PreparedRequest) {
	if len(upstream.Compatibility) > 0 {
		w.Header().Set("X-Zcode-Compatibility", strings.Join(upstream.Compatibility, ", "))
	}
}

func (a *App) rejectBeforeBody(w http.ResponseWriter, r *http.Request, f *fault.Failure, protocol string) {
	// On closing HTTP/1 connections net/http skips its normal body drain.
	// Unread upload data can then reset the socket before the client receives the error.
	if r.ProtoMajor == 1 && r.Close && r.ContentLength != 0 && r.Header.Get("Expect") == "" {
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err == nil {
			_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 256<<10))
		}
	}
	a.sendFailure(w, f, protocol)
}

func (a *App) sendFailure(w http.ResponseWriter, f *fault.Failure, protocol string) {
	status, shape := wire.ErrorShape(f, protocol)
	if f.RetryAfter > 0 || status == 429 && f.Code != "quota_exceeded" || status == 503 || status == 529 {
		d := f.RetryAfter
		if d <= 0 {
			d = busyWait(a.retryParams())
		}
		w.Header().Set("Retry-After", fmt.Sprint(max(1, int(math.Ceil(d.Seconds())))))
	}
	w.Header().Set("X-Retry-Attempts", fmt.Sprint(f.Attempts))
	body := shared.M{"error": shape}
	if protocol == "anthropic" {
		body["type"] = "error"
	}
	writeJSON(w, status, body)
}

// Claude Code composes user_id as user_<id>_session_<sid>_account_<acct>, so
// the session id must be extracted from the middle of the string, not its end.
// The quantifier stays lazy so the capture cannot swallow a following segment.
var sessionPattern = regexp.MustCompile(`(?:^|_)session_([a-zA-Z0-9-]{8,128}?)(?:_|$)`)

func validSessionID(id string) string {
	if len(id) > 1024 {
		return ""
	}
	return strings.TrimSpace(id)
}

// An explicit session may override a Responses parent. Codex headers are
// fallbacks, with each thread taking precedence over its enclosing session.
func conversationSessionID(h http.Header, metadata shared.M, keyID, parentID string) string {
	id := validSessionID(h.Get("X-Session-Id"))
	if userID, _ := metadata["user_id"].(string); id == "" && userID != "" {
		if m, ok := shared.Parse(userID, nil).(shared.M); ok {
			raw, _ := m["session_id"].(string)
			id = validSessionID(raw)
		} else if match := sessionPattern.FindStringSubmatch(userID); match != nil {
			id = match[1]
		}
	}
	if id == "" && parentID != "" {
		return parentID
	}
	if id == "" {
		id = validSessionID(h.Get("Thread-Id"))
	}
	if id == "" {
		id = validSessionID(h.Get("Session-Id"))
	}
	if id == "" {
		return ""
	}
	// Preserve the upstream ID that existing clients get for an explicit session.
	return shared.Hash(keyID + ":" + shared.Hash(id)[:24])[:32]
}

func inputItems(v any) []any {
	if s, ok := v.(string); ok {
		return []any{shared.M{"role": "user", "content": s}}
	}
	return shared.Arr(v)
}

// Matches ZCode runner-attribution.ts at fec975905a2abd4c07e35c40d51fa097a2258ec9.
var querySourcePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func (a *App) parseInferenceSource(r *http.Request) (inferenceSource, error) {
	cfg := a.config(
		"zcode_template_mode", "zcode_subagent_template",
		"zcode_subagent_insert_enabled", "zcode_subagent_harness_enabled", "zcode_subagent_files_enabled", "zcode_subagent_comments_enabled",
		"zcode_subagent_finishing_work_enabled", "zcode_subagent_memory_notes_enabled",
	)
	mode := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Zcode-Template-Mode")))
	explicitMode := mode != ""
	source := inferenceSource{
		SessionType: strings.ToLower(strings.TrimSpace(r.Header.Get("X-Zcode-Session-Type"))),
		QuerySource: strings.TrimSpace(r.Header.Get("X-Zcode-Query-Source")),
	}
	switch source.SessionType {
	case "", "main", "subagent":
	default:
		return source, fault.Invalid("X-Zcode-Session-Type 仅支持 main 或 subagent")
	}
	if !explicitMode {
		mode = shared.Str(shared.Fallback(cfg["zcode_template_mode"], wire.TemplateMain))
		if source.SessionType == "main" {
			mode = wire.TemplateMain
		} else if source.SessionType == "subagent" {
			mode = wire.TemplateSubagent
		}
	}
	custom := shared.Str(cfg["zcode_subagent_template"])
	if mode == wire.TemplateSubagent && shared.Truth(cfg["zcode_subagent_insert_enabled"]) && strings.TrimSpace(custom) == "" {
		custom = defaultSubagentInsert
	}
	template, err := wire.NewSystemTemplate(mode, custom)
	if err != nil {
		return source, err
	}
	template.InsertEnabled = shared.Truth(cfg["zcode_subagent_insert_enabled"])
	template.HarnessEnabled = shared.Truth(cfg["zcode_subagent_harness_enabled"])
	template.FilesEnabled = shared.Truth(cfg["zcode_subagent_files_enabled"])
	template.CommentsEnabled = shared.Truth(cfg["zcode_subagent_comments_enabled"])
	template.FinishingWorkEnabled = shared.Truth(cfg["zcode_subagent_finishing_work_enabled"])
	template.MemoryNotesEnabled = shared.Truth(cfg["zcode_subagent_memory_notes_enabled"])
	if explicitMode && source.SessionType != "" && source.SessionType != template.SessionType() {
		return source, fault.Invalid("X-Zcode-Session-Type 与 X-Zcode-Template-Mode 不一致")
	}
	source.Template, source.SessionType = template, template.SessionType()
	if source.QuerySource == "" {
		source.QuerySource = template.QuerySource()
	} else if !querySourcePattern.MatchString(source.QuerySource) {
		// Official attribution omits invalid query sources instead of sending them.
		source.QuerySource = ""
	}
	return source, nil
}

type responseOptions struct {
	stream, includeUsage, store bool
}

func parseResponseOptions(body shared.M, protocol string) (responseOptions, error) {
	var opts responseOptions
	var ok bool
	if value := body["stream"]; value != nil {
		if opts.stream, ok = value.(bool); !ok {
			return opts, fault.Invalid("stream 必须为布尔值")
		}
	}
	switch protocol {
	case "chat":
		if value := body["stream_options"]; value != nil {
			fields, ok := value.(shared.M)
			if !ok {
				return opts, fault.Invalid("stream_options 必须为对象")
			}
			if usage := fields["include_usage"]; usage != nil {
				if opts.includeUsage, ok = usage.(bool); !ok {
					return opts, fault.Invalid("stream_options.include_usage 必须为布尔值")
				}
			}
		}
	case "responses":
		opts.store = true
		if value := body["store"]; value != nil {
			if opts.store, ok = value.(bool); !ok {
				return opts, fault.Invalid("store 必须为布尔值")
			}
		}
	}
	return opts, nil
}

func (a *App) handleInference(w http.ResponseWriter, r *http.Request, body, k shared.M, protocol, model, level string, timing *requestTiming) {
	options, e := parseResponseOptions(body, protocol)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	source, failure := a.parseInferenceSource(r)
	if failure != nil {
		a.sendFailure(w, failure.(*fault.Failure), protocol)
		return
	}
	w.Header().Set("X-Zcode-Session-Type", source.SessionType)
	w.Header().Set("X-Zcode-Template-Mode", source.Template.Mode)
	if source.QuerySource != "" {
		w.Header().Set("X-Zcode-Query-Source", source.QuerySource)
	}
	// Continuation overrides replace top-level fields. The original input is
	// kept separately for storing just this turn in the response history.
	payload := maps.Clone(body)
	var previous responseEntry
	if protocol == "responses" && shared.Truth(body["previous_response_id"]) {
		switch body["input"].(type) {
		case nil, string, []any:
		default:
			a.sendFailure(w, fault.Invalid("input 必须为字符串或数组").(*fault.Failure), protocol)
			return
		}
		entry, ok := a.responses.get(shared.Str(body["previous_response_id"]), shared.Str(k["id"]), false)
		if !ok {
			writeJSON(w, 404, shared.M{"error": shared.M{"type": "invalid_request_error", "code": "response_not_found", "message": "previous_response_id 不存在或不属于当前密钥"}})
			return
		}
		previous = entry
		payload["input"] = previous.History.withInput(inputItems(body["input"]))
	}
	var keepTools bool
	var reusedTools *responseToolSet
	if protocol == "responses" {
		switch strings.ToLower(strings.TrimSpace(r.Header.Get("X-Zcode-Reuse-Tools"))) {
		case "":
			keepTools = previous.Tools != nil
		case "true":
			keepTools = true
		case "false":
		default:
			a.sendFailure(w, &fault.Failure{Kind: "invalid", Code: "unsupported_request", Message: "X-Zcode-Reuse-Tools 只能为 true 或 false"}, protocol)
			return
		}
		if keepTools {
			reusedTools = previous.reuseTools(payload)
		}
	}
	mode := shared.Str(shared.Fallback(r.Header.Get("X-Zcode-Instruction-Mode"), payload["instruction_mode"]))
	if mode == "" && protocol != "anthropic" {
		mode = shared.Str(shared.Fallback(previous.InstructionMode, k["default_instruction_mode"]))
	}
	instructions, e := wire.NewInstructionContext(mode)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	tools, e := wire.NewToolCatalog(r.Context(), a.root, payload["tools"], protocol)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	upstream, e := wire.BuildRequest(wire.ForInference, payload, protocol, model, level, tools, instructions, source.Template)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	// Log the effort actually sent to the model, including compatibility conversions.
	level = shared.Str(shared.Obj(upstream.Body["output_config"])["effort"])
	setCompatibilityHeader(w, upstream)
	if reusedTools != nil {
		w.Header().Set("X-Zcode-Tools-Reused", "true")
	}
	if protocol != "anthropic" && instructions.Mode == "history" {
		w.Header().Set("X-Zcode-Instruction-Mode", "history")
	} else if instructions.Used {
		w.Header().Set("X-Zcode-Instruction-Mode", "scoped-system")
	}
	for _, definition := range tools.ByName {
		if definition.Grammar != nil {
			w.Header().Set("X-Zcode-Grammar-Validation", "llguidance-post-generation")
			break
		}
	}
	prefix := "chatcmpl-"
	if protocol == "responses" {
		prefix = "resp_"
	}
	if protocol == "anthropic" {
		prefix = "msg_"
	}
	id := prefix + shared.UUID()
	keyID := shared.Str(k["id"])
	sessionID := conversationSessionID(r.Header, shared.Obj(body["metadata"]), keyID, previous.SessionID)
	if sessionID == "" && protocol == "responses" {
		sessionID = shared.Hash(keyID + ":responses:" + shared.Hash(id)[:24])[:32]
	}
	affinity, sticky := keyID, shared.Num(k["sticky_minutes"])
	if sessionID != "" {
		affinity = "session:" + shared.Hash(sessionID + ":" + strings.ToLower(model))[:32]
		sticky = math.Max(0, shared.Num(a.configValue("conversation_affinity_minutes")))
	} else {
		// Anonymous requests may share a key's account preference. Each gets
		// its own upstream session, stable across all attempts of this request.
		sessionID = shared.Hash(id)[:32]
	}
	o := inferOptions{Key: k, KeyHash: shared.Hash(bearer(r)), Body: payload, Upstream: upstream, Tools: tools, Source: source, Protocol: protocol, Model: model, Level: level, ID: id, IP: a.ip(r), SessionID: sessionID, Affinity: affinity, Sticky: sticky, Stream: options.stream, Timing: timing}
	if protocol == "anthropic" {
		o.AnthropicBeta = r.Header.Values("Anthropic-Beta")
	}
	ctx, cancel := a.operationContext(r.Context(), 0)
	defer cancel()
	w.Header().Set("X-Inference-Driver", settings.InferenceDriver)
	var storageReason string
	defer func() { a.finishUsageTiming(id, timing, storageReason) }()
	var stream *wire.Stream
	if o.Stream {
		stream = wire.NewStream(w, r, protocol, id, model, options.includeUsage, tools)
		defer stream.End()
		o.OnEvent = stream.OnEvent
		stopStream := context.AfterFunc(stream.Ctx, cancel)
		defer stopStream()
	}
	timing.prepare = time.Since(timing.preparing)
	result, f := a.infer(ctx, o)
	if f != nil {
		if stream == nil || !stream.Fail(f) {
			a.sendFailure(w, f, protocol)
		}
		return
	}
	var response shared.M
	if stream == nil {
		response = wire.BuildResponse(protocol, result, model, id)
	} else if protocol == "responses" {
		response = stream.FinalResponse(result)
	}
	if protocol == "responses" {
		response["store"] = options.store
	}
	if options.store {
		entry := responseEntry{Key: keyID, SessionID: sessionID, Response: response}
		// Keep the instruction layout stable when the next turn omits a mode.
		if instructions.Mode == "history" || instructions.Mode == "scoped" {
			entry.InstructionMode = instructions.Mode
		}
		if keepTools {
			entry.Tools = reusedTools
			if definitions := shared.Arr(payload["tools"]); entry.Tools == nil && len(definitions) > 0 {
				entry.Tools = &responseToolSet{definitions: definitions, bytes: len(shared.JSON(definitions))}
			}
			if entry.Tools != nil {
				entry.ToolOptions = shared.M{}
				shared.CopyFields(entry.ToolOptions, payload, "tool_choice", "parallel_tool_calls")
			}
		}
		storageReason = a.responses.remember(entry, previous.History, inputItems(body["input"]), result.ContinuationItem())
		if storageReason != "" {
			response["store"] = false
			response["x_zcode_storage_error"] = shared.M{"code": storageReason, "message": "本轮已生成，历史超过保存上限。下一轮请显式提交会话历史。"}
			a.log.Printf("response %s 未保存: %s", id, storageReason)
		}
	}
	if stream != nil {
		stream.Complete(result, response)
		return
	}
	w.Header().Set("X-Retry-Attempts", fmt.Sprint(result.Attempts))
	writeJSON(w, 200, response)
}
