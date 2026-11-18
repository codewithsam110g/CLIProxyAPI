package registry

import (
	"encoding/json"
	"testing"
)

// The embedded catalogs must advertise the selected new models under their
// native providers so --local-model deployments can route them.
func TestEmbeddedCatalogRegistersTerraAndFable52(t *testing.T) {
	find := func(models []*ModelInfo, id string) *ModelInfo {
		for _, m := range models {
			if m != nil && m.ID == id {
				return m
			}
		}
		return nil
	}

	fable := find(GetClaudeModels(), "claude-fable-5-2")
	if fable == nil {
		t.Fatal("claude-fable-5-2 missing from the embedded claude catalog")
	}
	if fable.OwnedBy != "anthropic" || fable.Type != "claude" || fable.Thinking == nil || len(fable.Thinking.Levels) == 0 {
		t.Fatalf("claude-fable-5-2 = %+v, want an anthropic claude model with thinking levels", fable)
	}
	if find(GetClaudeModels(), "claude-mythos-5-2") != nil {
		t.Fatal("claude-mythos-5-2 must not be advertised until its support is established")
	}

	for tier, models := range map[string][]*ModelInfo{
		"codex-free": GetCodexFreeModels(),
		"codex-team": GetCodexTeamModels(),
		"codex-plus": GetCodexPlusModels(),
		"codex-pro":  GetCodexProModels(),
	} {
		terra := find(models, "gpt-6.1-terra")
		if terra == nil {
			t.Fatalf("gpt-6.1-terra missing from the embedded %s catalog", tier)
		}
		if terra.OwnedBy != "openai" || terra.Type != "openai" {
			t.Fatalf("%s gpt-6.1-terra = %+v, want an openai model", tier, terra)
		}
		// Existing entries stay advertised.
		if find(models, "gpt-5.5") == nil {
			t.Fatalf("%s lost gpt-5.5", tier)
		}
	}

	var client struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal(GetCodexClientModelsJSON(), &client); err != nil {
		t.Fatalf("codex client catalog: %v", err)
	}
	found := false
	for _, m := range client.Models {
		if m.Slug == "gpt-6.1-terra" {
			found = true
		}
	}
	if !found {
		t.Fatal("gpt-6.1-terra missing from the embedded codex client catalog")
	}
}

// GPT-6.2 Sol and Astra are advertised on the paid Codex tiers only, with the
// official Codex client metadata.
func TestEmbeddedCatalogRegistersGPT62(t *testing.T) {
	has := func(models []*ModelInfo, id string) bool {
		for _, m := range models {
			if m != nil && m.ID == id {
				return m.OwnedBy == "openai" && m.Type == "openai"
			}
		}
		return false
	}
	for _, id := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		for tier, models := range map[string][]*ModelInfo{
			"codex-team": GetCodexTeamModels(),
			"codex-plus": GetCodexPlusModels(),
			"codex-pro":  GetCodexProModels(),
		} {
			if !has(models, id) {
				t.Fatalf("%s missing from the embedded %s catalog", id, tier)
			}
		}
		if has(GetCodexFreeModels(), id) {
			t.Fatalf("%s must not be advertised on the free tier", id)
		}
	}

	var client struct {
		Models []struct {
			Slug             string `json:"slug"`
			BaseInstructions string `json:"base_instructions"`
		} `json:"models"`
	}
	if err := json.Unmarshal(GetCodexClientModelsJSON(), &client); err != nil {
		t.Fatalf("codex client catalog: %v", err)
	}
	found := map[string]bool{}
	for _, m := range client.Models {
		found[m.Slug] = m.BaseInstructions != ""
		if m.Slug == "gpt-6-chat-thinking" {
			t.Fatal("gpt-6-chat-thinking is not routable here and must not be offered to Codex clients")
		}
	}
	if !found["gpt-6.2-sol"] || !found["gpt-6.2-astra"] {
		t.Fatal("GPT-6.2 models missing from the codex client catalog or without base instructions")
	}
}
