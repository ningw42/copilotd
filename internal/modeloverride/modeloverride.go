// Package modeloverride binds one request-only substitution policy to the
// supported protocols. The adapters decide which model values are eligible.
package modeloverride

import (
	"context"

	"github.com/ningw42/copilotd/internal/protocol/chatcompletions"
	"github.com/ningw42/copilotd/internal/protocol/counttokens"
	"github.com/ningw42/copilotd/internal/protocol/interactions"
	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/protocol/responses"
)

// Rules is the validated, read-only source-to-target map. Even an empty map
// participates when enabled; it simply declines every substitution.
type Rules map[string]string

func (r Rules) lookup(model string) (string, bool) {
	target, ok := r[model]
	return target, ok
}

func (r Rules) Messages(context.Context) messages.Hooks {
	return messages.Hooks{RewriteRequestModel: r.lookup}
}

func (r Rules) CountTokens(context.Context) counttokens.Hooks {
	return counttokens.Hooks{RewriteRequestModel: r.lookup}
}

func (r Rules) ResponsesHTTP(context.Context) responses.HTTPHooks {
	return responses.HTTPHooks{RewriteRequestModel: r.lookup}
}

func (r Rules) ResponsesWS(context.Context) responses.WSHooks {
	return responses.WSHooks{RewriteCreationModel: r.lookup}
}

func (r Rules) ChatCompletions(context.Context) chatcompletions.Hooks {
	return chatcompletions.Hooks{RewriteRequestModel: r.lookup}
}

func (r Rules) Interactions(context.Context) interactions.Hooks {
	return interactions.Hooks{RewriteRequestModel: r.lookup}
}
