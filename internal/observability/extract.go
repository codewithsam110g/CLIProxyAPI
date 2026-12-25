package observability

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/url"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

const previewMaxRunes = 400

// ExtractedRequest holds unredacted semantic fields extracted from a model request body.
type ExtractedRequest struct {
	RequestedModel string
	Stream         bool
	SystemPrompt   string
	UserPreview    string
	MessagesJSON   string
}

// ExtractedResponse holds unredacted semantic fields extracted from a model response body or stream.
type ExtractedResponse struct {
	ServingModel          string
	ResponseText          string
	ResponseThinking      string
	AssistantPreview      string
	ResponseToolCallsJSON string
	InputTokens           int64
	CacheReadTokens       int64
	CacheWriteTokens      int64
	OutputTokens          int64
	ReasoningTokens       int64
	HasUsage              bool
	UsageQuality          string
	ErrorClass            string
	ErrorMessage          string
}

// DetectProtocol maps an HTTP route path to its protocol identifier.
func DetectProtocol(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		return ProtocolClaude
	case strings.HasPrefix(path, "/v1/responses"),
		strings.HasPrefix(path, "/backend-api/codex/responses"):
		return ProtocolOpenAIResponses
	case strings.HasPrefix(path, "/v1/chat/completions"),
		strings.HasPrefix(path, "/v1/completions"),
		strings.HasPrefix(path, "/v1/alpha/search"),
		strings.HasPrefix(path, "/backend-api/codex/alpha/search"):
		return ProtocolOpenAIChat
	case strings.HasPrefix(path, "/v1beta/"):
		return ProtocolGemini
	default:
		return ""
	}
}

// IsSensitiveHeader reports whether an HTTP header holds transport authentication secrets.
func IsSensitiveHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization", "proxy-authorization", "x-api-key", "api-key",
		"cookie", "set-cookie", "x-management-key", "x-portal-session",
		"x-clickhouse-key", "x-auth-token":
		return true
	default:
		return false
	}
}

// SanitizeQuery strips secret query parameters such as ?key= and ?api_key=.
func SanitizeQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ""
	}
	for k := range vals {
		switch strings.ToLower(k) {
		case "key", "api_key", "apikey", "token", "access_token", "auth", "secret", "password":
			vals.Set(k, "[REDACTED]")
		}
	}
	return vals.Encode()
}

// TruncateUTF8 returns data truncated to at most maxBytes on a valid UTF-8 boundary.
func TruncateUTF8(data []byte, maxBytes int) ([]byte, bool) {
	if maxBytes <= 0 || len(data) <= maxBytes {
		return data, false
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(data[end]) {
		end--
	}
	if end == 0 {
		end = maxBytes
	}
	return data[:end], true
}

// TruncateStringUTF8 returns s truncated to at most maxBytes on a valid UTF-8 boundary.
func TruncateStringUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	if end == 0 {
		end = maxBytes
	}
	return s[:end], true
}

func previewText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func marshalCompact(v any) string {
	if v == nil {
		return ""
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// ExtractRequest extracts full unredacted prompt/message metadata from a request body.
func ExtractRequest(protocol, path string, body []byte) ExtractedRequest {
	out := ExtractedRequest{}
	if len(body) > 0 && gjson.ValidBytes(body) {
		out.RequestedModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
		out.Stream = gjson.GetBytes(body, "stream").Bool()
	}

	switch protocol {
	case ProtocolClaude:
		extractClaudeRequest(body, &out)
	case ProtocolOpenAIChat:
		extractOpenAIChatRequest(body, &out)
	case ProtocolOpenAIResponses:
		extractOpenAIResponsesRequest(body, &out)
	case ProtocolGemini:
		extractGeminiRequest(path, body, &out)
	}
	return out
}

func extractTextFromContent(content gjson.Result) string {
	if !content.Exists() || content.Type == gjson.Null {
		return ""
	}
	if content.Type == gjson.String {
		return content.String()
	}
	if content.IsArray() {
		var parts []string
		for _, item := range content.Array() {
			if item.Type == gjson.String {
				parts = append(parts, item.String())
				continue
			}
			itemType := item.Get("type").String()
			switch itemType {
			case "text", "input_text", "output_text", "":
				if t := item.Get("text").String(); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	if t := content.Get("text").String(); t != "" {
		return t
	}
	return ""
}

func extractClaudeRequest(body []byte, out *ExtractedRequest) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return
	}
	sys := gjson.GetBytes(body, "system")
	if sys.Exists() {
		if sys.Type == gjson.String {
			out.SystemPrompt = sys.String()
		} else if sys.IsArray() {
			var parts []string
			for _, block := range sys.Array() {
				if t := block.Get("text").String(); t != "" {
					parts = append(parts, t)
				}
			}
			out.SystemPrompt = strings.Join(parts, "\n\n")
		}
	}
	msgs := gjson.GetBytes(body, "messages")
	if msgs.Exists() {
		out.MessagesJSON = msgs.Raw
		arr := msgs.Array()
		for i := len(arr) - 1; i >= 0; i-- {
			if strings.EqualFold(arr[i].Get("role").String(), "user") {
				if t := extractTextFromContent(arr[i].Get("content")); strings.TrimSpace(t) != "" {
					out.UserPreview = previewText(t, previewMaxRunes)
					break
				}
			}
		}
	}
}

func extractOpenAIChatRequest(body []byte, out *ExtractedRequest) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return
	}
	msgs := gjson.GetBytes(body, "messages")
	if msgs.Exists() && msgs.IsArray() {
		out.MessagesJSON = msgs.Raw
		var sysParts []string
		arr := msgs.Array()
		for _, m := range arr {
			role := strings.ToLower(m.Get("role").String())
			if role == "system" || role == "developer" {
				if t := extractTextFromContent(m.Get("content")); t != "" {
					sysParts = append(sysParts, t)
				}
			}
		}
		out.SystemPrompt = strings.Join(sysParts, "\n\n")
		for i := len(arr) - 1; i >= 0; i-- {
			if strings.EqualFold(arr[i].Get("role").String(), "user") {
				if t := extractTextFromContent(arr[i].Get("content")); strings.TrimSpace(t) != "" {
					out.UserPreview = previewText(t, previewMaxRunes)
					break
				}
			}
		}
		return
	}
	if prompt := gjson.GetBytes(body, "prompt"); prompt.Exists() {
		text := extractTextFromContent(prompt)
		out.UserPreview = previewText(text, previewMaxRunes)
		out.MessagesJSON = marshalCompact([]map[string]string{{"role": "user", "content": text}})
		return
	}
	if query := gjson.GetBytes(body, "query"); query.Exists() {
		text := query.String()
		out.UserPreview = previewText(text, previewMaxRunes)
		out.MessagesJSON = marshalCompact([]map[string]string{{"role": "user", "content": text}})
	}
}

func extractOpenAIResponsesRequest(body []byte, out *ExtractedRequest) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return
	}
	var sysParts []string
	if instr := gjson.GetBytes(body, "instructions").String(); instr != "" {
		sysParts = append(sysParts, instr)
	}
	input := gjson.GetBytes(body, "input")
	if input.Exists() {
		if input.Type == gjson.String {
			text := input.String()
			out.UserPreview = previewText(text, previewMaxRunes)
			out.MessagesJSON = marshalCompact([]map[string]string{{"role": "user", "content": text}})
		} else if input.IsArray() {
			out.MessagesJSON = input.Raw
			arr := input.Array()
			for _, item := range arr {
				role := strings.ToLower(item.Get("role").String())
				if role == "system" || role == "developer" {
					if t := extractTextFromContent(item.Get("content")); t != "" {
						sysParts = append(sysParts, t)
					}
				}
			}
			for i := len(arr) - 1; i >= 0; i-- {
				item := arr[i]
				if strings.EqualFold(item.Get("role").String(), "user") {
					if t := extractTextFromContent(item.Get("content")); strings.TrimSpace(t) != "" {
						out.UserPreview = previewText(t, previewMaxRunes)
						break
					}
				}
			}
			if out.UserPreview == "" {
				for i := len(arr) - 1; i >= 0; i-- {
					if t := arr[i].Get("output").String(); strings.TrimSpace(t) != "" {
						out.UserPreview = previewText(t, previewMaxRunes)
						break
					}
				}
			}
		} else if input.IsObject() {
			out.MessagesJSON = "[" + input.Raw + "]"
			if t := extractTextFromContent(input.Get("content")); t != "" {
				out.UserPreview = previewText(t, previewMaxRunes)
			}
		}
	}
	out.SystemPrompt = strings.Join(sysParts, "\n\n")
}

