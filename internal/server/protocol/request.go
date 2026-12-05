package protocol

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"zcode2api/internal/server/fault"
	"zcode2api/internal/server/shared"
)

var ModelSuffix = regexp.MustCompile(`(?i)\[(1m|200k)\]$`)

var toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func positiveRequestLimit(value any) (int64, bool) {
	n, ok := shared.ExactInteger(value)
	return n, ok && n > 0 && n <= 1<<53-1
}

func blocks(v any) ([]any, error) {
	if v == nil {
		return []any{}, nil
	}
	if s, ok := v.(string); ok {
		if s == "" {
			return []any{}, nil
		}
		return []any{shared.M{"type": "text", "text": s}}, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fault.Invalid("消息 content 必须为字符串或内容块数组")
	}
	out := []any{}
	for _, v := range list {
		c := shared.Obj(v)
		switch shared.Str(c["type"]) {
		case "text", "image", "document", "tool_use", "tool_result", "thinking", "redacted_thinking":
			out = append(out, shared.Clone(c))
		case "input_text", "output_text":
			out = append(out, shared.M{"type": "text", "text": c["text"]})
		case "image_url", "input_image":
			u := shared.Str(c["image_url"])
			if m, ok := c["image_url"].(map[string]any); ok {
				u = shared.Str(m["url"])
			}
			if u == "" {
				return nil, fault.Invalid("图片缺少 image_url")
			}
			source := shared.M{"type": "url", "url": u}
			if strings.HasPrefix(u, "data:") {
				p := strings.SplitN(strings.TrimPrefix(u, "data:"), ";base64,", 2)
				if len(p) != 2 {
					return nil, fault.Invalid("图片 data URL 无效")
				}
				source = shared.M{"type": "base64", "media_type": p[0], "data": p[1]}
			}
			out = append(out, shared.M{"type": "image", "source": source})
		default:
			return nil, fault.Invalid("当前 HTTP 协议转换不支持内容块 " + shared.Str(c["type"]))
		}
	}
	return out, nil
}

func toolResultMessage(id, content any) (shared.M, error) {
	callID, ok := id.(string)
	if !ok || strings.TrimSpace(callID) == "" {
		return nil, fault.Invalid("工具结果缺少调用 ID")
	}
	if _, ok := content.(string); !ok {
		parts, err := blocks(content)
		if err != nil {
			return nil, err
		}
		content = parts
	}
	return shared.M{"role": "user", "content": []any{shared.M{"type": "tool_result", "tool_use_id": callID, "content": content}}}, nil
}

// Anthropic requires tool results before text in the user turn following tool_use.
func conversationMessages(messages []any) []any {
	out := []any{}
	for _, value := range messages {
		m := shared.Obj(value)
		if len(out) > 0 && shared.Obj(out[len(out)-1])["role"] == m["role"] {
			previous := shared.Obj(out[len(out)-1])
			previous["content"] = append(shared.Arr(previous["content"]), shared.Arr(m["content"])...)
		} else {
			out = append(out, m)
		}
	}
	for _, value := range out {
		m := shared.Obj(value)
		if m["role"] != "user" {
			continue
		}
		results, other := []any{}, []any{}
		for _, value := range shared.Arr(m["content"]) {
			block := shared.Obj(value)
			if block["type"] == "tool_result" {
				results = append(results, value)
			} else {
				other = append(other, value)
			}
		}
		if len(results) > 0 {
			m["content"] = append(results, other...)
		}
	}
	return out
}

type RequestPurpose uint8

const (
	ForInference RequestPurpose = iota
	ForTokenCount
)

