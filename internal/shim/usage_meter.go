package shim

import (
	"context"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
	"github.com/ningw42/copilotd/internal/usage"
	"github.com/ningw42/copilotd/internal/usagemeter"
)

func usageMeterRegistration(sink usage.Sink) Registration {
	row := Registration{Name: "usage-meter"}
	if sink == nil {
		return row
	}
	meter := usagemeter.Meter{Sink: sink}
	row.ResponsesHTTP = meter.ResponsesHTTP
	row.ResponsesWS = meter.ResponsesWS
	// Only Messages still uses the legacy transport hooks (#325).
	return binding.Bridge(row, map[endpoint.HTTPForward]binding.Factory[any]{
		endpoint.AnthropicMessages(): func(ctx context.Context) any {
			return &legacyMessagesMeter{hooks: meter.Messages(ctx)}
		},
	}, nil)
}