func extractGeminiRequest(path string, body []byte, out *ExtractedRequest) {
	if idx := strings.Index(path, "/models/"); idx >= 0 {
		rest := path[idx+len("/models/"):]
		if colon := strings.IndexByte(rest, ':'); colon >= 0 {
			model := strings.TrimSpace(rest[:colon])
			action := strings.TrimSpace(rest[colon+1:])
			if out.RequestedModel == "" {
				out.RequestedModel = model
			}
			if strings.EqualFold(action, "streamGenerateContent") {
				out.Stream = true
			}
		} else if out.RequestedModel == "" {
			out.RequestedModel = strings.TrimSpace(rest)
		}
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return
	}
	for _, key := range []string{"systemInstruction", "system_instruction"} {
		sys := gjson.GetBytes(body, key)
		if !sys.Exists() {
			continue
		}
		var parts []string
		for _, p := range sys.Get("parts").Array() {
			if t := p.Get("text").String(); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			out.SystemPrompt = strings.Join(parts, "\n\n")
			break
		}
	}
	if out.SystemPrompt == "" {
		if sys := gjson.GetBytes(body, "system"); sys.Exists() {
			out.SystemPrompt = extractTextFromContent(sys)
		}
	}

	contents := gjson.GetBytes(body, "contents")
	if contents.Exists() && contents.IsArray() {
		out.MessagesJSON = contents.Raw
		arr := contents.Array()
		for i := len(arr) - 1; i >= 0; i-- {
			role := strings.ToLower(arr[i].Get("role").String())
			if role == "user" || role == "" {
				var parts []string
				for _, p := range arr[i].Get("parts").Array() {
					if t := p.Get("text").String(); t != "" {
						parts = append(parts, t)
					}
				}
				if joined := strings.TrimSpace(strings.Join(parts, "\n")); joined != "" {
					out.UserPreview = previewText(joined, previewMaxRunes)
					break
				}
			}
		}
		return
	}
	if input := gjson.GetBytes(body, "input"); input.Exists() {
		if input.Type == gjson.String {
			text := input.String()
			out.UserPreview = previewText(text, previewMaxRunes)
			out.MessagesJSON = marshalCompact([]map[string]string{{"role": "user", "content": text}})
		} else {
			out.MessagesJSON = input.Raw
		}
	}
}

type sseEvent struct {
	Event string
	Data  []byte
}

func parseSSEEvents(body []byte) []sseEvent {
	var events []sseEvent
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), 16<<20)

	var currentEvent string
	var dataLines [][]byte

	flush := func() {
		if len(dataLines) == 0 && currentEvent == "" {
			return
		}
		if len(dataLines) > 0 {
			joined := bytes.Join(dataLines, []byte("\n"))
			if !bytes.Equal(bytes.TrimSpace(joined), []byte("[DONE]")) {
				events = append(events, sseEvent{Event: currentEvent, Data: joined})
			}
		}
		currentEvent = ""
		dataLines = dataLines[:0]
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(line[len("event:"):])
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data := line[len("data:"):]
			if strings.HasPrefix(data, " ") {
				data = data[1:]
			}
			dataLines = append(dataLines, []byte(data))
		}
	}
	flush()
	return events
}