// Adjacent messages with the same role form one Anthropic turn. Inspect native
// messages in place so signed blocks, cache breakpoints and string content survive.
func validateToolHistory(messages []any, purpose RequestPurpose) error {
	pending := map[string]bool{}
	previousRole := ""
	userContentStarted := false
	for i, value := range messages {
		message := shared.Obj(value)
		role, _ := message["role"].(string)
		if role != "user" && role != "assistant" && role != "system" {
			return fault.Invalid(fmt.Sprintf("messages[%d].role 只支持 user、assistant 和 system", i))
		}
		// Claude Code inserts system updates between messages. They do not
		// start a new tool turn or reset the ordering of user content.
		if role != "system" && role != previousRole {
			if previousRole == "user" && len(pending) > 0 {
				return fault.Invalid("上一轮工具调用尚有结果缺失")
			}
			userContentStarted = false
			previousRole = role
		}
		if _, ok := message["content"].(string); ok {
			userContentStarted = userContentStarted || role == "user"
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			return fault.Invalid("消息 content 必须为字符串或内容块数组")
		}
		for _, value := range content {
			block := shared.Obj(value)
			switch shared.Str(block["type"]) {
			case "tool_use":
				id, _ := block["id"].(string)
				name, _ := block["name"].(string)
				if role != "assistant" || strings.TrimSpace(id) == "" || pending[id] || strings.TrimSpace(name) == "" {
					return fault.Invalid("tool_use 必须在 assistant 消息中提供工具名和本轮唯一的调用 ID")
				}
				if _, ok := block["input"].(shared.M); !ok {
					return fault.Invalid("历史 tool_use 的 input 必须为 JSON 对象")
				}
				pending[id] = true
			case "tool_result":
				id, _ := block["tool_use_id"].(string)
				if role != "user" || !pending[id] || userContentStarted {
					return fault.Invalid("tool_result 必须位于下一轮 user 内容开头，并对应尚未返回结果的调用 ID")
				}
				delete(pending, id)
			default:
				userContentStarted = userContentStarted || role == "user"
			}
		}
	}
	// A token-count snapshot may end while tools are running. Once ordinary
	// user content starts, the missing results can no longer be appended.
	if len(pending) > 0 && (purpose != ForTokenCount || userContentStarted) {
		return fault.Invalid("需要提交上一轮工具调用的结果才能继续生成")
	}
	return nil
}

func ChatMessages(items any, instructions *InstructionContext, tools *ToolCatalog) ([]any, error) {
	list, ok := items.([]any)
	if !ok {
		return nil, fault.Invalid("messages 必须为数组")
	}
	out := []any{}
	conversation := false
	for _, v := range list {
		m := shared.Obj(v)
		message, e := chatMessage(m, instructions, tools, conversation)
		if e != nil {
			return nil, e
		}
		if message != nil {
			out = append(out, message)
		}
		conversation = conversation || (m["role"] != "system" && m["role"] != "developer")
	}
	return out, nil
}

func chatMessage(m shared.M, instructions *InstructionContext, tools *ToolCatalog, conversation bool) (shared.M, error) {
	role := shared.Str(m["role"])
	if role == "system" || role == "developer" {
		return instructions.message(m, conversation)
	}
	if role == "tool" {
		return toolResultMessage(m["tool_call_id"], m["content"])
	}
	if role != "user" && role != "assistant" {
		return nil, fault.Invalid("不支持消息角色 " + role)
	}
	content, e := blocks(m["content"])
	if e != nil {
		return nil, e
	}
	calls, ok := m["tool_calls"].([]any)
	if m["tool_calls"] != nil && (!ok || len(calls) > 0 && role != "assistant") {
		return nil, fault.Invalid("tool_calls 必须是 assistant 消息的调用数组")
	}
	for _, v := range calls {
		call := shared.Obj(v)
		kind := shared.Str(shared.Fallback(call["type"], "function"))
		block, e := tools.historyCall(call["id"], kind, shared.Obj(call[kind]))
		if e != nil {
			return nil, e
		}
		content = append(content, block)
	}
	// A display-only reasoning message has no signed content to replay.
	if role == "assistant" && len(content) == 0 && shared.Truth(m["reasoning_content"]) {
		return nil, nil
	}
	return shared.M{"role": role, "content": content}, nil
}

func (tools *ToolCatalog) historyCall(id any, kind string, call shared.M) (shared.M, error) {
	callID, ok := id.(string)
	name, _ := call["name"].(string)
	if !ok || strings.TrimSpace(callID) == "" || !toolName.MatchString(name) {
		return nil, fault.Invalid("历史工具调用需要有效的调用 ID 和工具名称")
	}
	var input shared.M
	switch kind {
	case "custom":
		text, ok := call["input"].(string)
		if !ok {
			return nil, fault.Invalid("历史 custom 工具的 input 必须为字符串")
		}
		input = shared.M{"input": text}
	case "function":
		switch args := call["arguments"].(type) {
		case string:
			input, _ = shared.Parse(args, nil).(shared.M)
		case shared.M:
			input = args
		}
		if input == nil {
			return nil, fault.Invalid("历史 function 工具的 arguments 必须为 JSON 对象，无参调用请传 {}")
		}
	default:
		return nil, fault.Invalid("不支持的历史工具调用类型 " + kind)
	}
	return shared.M{"type": "tool_use", "id": callID, "name": tools.historyName(call), "input": input}, nil
}

