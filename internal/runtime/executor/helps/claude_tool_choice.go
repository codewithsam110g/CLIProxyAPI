package helps

import (
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var claudeForcedToolChoiceDowngradePattern = regexp.MustCompile(
	`^claude-(opus|sonnet)-5[.-](5|6)(?:-(high|reasoning))?(?:-[0-9]{8})?(?:\[[^\[\]]+\])?$`,
)

// NormalizeClaudeToolChoice downgrades forced tool_choice ("any" or "tool")
// to "auto" on Opus/Sonnet 5.5 and 5.6 models before ApplyRequestThinking runs,
// since thinking cannot be combined with forced tool choice on those models.
func NormalizeClaudeToolChoice(model string, body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	if strings.TrimSpace(model) == "" {
		model = gjson.GetBytes(body, "model").String()
	}
	normalized := stripModelProviderPrefix(normalizeModelName(model))
	if !claudeForcedToolChoiceDowngradePattern.MatchString(normalized) {
		return body
	}
	toolChoice := gjson.GetBytes(body, "tool_choice")
	if !toolChoice.Exists() || !toolChoice.IsObject() {
		return body
	}
	tcType := strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String()))
	if tcType != "any" && tcType != "tool" {
		return body
	}
	out, err := sjson.SetBytes(body, "tool_choice.type", "auto")
	if err != nil {
		return body
	}
	out, err = sjson.DeleteBytes(out, "tool_choice.name")
	if err != nil {
		return body
	}
	return out
}
