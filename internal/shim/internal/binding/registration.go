// Package binding keeps the temporary legacy factory slots private to the
// framework and its transport test probes. Only Registration is re-exported.
package binding

import (
	"context"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/protocol/chatcompletions"
	"github.com/ningw42/copilotd/internal/protocol/counttokens"
	"github.com/ningw42/copilotd/internal/protocol/interactions"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
)

type Factory[H any] func(context.Context) H

// Registration is one feature in onion order. Each non-nil factory builds
// one instance at request or established session time, never at mount.
type Registration struct {
	Name            string
	Enabled         bool
	Messages        Factory[messages.Hooks]
	CountTokens     Factory[counttokens.Hooks]
	ResponsesHTTP   Factory[responses.HTTPHooks]
	ResponsesWS     Factory[responses.WSHooks]
	ChatCompletions Factory[chatcompletions.Hooks]
	Interactions    Factory[interactions.Hooks]

	http map[endpoint.HTTPForward]Factory[any]
	ws   Factory[any]
}

// Bridge is temporary (#323). Each concrete binding can migrate independently.
func Bridge(r Registration, http map[endpoint.HTTPForward]Factory[any], ws Factory[any]) Registration {
	r.http, r.ws = http, ws
	return r
}

func LegacyHTTP(r Registration, ep endpoint.HTTPForward) Factory[any] { return r.http[ep] }
func LegacyWS(r Registration) Factory[any]                            { return r.ws }