// ExtractResponse extracts full unredacted assistant output, thinking, tool calls,
// model, error info, and token usage from JSON or SSE response payloads.
func ExtractResponse(protocol string, isSSE bool, body []byte) ExtractedResponse {
	var out ExtractedResponse
	if len(body) == 0 {
		return out
	}
	if !isSSE {
		trimmed := bytes.TrimSpace(body)
		if bytes.HasPrefix(trimmed, []byte("event:")) || bytes.HasPrefix(trimmed, []byte("data:")) {
			isSSE = true
		}
	}

	switch protocol {
	case ProtocolClaude:
		if isSSE {
			extractClaudeSSE(body, &out)
		} else {
			extractClaudeJSON(body, &out)
		}
	case ProtocolOpenAIChat:
		if isSSE {
			extractOpenAIChatSSE(body, &out)
		} else {
			extractOpenAIChatJSON(body, &out)
		}
	case ProtocolOpenAIResponses:
		if isSSE {
			collector := NewResponsesEventCollector(0, false)
			for _, ev := range parseSSEEvents(body) {
				collector.ObserveEvent(ev.Data)
			}
			out = collector.Result()
		} else {
			extractOpenAIResponsesJSON(body, &out)
		}
	case ProtocolGemini:
		if isSSE {
			extractGeminiSSE(body, &out)
		} else {
			extractGeminiJSON(body, &out)
		}
	}

	if out.AssistantPreview == "" && out.ResponseText != "" {
		out.AssistantPreview = previewText(out.ResponseText, previewMaxRunes)
	}
	return out
}

func extractClaudeJSON(body []byte, out *ExtractedResponse) {
	if !gjson.ValidBytes(body) {
		return
	}
	if errObj := gjson.GetBytes(body, "error"); errObj.Exists() && errObj.Type != gjson.Null {
		out.ErrorClass = errObj.Get("type").String()
		out.ErrorMessage = errObj.Get("message").String()
		if out.ErrorMessage == "" {
			out.ErrorMessage = errObj.Raw
		}
	}
	out.ServingModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	var texts, thinkings []string
	var toolCalls []map[string]any
	for _, block := range gjson.GetBytes(body, "content").Array() {
		switch block.Get("type").String() {
		case "text":
			texts = append(texts, block.Get("text").String())
		case "thinking":
			thinkings = append(thinkings, block.Get("thinking").String())
		case "tool_use":
			var input any
			if raw := block.Get("input").Raw; raw != "" {
				_ = json.Unmarshal([]byte(raw), &input)
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":    block.Get("id").String(),
				"name":  block.Get("name").String(),
				"input": input,
			})
		}
	}
	out.ResponseText = strings.Join(texts, "")
	out.ResponseThinking = strings.Join(thinkings, "")
	if len(toolCalls) > 0 {
		out.ResponseToolCallsJSON = marshalCompact(toolCalls)
	}
	if usage := gjson.GetBytes(body, "usage"); usage.Exists() && usage.IsObject() {
		inUncached := usage.Get("input_tokens").Int()
		cacheRead := usage.Get("cache_read_input_tokens").Int()
		cacheWrite := usage.Get("cache_creation_input_tokens").Int()
		outTokens := usage.Get("output_tokens").Int()
		out.InputTokens = inUncached + cacheRead + cacheWrite
		out.CacheReadTokens = cacheRead
		out.CacheWriteTokens = cacheWrite
		out.OutputTokens = outTokens
		out.HasUsage = true
		out.UsageQuality = "complete"
	}
}

type claudeToolBuffer struct {
	id        string
	name      string
	inputInit json.RawMessage
	args      strings.Builder
}

func extractClaudeSSE(body []byte, out *ExtractedResponse) {
	var textBuf, thinkBuf strings.Builder
	blocks := map[int64]string{}
	toolOrder := []int64{}
	toolBufs := map[int64]*claudeToolBuffer{}
	var inUncached, cacheRead, cacheWrite, outTokens int64
	hasUsage := false

	for _, ev := range parseSSEEvents(body) {
		if !gjson.ValidBytes(ev.Data) {
			continue
		}
		evType := gjson.GetBytes(ev.Data, "type").String()
		if evType == "" {
			evType = ev.Event
		}
		switch evType {
		case "message_start":
			if model := strings.TrimSpace(gjson.GetBytes(ev.Data, "message.model").String()); model != "" {
				out.ServingModel = model
			}
			if u := gjson.GetBytes(ev.Data, "message.usage"); u.Exists() {
				if u.Get("input_tokens").Exists() {
					inUncached = u.Get("input_tokens").Int()
				}
				if u.Get("cache_read_input_tokens").Exists() {
					cacheRead = u.Get("cache_read_input_tokens").Int()
				}
				if u.Get("cache_creation_input_tokens").Exists() {
					cacheWrite = u.Get("cache_creation_input_tokens").Int()
				}
				if u.Get("output_tokens").Exists() {
					outTokens = u.Get("output_tokens").Int()
				}
				hasUsage = true
			}
		case "content_block_start":
			idx := gjson.GetBytes(ev.Data, "index").Int()
			cb := gjson.GetBytes(ev.Data, "content_block")
			cbType := cb.Get("type").String()
			blocks[idx] = cbType
			switch cbType {
			case "text":
				if t := cb.Get("text").String(); t != "" {
					textBuf.WriteString(t)
				}
			case "thinking":
				if t := cb.Get("thinking").String(); t != "" {
					thinkBuf.WriteString(t)
				}
			case "tool_use":
				tb := &claudeToolBuffer{
					id:   cb.Get("id").String(),
					name: cb.Get("name").String(),
				}
				if raw := cb.Get("input").Raw; raw != "" && raw != "{}" {
					tb.inputInit = json.RawMessage(raw)
				}
				toolOrder = append(toolOrder, idx)
				toolBufs[idx] = tb
			}
		case "content_block_delta":
			idx := gjson.GetBytes(ev.Data, "index").Int()
			delta := gjson.GetBytes(ev.Data, "delta")
			switch delta.Get("type").String() {
			case "text_delta":
				textBuf.WriteString(delta.Get("text").String())
			case "thinking_delta":
				thinkBuf.WriteString(delta.Get("thinking").String())
			case "input_json_delta":
				if tb, ok := toolBufs[idx]; ok {
					tb.args.WriteString(delta.Get("partial_json").String())
				}
			}
		case "message_delta":
			if u := gjson.GetBytes(ev.Data, "usage"); u.Exists() {
				if u.Get("input_tokens").Exists() {
					inUncached = u.Get("input_tokens").Int()
				}
				if u.Get("cache_read_input_tokens").Exists() {
					cacheRead = u.Get("cache_read_input_tokens").Int()
				}
				if u.Get("cache_creation_input_tokens").Exists() {
					cacheWrite = u.Get("cache_creation_input_tokens").Int()
				}
				if u.Get("output_tokens").Exists() {
					outTokens = u.Get("output_tokens").Int()
				}
				hasUsage = true
			}
		case "error":
			errObj := gjson.GetBytes(ev.Data, "error")
			out.ErrorClass = errObj.Get("type").String()
			out.ErrorMessage = errObj.Get("message").String()
			if out.ErrorMessage == "" {
				out.ErrorMessage = errObj.Raw
			}
		}
		_ = blocks
	}

	out.ResponseText = textBuf.String()
	out.ResponseThinking = thinkBuf.String()
	if len(toolOrder) > 0 {
		toolCalls := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			tb := toolBufs[idx]
			rawArgs := strings.TrimSpace(tb.args.String())
			var input any
			switch {
			case rawArgs != "":
				if err := json.Unmarshal([]byte(rawArgs), &input); err != nil {
					input = rawArgs
				}
			case len(tb.inputInit) > 0:
				_ = json.Unmarshal(tb.inputInit, &input)
			default:
				input = map[string]any{}
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":    tb.id,
				"name":  tb.name,
				"input": input,
			})
		}
		out.ResponseToolCallsJSON = marshalCompact(toolCalls)
	}
	if hasUsage {
		out.InputTokens = inUncached + cacheRead + cacheWrite
		out.CacheReadTokens = cacheRead
		out.CacheWriteTokens = cacheWrite
		out.OutputTokens = outTokens
		out.HasUsage = true
		out.UsageQuality = "complete"
	}
}

