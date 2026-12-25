package executor

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/tidwall/gjson"
)

func TestNormalizeClaudeToolChoiceFor55And56Models(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		toolChoice   string
		wantType     string
		wantName     string
		wantParallel bool
	}{
		{
			name:         "opus 5.6 downgrades specific tool to auto and drops name",
			model:        "claude-opus-5-6",
			toolChoice:   `{"type":"tool","name":"lookup","disable_parallel_tool_use":true}`,
			wantType:     "auto",
			wantName:     "",
			wantParallel: true,
		},
		{
			name:       "sonnet 5.6 dated variant downgrades any to auto",
			model:      "anthropic/claude-sonnet-5-6-20260929[1m]",
			toolChoice: `{"type":"any"}`,
			wantType:   "auto",
		},
		{
			name:       "opus 5.5 high suffix downgrades tool to auto",
			model:      "claude-opus-5-5-high(high)",
			toolChoice: `{"type":"tool","name":"bash"}`,
			wantType:   "auto",
		},
		{
			name:       "sonnet 5.5 reasoning suffix downgrades any to auto",
			model:      "claude-sonnet-5-5-reasoning",
			toolChoice: `{"type":"any"}`,
			wantType:   "auto",
		},
		{
			name:       "opus 5 keeps forced tool choice",
			model:      "claude-opus-5",
			toolChoice: `{"type":"tool","name":"lookup"}`,
			wantType:   "tool",
			wantName:   "lookup",
		},
		{
			name:       "haiku 5.5 keeps forced any",
			model:      "claude-haiku-5-5",
			toolChoice: `{"type":"any"}`,
			wantType:   "any",
		},
		{
			name:       "auto remains auto on opus 5.6",
			model:      "claude-opus-5-6",
			toolChoice: `{"type":"auto"}`,
			wantType:   "auto",
		},
		{
			name:       "none remains none on sonnet 5.6",
			model:      "claude-sonnet-5-6",
			toolChoice: `{"type":"none"}`,
			wantType:   "none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}],"tool_choice":` + tc.toolChoice + `}`)
			out := helps.NormalizeClaudeToolChoice(tc.model, payload)
			if got := gjson.GetBytes(out, "tool_choice.type").String(); got != tc.wantType {
				t.Fatalf("tool_choice.type = %q, want %q; body=%s", got, tc.wantType, out)
			}
			if got := gjson.GetBytes(out, "tool_choice.name").String(); got != tc.wantName {
				t.Fatalf("tool_choice.name = %q, want %q; body=%s", got, tc.wantName, out)
			}
			if tc.wantParallel && !gjson.GetBytes(out, "tool_choice.disable_parallel_tool_use").Bool() {
				t.Fatalf("disable_parallel_tool_use was dropped: %s", out)
			}
		})
	}
}

func TestClaude56ModelLookupAndPreservedBinding(t *testing.T) {
	info := modelconfig.ResolveModelInfo("anthropic/claude-opus-5-6", "claude", nil)
	if info == nil || info.Thinking == nil || info.Thinking.ZeroAllowed || !info.Thinking.DynamicAllowed {
		t.Fatalf("ResolveModelInfo(anthropic/claude-opus-5-6) = %+v, want Thinking with ZeroAllowed=false, DynamicAllowed=true", info)
	}

	body := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig-1"}]}]}`)
	out := helps.NormalizeClaudeToolChoice("claude-opus-5-6", body)
	out = applyClaudePreservedThinkingBinding(out)
	if got := gjson.GetBytes(out, "thinking.type").String(); got != "adaptive" {
		t.Fatalf("thinking.type = %q, want adaptive; body=%s", got, out)
	}
	if got := gjson.GetBytes(out, "thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
		t.Fatalf("prefix_mismatch_behavior = %q, want drop_block; body=%s", got, out)
	}
}
