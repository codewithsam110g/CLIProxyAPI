package executor

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// Claude Opus 5.6 and Sonnet 5.6 follow the 5.5 family: thinking stays on,
// replayed thinking blocks are bound to the conversation, and per-message
// effort and progress-update display are supported. This is derived from
// Anthropic's model documentation, not from a Claude Code capture.
var claude56Models = []string{
	"claude-opus-5-6", "claude-opus-5-6[1m]", "claude-opus-5-6-20261201",
	"claude-sonnet-5-6", "claude-sonnet-5-6[1m]", "claude-sonnet-5-6-20261201",
}

func TestClaude56ModelsAreNotSonnet5(t *testing.T) {
	for _, model := range claude56Models {
		if isClaudeSonnet5Model(model) {
			t.Errorf("%s matched the Sonnet 5 rules", model)
		}
	}
	for _, model := range []string{"claude-sonnet-5", "claude-sonnet-5[1m]", "claude-sonnet-5-20260801"} {
		if !isClaudeSonnet5Model(model) {
			t.Errorf("%s no longer matches Sonnet 5", model)
		}
	}
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-opus-5-60", "claude-sonnet-5-61"} {
		if isClaudeOpus56Model(model) || isClaudeSonnet56Model(model) {
			t.Errorf("%s matched a 5.6 model", model)
		}
	}
}

func TestClaude56ModelsFollowThe55FamilyRules(t *testing.T) {
	for _, model := range claude56Models {
		if !isClaudePreservedThinkingModel(model) || !claudeModelHasPerTurnEffort(model) || !claudeModelUsesProgressDisplay(model) {
			t.Errorf("%s: preserved=%v perTurnEffort=%v progressDisplay=%v", model,
				isClaudePreservedThinkingModel(model), claudeModelHasPerTurnEffort(model), claudeModelUsesProgressDisplay(model))
		}
		if claudeThinkingTypeAcceptsBlockBinding(model, "enabled") || !claudeThinkingTypeAcceptsBlockBinding(model, "adaptive") {
			t.Errorf("%s: block binding must be adaptive-only", model)
		}
	}
	// The beta list matches what Claude Code 2.1.321 sends for Opus and Sonnet 5.5.
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		body := claudeCode2321MainBody(model, "updates")
		requested := claudeRequestedBetas(claudeCode2321MainBetas, nil)
		if got := claudeCodeCLIBetas(body, requested, true); got != claudeCode2321MainBetas {
			t.Errorf("%s betas:\n got: %s\nwant: %s", model, got, claudeCode2321MainBetas)
		}
	}
}

// A translated client that replays signed thinking under a reshaped history
// must not get a 400: the binding defaults to dropping mismatched blocks.
func TestClaude56ReplayedThinkingDropsOnPrefixMismatch(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		body := []byte(`{"model":"` + model + `","max_tokens":1024,"messages":[` +
			`{"role":"user","content":"hi"},` +
			`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"hello"}]},` +
			`{"role":"user","content":"again"}]}`)
		out := applyClaudePreservedThinkingBinding(body)
		if got := gjson.GetBytes(out, "thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
			t.Fatalf("%s: prefix_mismatch_behavior = %q\n%s", model, got, out)
		}
		if got := gjson.GetBytes(out, "thinking.type").String(); got != "adaptive" {
			t.Fatalf("%s: thinking.type = %q", model, got)
		}
		if betas := claudeCodeCLIBetas(out, nil, true); !strings.Contains(betas, claudeThinkingBindingBeta) {
			t.Fatalf("%s: binding beta missing: %s", model, betas)
		}
	}
}
