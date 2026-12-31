package shim

import (
	"github.com/ningw42/copilotd/internal/modeloverride"
	"github.com/ningw42/copilotd/internal/usage"
)

// CanonicalRegistry returns the single ordered list. The composition root
// enables rows from configuration. The validated rules are read-only.
func CanonicalRegistry(sink usage.Sink, rules map[string]string) Registry {
	override := modeloverride.Rules(rules)
	return Registry{
		{Name: "nop"},
		{
			Name:            "model-override",
			Messages:        override.Messages,
			CountTokens:     override.CountTokens,
			ResponsesHTTP:   override.ResponsesHTTP,
			ResponsesWS:     override.ResponsesWS,
			ChatCompletions: override.ChatCompletions,
			Interactions:    override.Interactions,
		},
		usageMeterRegistration(sink),
	}
}