func ResponseMessages(input any, instructions *InstructionContext, tools *ToolCatalog) ([]any, error) {
	if s, ok := input.(string); ok {
		b, e := blocks(s)
		return []any{shared.M{"role": "user", "content": b}}, e
	}
	if input != nil {
		if _, ok := input.([]any); !ok {
			return nil, fault.Invalid("input 必须为字符串或数组")
		}
	}
	out := []any{}
	conversation := false
	for _, v := range shared.Arr(input) {
		if history, ok := v.(nativeAssistantHistory); ok {
			out = append(out, shared.M{"role": "assistant", "content": shared.CloneValue(history.Content)})
			conversation = true
			continue
		}
		m := shared.Obj(v)
		switch shared.Str(m["type"]) {
		case "function_call", "custom_tool_call":
			if m["status"] == "incomplete" {
				continue
			}
			kind := "function"
			if shared.Str(m["type"]) == "custom_tool_call" {
				kind = "custom"
			}
			block, e := tools.historyCall(m["call_id"], kind, m)
			if e != nil {
				return nil, e
			}
			out = append(out, shared.M{"role": "assistant", "content": []any{block}})
		case "function_call_output", "custom_tool_call_output":
			message, e := toolResultMessage(m["call_id"], m["output"])
			if e != nil {
				return nil, e
			}
			out = append(out, message)
		case "web_search_call":
			// Responses history carries the action and URLs, not Anthropic's
			// encrypted result blocks. Preserve the available context as text.
			if text := webSearchHistory(m); text != "" {
				out = append(out, shared.M{"role": "assistant", "content": []any{shared.M{"type": "text", "text": text}}})
			}
		case "reasoning":
			// Only gateway-stored history carries the original signed blocks.
			continue
		case "", "message":
			message, e := chatMessage(m, instructions, tools, conversation)
			if e != nil {
				return nil, e
			}
			if message != nil {
				if m["role"] == "assistant" {
					var annotations []any
					for _, value := range shared.Arr(m["content"]) {
						block := shared.Obj(value)
						if block["type"] == "output_text" {
							annotations = append(annotations, shared.Arr(block["annotations"])...)
						}
					}
					if links := webSearchLinks(annotations, "url_citation"); links != "" {
						message["content"] = append(shared.Arr(message["content"]), shared.M{"type": "text", "text": links})
					}
				}
				out = append(out, message)
			}
		default:
			return nil, fault.Invalid("当前 HTTP 协议转换不支持 Responses 输入 " + shared.Str(m["type"]))
		}
		if shared.Str(m["role"]) != "system" && shared.Str(m["role"]) != "developer" {
			conversation = true
		}
	}
	return out, nil
}

// Only Body is sent upstream. The other fields describe conversions for the
// caller and constrain new tool calls without changing the conversation history.
type PreparedRequest struct {
	Body          shared.M
	Compatibility []string
	selectedTool  string
	noToolCalls   bool
}

func (p *PreparedRequest) AllowsTool(name string) bool {
	return !p.noToolCalls && (p.selectedTool == "" || p.selectedTool == name)
}

