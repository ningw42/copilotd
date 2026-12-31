// Package shimregistry assembles the daemon’s ordered Shim registrations.
package shimregistry

import (
	"github.com/ningw42/copilotd/internal/modeloverride"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/usage"
)

// Canonical returns the disabled registrations in execution order. The
// daemon enables rows from configuration. The validated rules are read-only.
func Canonical(sink usage.Sink, rules map[string]string) shim.Registry {
	override := modeloverride.Rules(rules)
	return shim.Registry{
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
		shim.UsageMeterRegistration(sink),
	}
}
