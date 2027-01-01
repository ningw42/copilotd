// Package shimregistry assembles the daemon’s ordered Shim registrations.
package shimregistry

import (
	"github.com/ningw42/copilotd/internal/config"
	"github.com/ningw42/copilotd/internal/modeloverride"
	"github.com/ningw42/copilotd/internal/shim"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usagemeter"
)

// Canonical binds each feature's opt-in control and factories in execution
// order. The validated Model override rules are read-only.
func Canonical(cfg config.ServeConfig, sink usage.Sink) shim.Registry {
	override := modeloverride.Rules(cfg.ModelOverrides)
	return shim.Registry{
		{Name: "nop", Enabled: cfg.ShimNopEnabled},
		{
			Name:            "model-override",
			Enabled:         cfg.ShimModelOverrideEnabled,
			Messages:        override.Messages,
			CountTokens:     override.CountTokens,
			ResponsesHTTP:   override.ResponsesHTTP,
			ResponsesWS:     override.ResponsesWS,
			ChatCompletions: override.ChatCompletions,
			Interactions:    override.Interactions,
		},
		usageMeterRegistration(cfg.ShimUsageMeterEnabled, sink),
	}
}

func usageMeterRegistration(enabled bool, sink usage.Sink) shim.Registration {
	row := shim.Registration{Name: "usage-meter"}
	if sink == nil {
		return row
	}
	row.Enabled = enabled
	meter := usagemeter.Meter{Sink: sink}
	row.Messages = meter.Messages
	row.ResponsesHTTP = meter.ResponsesHTTP
	row.ResponsesWS = meter.ResponsesWS
	return row
}