func BuildRequest(purpose RequestPurpose, body shared.M, protocol, model, level string, catalog *ToolCatalog, instructions *InstructionContext, template SystemTemplate) (*PreparedRequest, error) {
	body = cleanZCodeClientPrompt(body, protocol)
	if len(shared.Arr(body["functions"])) > 0 || body["function_call"] != nil {
		return nil, fault.Invalid("请使用 tools，不支持旧版 functions")
	}
	if n := body["n"]; n != nil && !shared.IntegerInRange(n, 1, 1) {
		return nil, fault.Invalid("仅支持 n=1")
	}
	system := []any{}
	instructions.System = &system
	if protocol != "anthropic" && instructions.Mode == "history" {
		// Preinstall the bridge so the first later update cannot change system.
		instructions.tag = historyInstructionTag
		system = append(system, shared.M{"type": "text", "text": historyInstructionBridge})
	}
	tools := catalog.Tools
	var request shared.M
	var strictJSONOutput bool
	if protocol == "anthropic" {
		b, e := blocks(body["system"])
		if e != nil {
			return nil, e
		}
		system = append(system, b...)
		request = body
		// Native output_config.format requests schema enforcement directly.
		outputFormat := shared.Obj(shared.Obj(body["output_config"])["format"])
		strictJSONOutput = outputFormat["type"] == "json_schema"
		delete(request, "instruction_mode")
		for _, key := range []string{"reasoning_effort", "reasoningLevel", "thinking_level", "reasoning", "enable_thinking"} {
			delete(request, key)
		}
		if body["tools"] != nil {
			request["tools"] = tools
		}
	} else {
		if shared.Truth(body["instructions"]) {
			if _, e := instructions.message(shared.M{"role": "developer", "content": body["instructions"]}, false); e != nil {
				return nil, e
			}
		}
		var messages []any
		var e error
		if protocol == "chat" {
			messages, e = ChatMessages(body["messages"], instructions, catalog)
		} else {
			if body["conversation"] != nil {
				return nil, fault.Invalid("当前网关不支持 conversation，请使用 previous_response_id 或显式提交历史")
			}
			catalog.includeSearchSources = slices.Contains(shared.Arr(body["include"]), "web_search_call.action.sources")
			if value := body["max_tool_calls"]; value != nil {
				limit, ok := positiveRequestLimit(value)
				if !ok {
					return nil, fault.Invalid("max_tool_calls 必须为正整数")
				}
				for i, value := range tools {
					tool := shared.Obj(value)
					if tool["type"] == nativeWebSearchType {
						tools = slices.Clone(tools)
						tools[i] = shared.Merge(tool, shared.M{"max_uses": min(shared.Integer(tool["max_uses"]), limit)})
						break
					}
				}
			}
			messages, e = ResponseMessages(body["input"], instructions, catalog)
		}
		if e != nil {
			return nil, e
		}
		limit := shared.First(body["max_completion_tokens"], body["max_tokens"], body["max_output_tokens"], MaxOutputTokens)
		if protocol == "responses" && body["max_output_tokens"] != nil {
			limit = body["max_output_tokens"]
		}
		request = shared.M{"messages": conversationMessages(messages), "max_tokens": limit}
		shared.CopyFields(request, body, "temperature", "top_p", "top_k", "metadata", "thinking")
		if stop, ok := body["stop"]; ok {
			if s, ok := stop.(string); ok {
				stop = []any{s}
			}
			request["stop_sequences"] = stop
		}
		if len(tools) > 0 {
			request["tools"] = tools
		}
		choice := body["tool_choice"]
		parallel := body["parallel_tool_calls"]
		if choice != nil || parallel != nil {
			c := shared.M{}
			switch shared.Str(choice) {
			case "", "auto":
				c["type"] = "auto"
			case "none":
				c["type"] = "none"
			case "required":
				c["type"] = "any"
			default:
				m := shared.Obj(choice)
				kind := shared.Str(m["type"])
				if protocol == "responses" && isWebSearch(kind) {
					if !catalog.HasWebSearch() {
						return nil, fault.Invalid("tool_choice 未匹配到已声明的 web_search")
					}
					c = shared.M{"type": "tool", "name": webSearchName}
					break
				}
				if kind != "function" && kind != "custom" {
					return nil, fault.Invalid("无法转换 tool_choice")
				}
				name, e := catalog.choiceName(m)
				if e != nil {
					return nil, e
				}
				c = shared.M{"type": "tool", "name": name}
			}
			if parallel != nil {
				allowed, ok := parallel.(bool)
				if !ok {
					return nil, fault.Invalid("parallel_tool_calls 必须为布尔值")
				}
				if c["type"] != "none" {
					c["disable_parallel_tool_use"] = !allowed
				}
			}
			request["tool_choice"] = c
		}
		format := shared.Obj(shared.First(body["response_format"], shared.Obj(body["text"])["format"]))
		if len(format) > 0 && shared.Str(format["type"]) != "text" {
			if shared.Str(format["type"]) != "json_schema" {
				return nil, fault.Invalid("上游只转换 json_schema 结构化输出")
			}
			jsonSchema := shared.Obj(format["json_schema"])
			if value := shared.First(jsonSchema["strict"], format["strict"]); value != nil {
				strict, ok := value.(bool)
				if !ok {
					return nil, fault.Invalid("JSON Schema 的 strict 必须为布尔值")
				}
				strictJSONOutput = strict
			}
			request["output_config"] = shared.M{"format": shared.M{"type": "json_schema", "schema": shared.First(jsonSchema["schema"], format["schema"])}}
		}
	}
	if purpose == ForInference && strictJSONOutput && (model == ModelGLM53Flash || model == ModelGLM54) {
		return nil, &fault.Failure{Status: 400, Kind: "invalid", Code: "unsupported_response_format", Message: "模型 " + model + " 的上游接口无法保证输出符合指定的 JSON Schema", LocalOnly: true}
	}
	prepared := &PreparedRequest{Body: request}
	if instructions.Used {
		prepared.Compatibility = append(prepared.Compatibility, "instruction-roles-and-scope-approximated")
	}
	if err := prepared.applyModelThinking(level); err != nil {
		return nil, err
	}
	required, err := prepared.adaptToolChoice()
	if err != nil {
		return nil, err
	}
	if required {
		system = append(system, shared.M{"type": "text", "text": "For your next response, call at least one of the tools provided for this request using its declared input schema."})
	}
	if protocol == "anthropic" && (model == ModelGLM53Flash || model == ModelGLM54) {
		for _, tool := range shared.Arr(request["tools"]) {
			if shared.Obj(tool)["type"] == "mcp_toolset" {
				return nil, &fault.Failure{Status: 400, Kind: "invalid", Code: "unsupported_mcp_toolset", Message: "模型 " + model + " 的上游 Messages 接口不支持原生 mcp_toolset"}
			}
		}
	}
	if err := prepared.applySystemTemplate(system, template); err != nil {
		return nil, err
	}
	request["model"], request["stream"] = model, true
	if value, present := request["max_tokens"]; present {
		limit, ok := positiveRequestLimit(value)
		if !ok || limit > MaxOutputTokens {
			return nil, fault.Invalid(fmt.Sprintf("输出 Token 上限必须是 1 到 %d 之间的整数", MaxOutputTokens))
		}
		request["max_tokens"] = limit
	} else {
		request["max_tokens"] = MaxOutputTokens
	}
	messages := shared.Arr(request["messages"])
	if len(messages) == 0 {
		return nil, fault.Invalid("messages/input 不能为空")
	}
	if err := validateToolHistory(messages, purpose); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (p *PreparedRequest) applyModelThinking(level string) error {
	raw := p.Body["thinking"]
	thinking := shared.Obj(raw)
	if thinking["type"] == "disabled" || level == "none" {
		// GLM requires thinking. Replace the disabled configuration as a unit
		// so a client budget cannot override the lowest supported effort.
		thinking, level = nil, "low"
		p.Compatibility = append(p.Compatibility, "reasoning-none-mapped-to-low")
	} else {
		switch raw.(type) {
		case nil, string, bool:
		case shared.M:
			if thinking["type"] != "enabled" && thinking["type"] != "adaptive" && !(thinking["type"] == nil && thinking["enabled"] == true) {
				return fault.Invalid("thinking.type 仅支持 enabled、adaptive 或 disabled")
			}
		default:
			return fault.Invalid("thinking 必须为对象、布尔值或思考档位")
		}
	}
	thinking = shared.Merge(thinking, shared.M{"type": "enabled"})
	delete(thinking, "enabled")
	p.Body["thinking"] = thinking
	if level != "" {
		p.Body["output_config"] = shared.Merge(shared.Obj(p.Body["output_config"]), shared.M{"effort": level})
	}
	return nil
}

// GLM accepts auto alongside thinking. Limit a named choice to its declared
// definition and tell the model a call is required for this response.
func (p *PreparedRequest) adaptToolChoice() (bool, error) {
	raw := p.Body["tool_choice"]
	if raw == nil {
		return false, nil
	}
	choice := shared.Obj(raw)
	if kind, ok := raw.(string); ok {
		choice = shared.M{"type": kind}
	}
	if v, present := choice["disable_parallel_tool_use"]; present {
		if _, ok := v.(bool); !ok {
			return false, fault.Invalid("disable_parallel_tool_use 必须为布尔值")
		}
	}
	tools := shared.Arr(p.Body["tools"])
	hasTools := len(tools) > 0 || len(shared.Arr(p.Body["mcp_servers"])) > 0
	switch choice["type"] {
	case "auto", "none":
		p.noToolCalls = choice["type"] == "none"
		if hasTools {
			p.Body["tool_choice"] = choice
		} else {
			delete(p.Body, "tool_choice")
		}
		return false, nil
	case "any", "required":
		if !hasTools {
			return false, fault.Invalid("强制工具调用需要至少一个已声明的工具")
		}
	case "tool":
		name, _ := choice["name"].(string)
		i := slices.IndexFunc(tools, func(t any) bool { return shared.Obj(t)["name"] == name })
		if name == "" || i < 0 {
			return false, fault.Invalid("tool_choice 未匹配到已声明的工具")
		}
		p.selectedTool = name
		p.Body["tools"] = []any{tools[i]}
		// A legacy MCP server can expose tools even without a toolset.
		delete(p.Body, "mcp_servers")
	default:
		return false, fault.Invalid("tool_choice 仅支持 auto、none、any、required 或指定工具")
	}
	auto := shared.M{"type": "auto"}
	shared.CopyFields(auto, choice, "disable_parallel_tool_use")
	p.Body["tool_choice"] = auto
	p.Compatibility = append(p.Compatibility, "required-tool-choice-mapped-to-auto")
	return true, nil
}