func extractOpenAIChatJSON(body []byte, out *ExtractedResponse) {
	if !gjson.ValidBytes(body) {
		return
	}
	if errObj := gjson.GetBytes(body, "error"); errObj.Exists() && errObj.Type != gjson.Null {
		out.ErrorClass = errObj.Get("type").String()
		if out.ErrorClass == "" {
			out.ErrorClass = errObj.Get("code").String()
		}
		out.ErrorMessage = errObj.Get("message").String()
		if out.ErrorMessage == "" {
			out.ErrorMessage = errObj.Raw
		}
	}
	out.ServingModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if msg := gjson.GetBytes(body, "choices.0.message"); msg.Exists() {
		out.ResponseText = extractTextFromContent(msg.Get("content"))
		out.ResponseThinking = msg.Get("reasoning_content").String()
		if out.ResponseThinking == "" {
			out.ResponseThinking = msg.Get("reasoning").String()
		}
		if tc := msg.Get("tool_calls"); tc.Exists() && tc.IsArray() && len(tc.Array()) > 0 {
			out.ResponseToolCallsJSON = tc.Raw
		}
	} else if text := gjson.GetBytes(body, "choices.0.text"); text.Exists() {
		out.ResponseText = text.String()
	}
	if u := gjson.GetBytes(body, "usage"); u.Exists() && u.IsObject() {
		out.InputTokens = u.Get("prompt_tokens").Int()
		out.CacheReadTokens = u.Get("prompt_tokens_details.cached_tokens").Int()
		out.OutputTokens = u.Get("completion_tokens").Int()
		out.ReasoningTokens = u.Get("completion_tokens_details.reasoning_tokens").Int()
		out.HasUsage = true
		out.UsageQuality = "complete"
	}
}

type chatToolBuffer struct {
	id        string
	typ       string
	name      string
	arguments strings.Builder
}

func extractOpenAIChatSSE(body []byte, out *ExtractedResponse) {
	var textBuf, thinkBuf strings.Builder
	tools := map[int64]*chatToolBuffer{}

	for _, ev := range parseSSEEvents(body) {
		if !gjson.ValidBytes(ev.Data) {
			continue
		}
		if errObj := gjson.GetBytes(ev.Data, "error"); errObj.Exists() && errObj.Type != gjson.Null {
			out.ErrorClass = errObj.Get("type").String()
			out.ErrorMessage = errObj.Get("message").String()
			if out.ErrorMessage == "" {
				out.ErrorMessage = errObj.Raw
			}
		}
		if model := strings.TrimSpace(gjson.GetBytes(ev.Data, "model").String()); model != "" {
			out.ServingModel = model
		}
		delta := gjson.GetBytes(ev.Data, "choices.0.delta")
		if delta.Exists() {
			if c := delta.Get("content"); c.Exists() && c.Type == gjson.String {
				textBuf.WriteString(c.String())
			}
			if r := delta.Get("reasoning_content"); r.Exists() && r.Type == gjson.String {
				thinkBuf.WriteString(r.String())
			} else if r := delta.Get("reasoning"); r.Exists() && r.Type == gjson.String {
				thinkBuf.WriteString(r.String())
			}
			for _, tc := range delta.Get("tool_calls").Array() {
				idx := tc.Get("index").Int()
				tb, ok := tools[idx]
				if !ok {
					tb = &chatToolBuffer{typ: "function"}
					tools[idx] = tb
				}
				if id := tc.Get("id").String(); id != "" {
					tb.id = id
				}
				if typ := tc.Get("type").String(); typ != "" {
					tb.typ = typ
				}
				if name := tc.Get("function.name").String(); name != "" {
					tb.name += name
				}
				if args := tc.Get("function.arguments").String(); args != "" {
					tb.arguments.WriteString(args)
				}
			}
		} else if t := gjson.GetBytes(ev.Data, "choices.0.text"); t.Exists() {
			textBuf.WriteString(t.String())
		}
		if u := gjson.GetBytes(ev.Data, "usage"); u.Exists() && u.IsObject() {
			out.InputTokens = u.Get("prompt_tokens").Int()
			out.CacheReadTokens = u.Get("prompt_tokens_details.cached_tokens").Int()
			out.OutputTokens = u.Get("completion_tokens").Int()
			out.ReasoningTokens = u.Get("completion_tokens_details.reasoning_tokens").Int()
			out.HasUsage = true
			out.UsageQuality = "complete"
		}
	}

	out.ResponseText = textBuf.String()
	out.ResponseThinking = thinkBuf.String()
	if len(tools) > 0 {
		indices := make([]int64, 0, len(tools))
		for idx := range tools {
			indices = append(indices, idx)
		}
		sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
		toolCalls := make([]map[string]any, 0, len(indices))
		for _, idx := range indices {
			tb := tools[idx]
			toolCalls = append(toolCalls, map[string]any{
				"id":   tb.id,
				"type": tb.typ,
				"function": map[string]string{
					"name":      tb.name,
					"arguments": tb.arguments.String(),
				},
			})
		}
		out.ResponseToolCallsJSON = marshalCompact(toolCalls)
	}
}

