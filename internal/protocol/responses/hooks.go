// Package responses defines the Responses Shim contract.
package responses

import "github.com/ningw42/copilotd/internal/usage"

// Completion is owned evidence from one qualifying Response.
type Completion struct {
	ResponseID  string
	Model       string
	Transport   usage.Transport
	Usage       usage.ResponsesUsage
	ServiceTier *string
}

// HTTPHooks applies to one Responses HTTP request. Nil callbacks do nothing.
type HTTPHooks struct {
	RewriteRequestModel   func(string) (string, bool)
	ObserveRequestedModel func(*string) // nil means unknown, not an empty model
	ObserveCompletion     func(Completion)
}

// WSHooks applies to one established session. The directions may run concurrently.
type WSHooks struct {
	RewriteCreationModel func(string) (string, bool)
	ObserveCompletion    func(Completion)
}
