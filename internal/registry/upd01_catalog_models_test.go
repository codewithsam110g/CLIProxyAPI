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