func extractOpenAIResponsesJSON(body []byte, out *ExtractedResponse) {
	if !gjson.ValidBytes(body) {
		return
	}
	if errObj := gjson.GetBytes(body, "error"); errObj.Exists() && errObj.Type != gjson.Null {
		out.ErrorClass = errObj.Get("type").String()
		if out.ErrorClass == "" {
			out.ErrorClass = errObj.Get("code").String()
		}
		out.ErrorMessage = errObj.Get("message").String()
		if out.ErrorMessage == "" {
			out.ErrorMessage = errObj.Raw
		}
	}
	out.ServingModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if out.ServingModel == "" {
		out.ServingModel = strings.TrimSpace(gjson.GetBytes(body, "response.model").String())
	}

	output := gjson.GetBytes(body, "output")
	if !output.Exists() {
		output = gjson.GetBytes(body, "response.output")
	}
	if output.Exists() && output.IsArray() {
		text, thinking, toolCalls := extractResponsesOutputArray(output)
		out.ResponseText = text
		out.ResponseThinking = thinking
		if len(toolCalls) > 0 {
			out.ResponseToolCallsJSON = marshalCompact(toolCalls)
		}
	}

	usage := gjson.GetBytes(body, "usage")
	if !usage.Exists() {
		usage = gjson.GetBytes(body, "response.usage")
	}
	if usage.Exists() && usage.IsObject() {
		out.InputTokens = usage.Get("input_tokens").Int()
		out.CacheReadTokens = usage.Get("input_tokens_details.cached_tokens").Int()
		out.OutputTokens = usage.Get("output_tokens").Int()
		out.ReasoningTokens = usage.Get("output_tokens_details.reasoning_tokens").Int()
		out.HasUsage = true
		out.UsageQuality = "complete"
	}
}

func extractResponsesOutputArray(output gjson.Result) (string, string, []map[string]any) {
	var textParts, thinkParts []string
	var toolCalls []map[string]any
	for _, item := range output.Array() {
		switch item.Get("type").String() {
		case "message":
			for _, part := range item.Get("content").Array() {
				switch part.Get("type").String() {
				case "output_text", "text", "":
					if t := part.Get("text").String(); t != "" {
						textParts = append(textParts, t)
					}
				}
			}
		case "reasoning":
			for _, s := range item.Get("summary").Array() {
				if t := s.Get("text").String(); t != "" {
					thinkParts = append(thinkParts, t)
				}
			}
			for _, c := range item.Get("content").Array() {
				if t := c.Get("text").String(); t != "" {
					thinkParts = append(thinkParts, t)
				}
			}
		case "function_call":
			toolCalls = append(toolCalls, map[string]any{
				"id":        item.Get("id").String(),
				"call_id":   item.Get("call_id").String(),
				"type":      "function_call",
				"name":      item.Get("name").String(),
				"arguments": item.Get("arguments").String(),
			})
		case "custom_tool_call":
			toolCalls = append(toolCalls, map[string]any{
				"id":      item.Get("id").String(),
				"call_id": item.Get("call_id").String(),
				"type":    "custom_tool_call",
				"name":    item.Get("name").String(),
				"input":   item.Get("input").String(),
			})
		}
	}
	return strings.Join(textParts, ""), strings.Join(thinkParts, ""), toolCalls
}

type responsesToolBuffer struct {
	id        string
	callID    string
	typ       string
	name      string
	arguments strings.Builder
}

// ResponsesEventCollector incrementally reassembles OpenAI Responses / Codex WebSocket events.
type ResponsesEventCollector struct {
	servingModel     string
	textBuf          strings.Builder
	thinkBuf         strings.Builder
	sawTextDelta     bool
	sawThinkDelta    bool
	sawToolDelta     bool
	toolOrder        []int64
	toolsByIndex     map[int64]*responsesToolBuffer
	fallbackText     string
	fallbackThinking string
	fallbackTools    []map[string]any
	inputTokens      int64
	cacheReadTokens  int64
	outputTokens     int64
	reasoningTokens  int64
	hasUsage         bool
	errorClass       string
	errorMessage     string

	captureBody  bool
	maxBodyBytes int
	rawBuf       bytes.Buffer
	truncated    bool
}

// NewResponsesEventCollector constructs a collector for SSE or Codex WS event streams.
func NewResponsesEventCollector(maxBodyBytes int, captureBody bool) *ResponsesEventCollector {
	return &ResponsesEventCollector{
		toolsByIndex: make(map[int64]*responsesToolBuffer),
		captureBody:  captureBody,
		maxBodyBytes: maxBodyBytes,
	}
}

