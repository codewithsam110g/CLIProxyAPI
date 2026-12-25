package executor

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeIssue7000ForcedToolChoiceDowngradePreservesThinking(t *testing.T) {
	for _, method := range []string{"Execute", "ExecuteStream", "CountTokens"} {
		for _, model := range []string{"claude-opus-5-6", "anthropic/claude-opus-5-6", "anthropic/claude-sonnet-5-6"} {
			for _, choice := range []string{
				`{"type":"any","disable_parallel_tool_use":true}`,
				`{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`,
			} {
				choiceType := gjson.Get(choice, "type").String()
				t.Run(method+"/"+model+"_"+choiceType, func(t *testing.T) {
					raw := []byte(`{
						"model":"client-alias",
						"max_tokens":4096,
						"thinking":{"type":"adaptive"},
						"output_config":{"effort":"high"},
						"tools":[{"name":"lookup","description":"lookup tool","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
						"messages":[
							{"role":"user","content":"find docs"},
							{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"` + preservedThinkingTestSignature + `"},{"type":"text","text":"working"}]},
							{"role":"user","content":"continue"}
						]
					}`)
					raw, _ = sjson.SetRawBytes(raw, "tool_choice", []byte(choice))
					req := cliproxyexecutor.Request{Model: model, Payload: raw}
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: method == "ExecuteStream"}

					body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, opts, method)
					if got := gjson.GetBytes(body, "model").String(); got != model {
						t.Fatalf("%s model = %q, want %q; body=%s", method, got, model, body)
					}
					if got := gjson.GetBytes(body, "tool_choice.type").String(); got != "auto" {
						t.Fatalf("%s tool_choice.type = %q, want auto; body=%s", method, got, body)
					}
					if gjson.GetBytes(body, "tool_choice.name").Exists() {
						t.Fatalf("%s tool_choice.name unexpectedly preserved; body=%s", method, body)
					}
					if !gjson.GetBytes(body, "tool_choice.disable_parallel_tool_use").Bool() {
						t.Fatalf("%s disable_parallel_tool_use unexpectedly dropped; body=%s", method, body)
					}
					if got := gjson.GetBytes(body, "thinking.type").String(); got != "adaptive" {
						t.Fatalf("%s thinking.type = %q, want adaptive; body=%s", method, got, body)
					}
					if got := gjson.GetBytes(body, "output_config.effort").String(); got != "high" {
						t.Fatalf("%s output_config.effort = %q, want high; body=%s", method, got, body)
					}
					if got := gjson.GetBytes(body, "thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
						t.Fatalf("%s prefix_mismatch_behavior = %q, want drop_block; body=%s", method, got, body)
					}
					if !strings.Contains(string(body), preservedThinkingTestSignature) {
						t.Fatalf("%s signed thinking block was lost; body=%s", method, body)
					}
				})
			}
		}
	}

	// Ensure payload override stays final after tool_choice normalization.
	t.Run("payload override stays final", func(t *testing.T) {
		const model = "anthropic/claude-sonnet-5-6"
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: model, Protocol: "claude"}},
					Params: map[string]any{"tool_choice": map[string]any{"type": "tool", "name": "lookup"}},
				}},
			},
		}
		raw := []byte(`{"model":"anthropic/claude-sonnet-5-6","max_tokens":128,"tool_choice":{"type":"any"},"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
		req := cliproxyexecutor.Request{Model: model, Payload: raw}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
		for _, method := range []string{"Execute", "ExecuteStream", "CountTokens"} {
			body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(cfg), directClaudeAPIKeyAuth(), req, opts, method)
			if got := gjson.GetBytes(body, "tool_choice.type").String(); got != "tool" || gjson.GetBytes(body, "tool_choice.name").String() != "lookup" {
				t.Fatalf("%s payload override was lost: %s", method, gjson.GetBytes(body, "tool_choice").Raw)
			}
		}
	})

	// Ensure NormalizeClaudeToolChoice on non-5.5/5.6 models preserves forced tool_choice.
	unmodified := helps.NormalizeClaudeToolChoice("claude-opus-4-5", []byte(`{"model":"claude-opus-4-5","tool_choice":{"type":"any"}}`))
	if got := gjson.GetBytes(unmodified, "tool_choice.type").String(); got != "any" {
		t.Fatalf("claude-opus-4-5 tool_choice.type = %q, want any", got)
	}
}
