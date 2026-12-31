// Package messages defines the Messages Shim contract.
package messages

import "github.com/ningw42/copilotd/internal/usage"

// Completion is owned evidence from one completed Anthropic response.
type Completion struct {
	ResponseID string
	Model      string
	Transport  usage.Transport
	Usage      usage.AnthropicUsage
}

// Hooks applies to one Messages HTTP request. Nil callbacks do nothing.
type Hooks struct {
	RewriteRequestModel   func(string) (string, bool)
	ObserveRequestedModel func(*string) // nil means unknown, not an empty model
	ObserveCompletion     func(Completion)
}