// ObserveEvent records one JSON event payload (SSE data frame or WebSocket message).
func (c *ResponsesEventCollector) ObserveEvent(payload []byte) {
	if c == nil || len(payload) == 0 {
		return
	}
	if c.captureBody && c.maxBodyBytes > 0 && !c.truncated {
		remaining := c.maxBodyBytes - c.rawBuf.Len()
		if remaining <= 0 {
			c.truncated = true
		} else if len(payload)+1 > remaining {
			chunk, _ := TruncateUTF8(payload, remaining)
			c.rawBuf.Write(chunk)
			c.truncated = true
		} else {
			c.rawBuf.Write(payload)
			c.rawBuf.WriteByte('\n')
		}
	}
	if !gjson.ValidBytes(payload) {
		return
	}
	evType := gjson.GetBytes(payload, "type").String()
	switch evType {
	case "response.created", "response.in_progress":
		if m := strings.TrimSpace(gjson.GetBytes(payload, "response.model").String()); m != "" {
			c.servingModel = m
		}
	case "response.output_text.delta":
		if d := gjson.GetBytes(payload, "delta").String(); d != "" {
			c.sawTextDelta = true
			c.textBuf.WriteString(d)
		}
	case "response.output_text.done":
		if !c.sawTextDelta {
			if t := gjson.GetBytes(payload, "text").String(); t != "" {
				c.fallbackText += t
			}
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if d := gjson.GetBytes(payload, "delta").String(); d != "" {
			c.sawThinkDelta = true
			c.thinkBuf.WriteString(d)
		}
	case "response.output_item.added":
		idx := gjson.GetBytes(payload, "output_index").Int()
		item := gjson.GetBytes(payload, "item")
		itemType := item.Get("type").String()
		if itemType == "function_call" || itemType == "custom_tool_call" {
			if _, exists := c.toolsByIndex[idx]; !exists {
				c.toolOrder = append(c.toolOrder, idx)
				c.toolsByIndex[idx] = &responsesToolBuffer{
					id:     item.Get("id").String(),
					callID: item.Get("call_id").String(),
					typ:    itemType,
					name:   item.Get("name").String(),
				}
			}
		}
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		idx := gjson.GetBytes(payload, "output_index").Int()
		tb, ok := c.toolsByIndex[idx]
		if !ok {
			typ := "function_call"
			if evType == "response.custom_tool_call_input.delta" {
				typ = "custom_tool_call"
			}
			tb = &responsesToolBuffer{typ: typ}
			c.toolOrder = append(c.toolOrder, idx)
			c.toolsByIndex[idx] = tb
		}
		if d := gjson.GetBytes(payload, "delta").String(); d != "" {
			c.sawToolDelta = true
			tb.arguments.WriteString(d)
		}
	case "response.output_item.done":
		item := gjson.GetBytes(payload, "item")
		idx := gjson.GetBytes(payload, "output_index").Int()
		itemType := item.Get("type").String()
		if itemType == "function_call" || itemType == "custom_tool_call" {
			tb, ok := c.toolsByIndex[idx]
			if !ok {
				tb = &responsesToolBuffer{typ: itemType}
				c.toolOrder = append(c.toolOrder, idx)
				c.toolsByIndex[idx] = tb
			}
			if id := item.Get("id").String(); id != "" {
				tb.id = id
			}
			if cid := item.Get("call_id").String(); cid != "" {
				tb.callID = cid
			}
			if name := item.Get("name").String(); name != "" {
				tb.name = name
			}
			if tb.arguments.Len() == 0 {
				if args := item.Get("arguments").String(); args != "" {
					tb.arguments.WriteString(args)
				} else if inp := item.Get("input").String(); inp != "" {
					tb.arguments.WriteString(inp)
				}
			}
		}
	case "response.completed", "response.incomplete":
		resp := gjson.GetBytes(payload, "response")
		if m := strings.TrimSpace(resp.Get("model").String()); m != "" {
			c.servingModel = m
		}
		if outArr := resp.Get("output"); outArr.Exists() && outArr.IsArray() {
			t, th, tc := extractResponsesOutputArray(outArr)
			if t != "" {
				c.fallbackText = t
			}
			if th != "" {
				c.fallbackThinking = th
			}
			if len(tc) > 0 {
				c.fallbackTools = tc
			}
		}
		if u := resp.Get("usage"); u.Exists() && u.IsObject() {
			c.inputTokens = u.Get("input_tokens").Int()
			c.cacheReadTokens = u.Get("input_tokens_details.cached_tokens").Int()
			c.outputTokens = u.Get("output_tokens").Int()
			c.reasoningTokens = u.Get("output_tokens_details.reasoning_tokens").Int()
			c.hasUsage = true
		}
	case "response.failed":
		errObj := gjson.GetBytes(payload, "response.error")
		if !errObj.Exists() {
			errObj = gjson.GetBytes(payload, "error")
		}
		c.errorClass = errObj.Get("type").String()
		if c.errorClass == "" {
			c.errorClass = errObj.Get("code").String()
		}
		c.errorMessage = errObj.Get("message").String()
		if c.errorMessage == "" {
			c.errorMessage = errObj.Raw
		}
	case "error":
		errObj := gjson.GetBytes(payload, "error")
		if !errObj.Exists() {
			errObj = gjson.ParseBytes(payload)
		}
		c.errorClass = errObj.Get("type").String()
		if c.errorClass == "" {
			c.errorClass = errObj.Get("code").String()
		}
		c.errorMessage = errObj.Get("message").String()
		if c.errorMessage == "" {
			c.errorMessage = errObj.Raw
		}
	}
}

// RawBody returns the captured raw event stream and whether it was truncated.
func (c *ResponsesEventCollector) RawBody() (string, bool) {
	if c == nil || !c.captureBody {
		return "", c != nil && c.truncated
	}
	return c.rawBuf.String(), c.truncated
}

// Result returns the reassembled ExtractedResponse.
func (c *ResponsesEventCollector) Result() ExtractedResponse {
	if c == nil {
		return ExtractedResponse{}
	}
	out := ExtractedResponse{
		ServingModel:    c.servingModel,
		InputTokens:     c.inputTokens,
		CacheReadTokens: c.cacheReadTokens,
		OutputTokens:    c.outputTokens,
		ReasoningTokens: c.reasoningTokens,
		HasUsage:        c.hasUsage,
		ErrorClass:      c.errorClass,
		ErrorMessage:    c.errorMessage,
	}
	if c.hasUsage {
		out.UsageQuality = "complete"
	}
	if c.sawTextDelta && c.textBuf.Len() > 0 {
		out.ResponseText = c.textBuf.String()
	} else if c.fallbackText != "" {
		out.ResponseText = c.fallbackText
	} else {
		out.ResponseText = c.textBuf.String()
	}
	if c.sawThinkDelta && c.thinkBuf.Len() > 0 {
		out.ResponseThinking = c.thinkBuf.String()
	} else if c.fallbackThinking != "" {
		out.ResponseThinking = c.fallbackThinking
	} else {
		out.ResponseThinking = c.thinkBuf.String()
	}
	if len(c.toolOrder) > 0 && (c.sawToolDelta || len(c.fallbackTools) == 0) {
		sort.Slice(c.toolOrder, func(i, j int) bool { return c.toolOrder[i] < c.toolOrder[j] })
		toolCalls := make([]map[string]any, 0, len(c.toolOrder))
		for _, idx := range c.toolOrder {
			tb := c.toolsByIndex[idx]
			entry := map[string]any{
				"id":      tb.id,
				"call_id": tb.callID,
				"type":    tb.typ,
				"name":    tb.name,
			}
			if tb.typ == "custom_tool_call" {
				entry["input"] = tb.arguments.String()
			} else {
				entry["arguments"] = tb.arguments.String()
			}
			toolCalls = append(toolCalls, entry)
		}
		out.ResponseToolCallsJSON = marshalCompact(toolCalls)
	} else if len(c.fallbackTools) > 0 {
		out.ResponseToolCallsJSON = marshalCompact(c.fallbackTools)
	}
	out.AssistantPreview = previewText(out.ResponseText, previewMaxRunes)
	return out
}

func extractGeminiChunk(data []byte, out *ExtractedResponse, textBuf, thinkBuf *strings.Builder, toolCalls *[]map[string]any) {
	if !gjson.ValidBytes(data) {
		return
	}
	if errObj := gjson.GetBytes(data, "error"); errObj.Exists() && errObj.Type != gjson.Null {
		out.ErrorClass = errObj.Get("status").String()
		if out.ErrorClass == "" {
			out.ErrorClass = errObj.Get("code").String()
		}
		out.ErrorMessage = errObj.Get("message").String()
		if out.ErrorMessage == "" {
			out.ErrorMessage = errObj.Raw
		}
	}
	if model := strings.TrimSpace(gjson.GetBytes(data, "modelVersion").String()); model != "" {
		out.ServingModel = model
	}
	for _, part := range gjson.GetBytes(data, "candidates.0.content.parts").Array() {
		if part.Get("thought").Bool() {
			thinkBuf.WriteString(part.Get("text").String())
			continue
		}
		if t := part.Get("text"); t.Exists() && t.Type == gjson.String {
			textBuf.WriteString(t.String())
		}
		if fc := part.Get("functionCall"); fc.Exists() && fc.IsObject() {
			var args any
			if raw := fc.Get("args").Raw; raw != "" {
				_ = json.Unmarshal([]byte(raw), &args)
			}
			*toolCalls = append(*toolCalls, map[string]any{
				"name": fc.Get("name").String(),
				"args": args,
			})
		}
	}
	if u := gjson.GetBytes(data, "usageMetadata"); u.Exists() && u.IsObject() {
		prompt := u.Get("promptTokenCount").Int()
		cached := u.Get("cachedContentTokenCount").Int()
		candidates := u.Get("candidatesTokenCount").Int()
		thoughts := u.Get("thoughtsTokenCount").Int()
		out.InputTokens = prompt
		out.CacheReadTokens = cached
		// Gemini separates thoughtsTokenCount from candidatesTokenCount.
		out.OutputTokens = candidates + thoughts
		out.ReasoningTokens = thoughts
		out.HasUsage = true
		out.UsageQuality = "complete"
	}
}

func extractGeminiJSON(body []byte, out *ExtractedResponse) {
	if !gjson.ValidBytes(body) {
		return
	}
	var textBuf, thinkBuf strings.Builder
	var toolCalls []map[string]any
	parsed := gjson.ParseBytes(body)
	if parsed.IsArray() {
		for _, item := range parsed.Array() {
			extractGeminiChunk([]byte(item.Raw), out, &textBuf, &thinkBuf, &toolCalls)
		}
	} else {
		extractGeminiChunk(body, out, &textBuf, &thinkBuf, &toolCalls)
	}
	out.ResponseText = textBuf.String()
	out.ResponseThinking = thinkBuf.String()
	if len(toolCalls) > 0 {
		out.ResponseToolCallsJSON = marshalCompact(toolCalls)
	}
}

func extractGeminiSSE(body []byte, out *ExtractedResponse) {
	var textBuf, thinkBuf strings.Builder
	var toolCalls []map[string]any
	for _, ev := range parseSSEEvents(body) {
		extractGeminiChunk(ev.Data, out, &textBuf, &thinkBuf, &toolCalls)
	}
	out.ResponseText = textBuf.String()
	out.ResponseThinking = thinkBuf.String()
	if len(toolCalls) > 0 {
		out.ResponseToolCallsJSON = marshalCompact(toolCalls)
	}
}

const (
	maxProjectNameRunes    = 80
	maxProjectPathBytes    = 4096
	projectScanMaxMessages = 8
)

// projectPathMarkers are line prefixes that announce a client's working
// directory, in priority order.
var projectPathMarkers = []string{
	"Primary working directory:",
	"Working directory:",
	"Command Working Directory:",
}

// ExtractProject returns the workspace/project name for a request. An explicit
// header value wins; otherwise the working-directory markers that coding agents
// put in the system prompt or first messages are used. It returns "" when unknown.
func ExtractProject(headerVal string, systemPrompt string, messagesJSON string, rawBody []byte) string {
	if v := strings.TrimSpace(headerVal); v != "" {
		if strings.ContainsAny(v, `/\`) || v == "~" {
			return NormalizeProjectName(v)
		}
		return capProjectName(strings.Trim(v, "\"'` "))
	}

	texts := appendMessageTexts([]string{systemPrompt}, gjson.Parse(messagesJSON))
	if name := projectFromTexts(texts); name != "" {
		return name
	}
	if len(rawBody) == 0 {
		return ""
	}
	// Envelopes the protocol extractors do not unwrap.
	fallback := make([]string, 0, 4)
	for _, key := range []string{"request.systemInstruction.parts", "request.system_instruction.parts"} {
		for _, part := range gjson.GetBytes(rawBody, key).Array() {
			fallback = append(fallback, part.Get("text").String())
		}
	}
	fallback = appendMessageTexts(fallback, gjson.GetBytes(rawBody, "request.contents"))
	return projectFromTexts(fallback)
}

// appendMessageTexts collects text written by the client in the first messages.
// Assistant turns and tool results are skipped because they quote arbitrary files
// that may mention unrelated directories.
func appendMessageTexts(texts []string, messages gjson.Result) []string {
	if !messages.IsArray() {
		return texts
	}
	count := 0
	messages.ForEach(func(_, msg gjson.Result) bool {
		count++
		switch strings.ToLower(msg.Get("role").String()) {
		case "", "user", "system", "developer":
			content := msg.Get("content")
			if !content.Exists() {
				content = msg.Get("parts")
			}
			if content.Type == gjson.String {
				texts = append(texts, content.String())
			} else if content.IsArray() {
				content.ForEach(func(_, block gjson.Result) bool {
					switch block.Get("type").String() {
					case "", "text", "input_text":
						texts = append(texts, block.Get("text").String())
					}
					return true
				})
			}
		}
		return count < projectScanMaxMessages
	})
	return texts
}

// projectFromTexts applies the markers in priority order across all texts.
func projectFromTexts(texts []string) string {
	for _, marker := range projectPathMarkers {
		for _, text := range texts {
			if name := projectAfterLineMarker(text, marker); name != "" {
				return name
			}
		}
	}
	for _, text := range texts {
		if name := projectFromActiveWorkspaces(text); name != "" {
			return name
		}
	}
	for _, text := range texts {
		if name := projectFromCwdTag(text); name != "" {
			return name
		}
	}
	for _, text := range texts {
		if name := projectAfterLineMarker(text, "Workspace:"); name != "" {
			return name
		}
	}
	return ""
}

// projectAfterLineMarker finds marker at the start of a line (optionally after a
// list bullet) and normalizes the absolute path that follows it.
func projectAfterLineMarker(text, marker string) string {
	for offset := 0; ; {
		idx := strings.Index(text[offset:], marker)
		if idx < 0 {
			return ""
		}
		start := offset + idx
		offset = start + len(marker)
		lineStart := strings.LastIndexByte(text[:start], '\n') + 1
		switch strings.TrimSpace(text[lineStart:start]) {
		case "", "-", "*":
		default:
			continue
		}
		rest := text[offset:]
		if end := strings.IndexByte(rest, '\n'); end >= 0 {
			rest = rest[:end]
		}
		if name := projectFromPathValue(rest); name != "" {
			return name
		}
	}
}

// projectFromActiveWorkspaces reads the first list entry under "Active Workspaces:".
func projectFromActiveWorkspaces(text string) string {
	const marker = "Active Workspaces:"
	idx := strings.Index(text, marker)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimLeft(text[idx+len(marker):], " \t\r\n")
	if !strings.HasPrefix(rest, "- ") && !strings.HasPrefix(rest, "* ") {
		return ""
	}
	rest = rest[2:]
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		rest = rest[:end]
	}
	// Entries may carry a "-> corpus" suffix.
	rest, _, _ = strings.Cut(rest, " -> ")
	return projectFromPathValue(rest)
}

// projectFromCwdTag reads <cwd>path</cwd> from a Codex environment context.
func projectFromCwdTag(text string) string {
	_, rest, ok := strings.Cut(text, "<cwd>")
	if !ok {
		return ""
	}
	value, _, ok := strings.Cut(rest, "</cwd>")
	if !ok || strings.ContainsRune(value, '\n') {
		return ""
	}
	return projectFromPathValue(value)
}

// projectFromPathValue normalizes value only when it is an absolute path, so
// prose after a marker is not mistaken for a project.
func projectFromPathValue(value string) string {
	value = strings.TrimLeft(strings.TrimSpace(value), "\"'`")
	if len(value) > maxProjectPathBytes {
		return ""
	}
	isDrive := len(value) > 2 && value[1] == ':' && (value[2] == '\\' || value[2] == '/')
	if !strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "~") && !isDrive {
		return ""
	}
	return NormalizeProjectName(value)
}

