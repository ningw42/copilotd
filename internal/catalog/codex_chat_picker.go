package catalog

import (
	_ "embed"
	"encoding/json"
	"math"
)

// Codex's own instructions for an unknown model. See codexdata/PROVENANCE.md.
//
//go:embed codexdata/local_model_messages.json
var localModelMessages []byte

// chatPickerEntry promotes a Chat-backed model from Codex's generic model
// behavior to a selectable preset. Copilot supplies the model-specific facts.
func chatPickerEntry(m Model) (map[string]json.RawMessage, error) {
	name := m.Name
	if name == "" {
		name = m.ID
	}

	levels := make([]codexReasoningLevel, 0)
	seen := make(map[string]bool)
	for _, effort := range m.Capabilities.Supports.ReasoningEffort {
		switch effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
			if !seen[effort] {
				description := effort + " reasoning effort"
				levels = append(levels, codexReasoningLevel{Effort: effort, Description: &description})
				seen[effort] = true
			}
		}
	}

	modalities := []string{"text"}
	if vision := m.Capabilities.Supports.Vision; vision != nil && *vision {
		modalities = append(modalities, "image")
	}
	entry := map[string]any{
		"slug":             m.ID,
		"display_name":     name,
		"visibility":       "list",
		"supported_in_api": true,
		// Native picker choices keep their order and priority.
		"priority":                        math.MaxInt32,
		"shell_type":                      "unified_exec",
		"truncation_policy":               map[string]any{"mode": "bytes", "limit": 10000},
		"include_apps_usage_instructions": false,
		"supported_reasoning_levels":      levels,
		"support_verbosity":               false,
		"input_modalities":                modalities,
		"experimental_supported_tools":    []string{},
		"prefer_websockets":               false,
		"use_responses_lite":              false,
	}
	if len(levels) != 0 {
		effort := levels[0].Effort
		if seen["medium"] {
			effort = "medium"
		}
		entry["default_reasoning_level"] = effort
	}
	if limit := m.Capabilities.Limits.MaxPromptTokens; limit != nil && *limit > 0 {
		entry["context_window"] = *limit
	}
	if limit := m.Capabilities.Limits.MaxContextWindowTokens; limit != nil && *limit > 0 {
		entry["max_context_window"] = *limit
	}

	// Feed the same reviewer/limit overlays and stable raw-field encoder as
	// native entries without reparsing or re-encoding any native metadata.
	fields := make(map[string]json.RawMessage, len(entry))
	for key, value := range entry {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[key] = raw
	}
	fields["model_messages"] = localModelMessages
	return fields, nil
}
