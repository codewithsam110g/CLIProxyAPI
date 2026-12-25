package helps

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestNormalizeClaudeToolChoice(t *testing.T) {
	const forcedAny = `{"type":"any","disable_parallel_tool_use":true}`
	const forcedTool = `{"type":"tool","name":"lookup_weather","disable_parallel_tool_use":true}`
	const autoChoice = `{"type":"auto","disable_parallel_tool_use":true}`

	tests := []struct {
		name      string
		model     string
		choice    string
		wantType  string
		wantName  string
		wantNoPar bool
	}{
		{name: "opus 5.5 any", model: "claude-opus-5-5", choice: forcedAny, wantType: "auto"},
		{name: "opus 5.5 tool", model: "claude-opus-5-5", choice: forcedTool, wantType: "auto"},
		{name: "sonnet 5.5 bracket any", model: "claude-sonnet-5-5[1m]", choice: forcedAny, wantType: "auto"},
		{name: "opus 5.5 high date bracket suffix", model: "claude-opus-5-5-high-20260901[1m](high)", choice: forcedTool, wantType: "auto"},
		{name: "sonnet 5.5 reasoning", model: "claude-sonnet-5-5-reasoning", choice: forcedAny, wantType: "auto"},
		{name: "opus 5.6 tool", model: "claude-opus-5-6", choice: forcedTool, wantType: "auto"},
		{name: "sonnet 5.6 any", model: "claude-sonnet-5-6", choice: forcedAny, wantType: "auto"},
		{name: "prefixed dated 5.6", model: "anthropic/claude-sonnet-5-6-20261221[1m]", choice: forcedTool, wantType: "auto"},
		{name: "prefixed opus 5.6 suffix", model: "anthropic/claude-opus-5-6-high-20261221[1m](high)", choice: forcedAny, wantType: "auto"},
		{name: "payload model fallback", model: "", choice: forcedTool, wantType: "auto"},
		{name: "near match opus 5.60", model: "anthropic/claude-opus-5-60", choice: forcedTool, wantType: "tool", wantName: "lookup_weather"},
		{name: "near match custom variant", model: "anthropic/claude-sonnet-5-6-custom", choice: forcedTool, wantType: "tool", wantName: "lookup_weather"},
		{name: "old opus 5", model: "claude-opus-5", choice: forcedAny, wantType: "any"},
		{name: "old sonnet 4.6", model: "claude-sonnet-4-6", choice: forcedTool, wantType: "tool", wantName: "lookup_weather"},
		{name: "haiku 5.5", model: "claude-haiku-5-5", choice: forcedAny, wantType: "any"},
		{name: "auto untouched", model: "claude-opus-5-6", choice: autoChoice, wantType: "auto"},
		{name: "none untouched", model: "claude-sonnet-5-6", choice: `{"type":"none"}`, wantType: "none", wantNoPar: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payloadModel := tc.model
			if payloadModel == "" {
				payloadModel = "claude-opus-5-6"
			}
			body := []byte(`{"model":"` + payloadModel + `","tool_choice":` + tc.choice + `}`)
			out := NormalizeClaudeToolChoice(tc.model, body)
			if got := gjson.GetBytes(out, "tool_choice.type").String(); got != tc.wantType {
				t.Fatalf("tool_choice.type = %q, want %q; body=%s", got, tc.wantType, out)
			}
			if got := gjson.GetBytes(out, "tool_choice.name").String(); got != tc.wantName {
				t.Fatalf("tool_choice.name = %q, want %q; body=%s", got, tc.wantName, out)
			}
			if got := gjson.GetBytes(out, "tool_choice.disable_parallel_tool_use").Bool(); got == tc.wantNoPar {
				t.Fatalf("disable_parallel_tool_use = %t, want %t; body=%s", got, !tc.wantNoPar, out)
			}
		})
	}

	t.Run("empty body and missing tool_choice", func(t *testing.T) {
		if got := NormalizeClaudeToolChoice("claude-opus-5-6", nil); got != nil {
			t.Fatalf("got %q, want nil", got)
		}
		raw := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}]}`)
		if got := NormalizeClaudeToolChoice("claude-opus-5-6", raw); string(got) != string(raw) {
			t.Fatalf("got %s, want unchanged %s", got, raw)
		}
	})
}