// NormalizeProjectName reduces a filesystem path to a project name. Worktree and
// common source-root layouts resolve to the repository directory; generic roots
// and bare home directories yield "".
func NormalizeProjectName(raw string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	clean = strings.TrimLeft(clean, "\"'`")
	clean = trimPathTail(clean)
	if clean == "" {
		return ""
	}
	segments := make([]string, 0, 8)
	for _, segment := range strings.Split(path.Clean(clean), "/") {
		if segment != "" {
			segments = append(segments, segment)
		}
	}
	if len(segments) == 0 {
		return ""
	}
	// <...>/worktrees/<project>/<branch>. Claude Code instead nests worktrees in
	// the repository itself: <project>/.claude/worktrees/<name>.
	for i := len(segments) - 2; i >= 0; i-- {
		if segments[i] != "worktrees" {
			continue
		}
		if i >= 2 && segments[i-1] == ".claude" {
			return capProjectName(segments[i-2])
		}
		return capProjectName(segments[i+1])
	}
	for i := 0; i < len(segments)-1; i++ {
		switch segments[i] {
		case "Projects", "projects", "repos", "code":
			return capProjectName(segments[i+1])
		}
	}
	base := segments[len(segments)-1]
	switch base {
	case ".", "..", "~", "tmp", "Users", "home", "root":
		return ""
	}
	if strings.HasSuffix(base, ":") {
		return ""
	}
	if n := len(segments); n >= 2 && (segments[n-2] == "Users" || segments[n-2] == "home") {
		return ""
	}
	return capProjectName(base)
}

// trimPathTail strips trailing quotes, separators and punctuation. A closing
// bracket is kept when its opener is present, as in "app (copy)".
func trimPathTail(value string) string {
	for value != "" {
		last := value[len(value)-1]
		switch {
		case strings.IndexByte("\"'` \t\r\n/,;:!?>.", last) >= 0:
		case last == ')' && !strings.Contains(value, "("):
		case last == ']' && !strings.Contains(value, "["):
		case last == '}' && !strings.Contains(value, "{"):
		default:
			return value
		}
		value = value[:len(value)-1]
	}
	return value
}

func capProjectName(name string) string {
	count := 0
	for i := range name {
		if count == maxProjectNameRunes {
			return name[:i]
		}
		count++
	}
	return name
}
