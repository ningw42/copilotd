package shim

import (
	"context"
	"encoding/json/jsontext"

	"github.com/ningw42/copilotd/internal/endpoint"
)

// A modelScan collects the top-level model and checks any other evidence
// required before the Model override may use it.
type modelScan func(payload []byte, model *topLevelMember) bool

func scanRequestModel(payload []byte, model *topLevelMember) bool {
	return scanTopLevelMembers(payload, model)
}

func scanInteractionModel(payload []byte, model *topLevelMember) bool {
	// Copilot decides whether an agent request is valid, even if it also
	// names a model. Presence alone matters, not the agent's value.
	agent := topLevelMember{name: "agent"}
	return scanTopLevelMembers(payload, model, &agent) && agent.occurrences == 0
}

func scanResponseCreateModel(payload []byte, model *topLevelMember) bool {
	event := topLevelMember{name: "type"}
	if !scanTopLevelMembers(payload, model, &event) {
		return false
	}
	kind, ok := event.uniqueString()
	return ok && kind == "response.create"
}

// HTTP and WebSocket Responses share a dispatch key. Project only the
// supported forward contracts into the policy used by both Scope and New.
func modelOverrideRegistration(rules map[string]string) Registration {
	type key struct {
		surface endpoint.Surface
		route   endpoint.Route
	}
	httpKey := func(ep endpoint.HTTPForward) key {
		return key{ep.Surface(), ep.Upstream()}
	}
	sharedKey := func(h endpoint.HTTPForward, w endpoint.WSForward) key {
		k := httpKey(h)
		if k.surface != w.Surface() || k.route != w.Upstream() {
			panic("shim: Model override requires matching HTTP and WebSocket contracts")
		}
		return k
	}

	type policy struct{ request, message modelScan }
	policies := map[key]policy{
		httpKey(endpoint.AnthropicMessages()):    {request: scanRequestModel},
		httpKey(endpoint.AnthropicCountTokens()): {request: scanRequestModel},
		sharedKey(endpoint.OpenAIResponsesHTTP(), endpoint.OpenAIResponsesWS()): {
			request: scanRequestModel, message: scanResponseCreateModel,
		},
		httpKey(endpoint.OpenAIChatCompletions()): {request: scanRequestModel},
		httpKey(endpoint.GoogleInteractions()):    {request: scanInteractionModel},
	}

	return Registration{
		Name:    "model-override",
		Enabled: false,
		Scope: func(surface endpoint.Surface, route endpoint.Route) bool {
			_, ok := policies[key{surface, route}]
			return ok
		},
		New: func(_ context.Context, surface endpoint.Surface, route endpoint.Route) any {
			p, ok := policies[key{surface, route}]
			if !ok {
				return nil
			}
			o := modelOverride{rules: rules, request: p.request}
			if p.message != nil {
				return &httpWSModelOverride{modelOverride: o, message: p.message}
			}
			return &o
		},
	}
}

// The request-only Model override (ADR-0020) shares the validated, read-only
// rules map but holds no request or session state.
type modelOverride struct {
	rules   map[string]string
	request modelScan
}

type httpWSModelOverride struct {
	modelOverride
	message modelScan
}

var (
	_ RequestTransformer       = (*modelOverride)(nil)
	_ ClientMessageTransformer = (*httpWSModelOverride)(nil)
)

func (o *modelOverride) TransformRequest(_ context.Context, request *Request) error {
	request.Body = o.rewrite(request.Body, o.request)
	return nil
}

func (o *httpWSModelOverride) TransformClientMessage(_ context.Context, message *Message) bool {
	if message.Kind == MessageText {
		message.Data = o.rewrite(message.Data, o.message)
	}
	return true
}

// rewrite performs one exact lookup, never chaining rules. Any uncertainty
// returns payload itself, unchanged.
func (o *modelOverride) rewrite(payload []byte, scan modelScan) []byte {
	if len(o.rules) == 0 {
		return payload
	}
	modelMember := topLevelMember{name: "model"}
	if !scan(payload, &modelMember) {
		return payload
	}
	model, ok := modelMember.uniqueString()
	if !ok {
		return payload
	}
	target, mapped := o.rules[model]
	if !mapped || target == model {
		// A self-mapping keeps the client's exact spelling of the model.
		return payload
	}
	// Configuration accepts only valid UTF-8 IDs, so quoting cannot fail.
	// Size the splice up front: a longer target must not grow a large replay.
	quoted, _ := jsontext.AppendQuote(nil, target)
	rewritten := make([]byte, 0, len(payload)-len(modelMember.raw)+len(quoted))
	rewritten = append(rewritten, payload[:modelMember.start]...)
	rewritten = append(rewritten, quoted...)
	return append(rewritten, payload[modelMember.end:]...)
}
