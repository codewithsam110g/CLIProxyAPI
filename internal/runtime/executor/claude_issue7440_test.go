package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudeExecutor_DefaultNoFallbackPreservesCallerFallbackAndRefusalTransparency_Issue7440(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-opus-5-6", "claude-fable-5-1"} {
		t.Run("default_omits_fallbacks/"+model, func(t *testing.T) {
			var seenBody []byte
			var seenHeaders http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenBody, _ = io.ReadAll(r.Body)
				seenHeaders = r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{ID: "default-no-fallback-" + model, Metadata: claudeOAuthTestMetadata(), Attributes: map[string]string{
				"api_key": "sk-ant-oat-issue7440", "base_url": server.URL,
			}}
			payload := []byte(`{"model":"` + model + `","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"test"}]}`)
			_, err := NewClaudeExecutor(&config.Config{}).Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model: model, Payload: payload,
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if gjson.GetBytes(seenBody, "fallbacks").Exists() {
				t.Fatalf("%s unexpectedly injected fallbacks: %s", model, gjson.GetBytes(seenBody, "fallbacks").Raw)
			}
			if betas := seenHeaders.Get("Anthropic-Beta"); strings.Contains(betas, claudeServerSideFallbackBeta) || strings.Contains(betas, claudeFallbackCreditBeta) {
				t.Fatalf("%s unexpectedly set fallback betas: %s", model, betas)
			}
		})
	}

	t.Run("caller_fallback_preserved_and_chat_refusal_transparent", func(t *testing.T) {
		var seenBodies [][]byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			seenBodies = append(seenBodies, bytes.Clone(body))
			if gjson.GetBytes(body, "stream").Bool() {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(strings.Join([]string{
					`event: message_start`,
					`data: {"type":"message_start","message":{"id":"msg_refusal","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":0}}}`,
					``,
					`event: content_block_start`,
					`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					``,
					`event: content_block_delta`,
					`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I cannot do that."}}`,
					``,
					`event: content_block_stop`,
					`data: {"type":"content_block_stop","index":0}`,
					``,
					`event: message_delta`,
					`data: {"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":5}}`,
					``,
					`event: message_stop`,
					`data: {"type":"message_stop"}`,
					``,
				}, "\n")))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_refusal","type":"message","model":"claude-opus-5-6","role":"assistant","stop_reason":"refusal","content":[{"type":"text","text":"I cannot do that."}],"usage":{"input_tokens":5,"output_tokens":5}}`))
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{ID: "caller-fallback-refusal", Metadata: claudeOAuthTestMetadata(), Attributes: map[string]string{
			"api_key": "sk-ant-oat-issue7440-caller", "base_url": server.URL,
		}}
		exec := NewClaudeExecutor(&config.Config{})

		// Explicit caller fallback stays intact.
		_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-6",
			Payload: []byte(`{"model":"claude-opus-5-6","fallbacks":[{"model":"claude-sonnet-5"}],"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
		if err != nil {
			t.Fatalf("caller fallback Execute() error = %v", err)
		}
		if got := gjson.GetBytes(seenBodies[0], "fallbacks.0.model").String(); got != "claude-sonnet-5" {
			t.Fatalf("caller fallbacks.0.model = %q, want claude-sonnet-5", got)
		}

		// Translated OpenAI Chat request with refusal returns content_filter cleanly (fork contract)
		// and does not inject fallbacks upstream.
		resp, errChat := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-6",
			Payload: []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if errChat != nil {
			t.Fatalf("Chat refusal Execute() error = %v", errChat)
		}
		if gjson.GetBytes(seenBodies[1], "fallbacks").Exists() {
			t.Fatalf("Chat request unexpectedly injected fallbacks: %s", seenBodies[1])
		}
		if got := gjson.GetBytes(resp.Payload, "choices.0.finish_reason").String(); got != "content_filter" {
			t.Fatalf("finish_reason = %q, want content_filter; payload=%s", got, resp.Payload)
		}
	})
}

func TestClaudeExecutor_ServerSideFallbackOptInAndServedModelSurfacing_Issue7440(t *testing.T) {
	var seenBody []byte
	var seenHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody, _ = io.ReadAll(r.Body)
		seenHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_sub","type":"message","role":"assistant","model":"claude-opus-4-8","usage":{"input_tokens":10,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"fallback answer"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3,"iterations":[{"type":"message","model":"claude-opus-5-6","output_tokens":0},{"type":"fallback_message","model":"claude-opus-4-8","output_tokens":3}]}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")))
	}))
	defer server.Close()

	cfg := &config.Config{Claude: config.ClaudeConfig{ServerSideFallback: true}}
	auth := &cliproxyauth.Auth{ID: "optin-opus56", Metadata: claudeOAuthTestMetadata(), Attributes: map[string]string{
		"api_key": "sk-ant-oat-issue7440-optin", "base_url": server.URL,
	}}

	res, err := NewClaudeExecutor(cfg).ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-6",
		Payload: []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var models []string
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		if len(chunk.Payload) > 0 {
			for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
				line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
				if m := gjson.GetBytes(line, "model").String(); m != "" {
					models = append(models, m)
				}
			}
		}
	}
	if got := gjson.GetBytes(seenBody, "fallbacks.0.model").String(); got != "claude-opus-4-8" {
		t.Fatalf("opt-in opus-5-6 fallbacks.0.model = %q, want claude-opus-4-8", got)
	}
	if betas := seenHeaders.Get("Anthropic-Beta"); !strings.Contains(betas, claudeServerSideFallbackBeta) || !strings.Contains(betas, claudeFallbackCreditBeta) {
		t.Fatalf("opt-in Anthropic-Beta = %q, want %s and %s", betas, claudeServerSideFallbackBeta, claudeFallbackCreditBeta)
	}
	if len(models) == 0 {
		t.Fatal("expected translated stream chunks with model field")
	}
	for i, m := range models {
		if m != "claude-opus-4-8" {
			t.Fatalf("stream model[%d] = %q, want served claude-opus-4-8", i, m)
		}
	}

	// Payload filter remains final even when server-side-fallback is enabled.
	filteredCfg, errParseFilter := config.ParseConfigBytes([]byte("config-version: 8\nupstream:\n  claude:\n    server-side-fallback: true\nrequests:\n  payload:\n    filter:\n      - models:\n          - name: \"claude-opus-5-6\"\n            protocol: \"claude\"\n        params:\n          - \"fallbacks\"\n"))
	if errParseFilter != nil {
		t.Fatalf("ParseConfigBytes(filtered) error = %v", errParseFilter)
	}
	if _, errExec := NewClaudeExecutor(filteredCfg).Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-6",
		Payload: []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}); errExec != nil {
		t.Fatalf("Execute(filtered) error = %v", errExec)
	}
	if gjson.GetBytes(seenBody, "fallbacks").Exists() {
		t.Fatalf("payload.filter failed to remove fallbacks: %s", gjson.GetBytes(seenBody, "fallbacks").Raw)
	}
}

func TestClaudeExecutor_OpenAIResponsesSurfacesServingModelAndFallbackWhenOptedIn_Issue7440(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			"event: message_start\n"+
				`data: {"type":"message_start","message":{"id":"msg_resp_e2e_7440","type":"message","role":"assistant","model":"claude-opus-4-8","content":[],"stop_reason":null,"usage":{"input_tokens":6,"output_tokens":0}}}`+"\n\n"+
				"event: content_block_start\n"+
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"fallback via responses"}}`+"\n\n"+
				"event: content_block_stop\n"+
				`data: {"type":"content_block_stop","index":0}`+"\n\n"+
				"event: message_delta\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4,"iterations":[{"type":"message","model":"claude-opus-5-5","output_tokens":0},{"type":"fallback_message","model":"claude-opus-4-8","output_tokens":4}]}}`+"\n\n"+
				"event: message_stop\n"+
				`data: {"type":"message_stop"}`+"\n\n",
		)
	}))
	defer server.Close()

	auth := &cliproxyauth.Auth{
		ID:       "oauth-responses-fb-7440",
		Metadata: claudeOAuthTestMetadata(),
		Attributes: map[string]string{
			"api_key":    "sk-ant-oat-responses-fb-7440",
			"base_url":   server.URL,
			"cloak_mode": "always",
		},
	}
	cfg := &config.Config{Claude: config.ClaudeConfig{ServerSideFallback: true}}
	exec := NewClaudeExecutor(cfg)
	req := cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: []byte(`{"model":"claude-opus-5-5","input":[{"role":"user","content":"hello"}]}`),
	}

	nonStreamResp, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
	if errExec != nil {
		t.Fatalf("Execute(OpenAIResponses) error = %v", errExec)
	}
	if got := gjson.GetBytes(nonStreamResp.Payload, "model").String(); got != "claude-opus-4-8" {
		t.Fatalf("Execute(OpenAIResponses) model = %q, want claude-opus-4-8; payload=%s", got, string(nonStreamResp.Payload))
	}
	if fb := gjson.GetBytes(nonStreamResp.Payload, "fallback"); !fb.Exists() || fb.Get("from.model").String() != "claude-opus-5-5" || fb.Get("to.model").String() != "claude-opus-4-8" {
		t.Fatalf("Execute(OpenAIResponses) fallback = %s, want from=5-5 to=4-8", fb.Raw)
	}

	streamResp, errStream := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream(OpenAIResponses) error = %v", errStream)
	}
	var completedModel string
	var sawCompletedFallback bool
	for chunk := range streamResp.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		for _, line := range strings.Split(string(chunk.Payload), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			ev := gjson.Parse(strings.TrimSpace(strings.TrimPrefix(line, "data: ")))
			if ev.Get("type").String() == "response.completed" {
				completedModel = ev.Get("response.model").String()
				sawCompletedFallback = ev.Get("response.fallback.to.model").String() == "claude-opus-4-8"
			}
		}
	}
	if completedModel != "claude-opus-4-8" || !sawCompletedFallback {
		t.Fatalf("ExecuteStream(OpenAIResponses) completedModel=%q sawCompletedFallback=%v, want claude-opus-4-8 and true", completedModel, sawCompletedFallback)
	}
}
