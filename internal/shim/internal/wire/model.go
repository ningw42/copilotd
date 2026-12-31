// Package wire contains protocol interpretation shared by the typed adapters
// and their temporary legacy counterparts. No feature policy belongs here.
package wire

import "encoding/json/jsontext"

// A ModelScan collects the top-level model and checks any other evidence
// required before the Model override may use it.
type ModelScan func(payload []byte, model *topLevelMember) bool

func ScanRequestModel(payload []byte, model *topLevelMember) bool {
	return scanTopLevelMembers(payload, model)
}

func ScanInteractionModel(payload []byte, model *topLevelMember) bool {
	// Copilot decides whether an agent request is valid, even if it also
	// names a model. Presence alone matters, not the agent's value.
	agent := topLevelMember{name: "agent"}
	return scanTopLevelMembers(payload, model, &agent) && agent.occurrences == 0
}

func ScanCreationModel(payload []byte, model *topLevelMember) bool {
	event := topLevelMember{name: "type"}
	if !scanTopLevelMembers(payload, model, &event) {
		return false
	}
	kind, ok := event.uniqueString()
	return ok && kind == "response.create"
}

func readModel(payload []byte, scan ModelScan) (topLevelMember, string, bool) {
	member := topLevelMember{name: "model"}
	if !scan(payload, &member) {
		return member, "", false
	}
	model, ok := member.uniqueString()
	return member, model, ok
}

// RequestedModel distinguishes unknown from an explicitly empty string.
func RequestedModel(payload []byte) *string {
	_, model, ok := readModel(payload, ScanRequestModel)
	if !ok {
		return nil
	}
	return &model
}

// Rewrite splices only an eligible model's value, preserving every other byte.
func Rewrite(payload []byte, scan ModelScan, lookup func(string) (string, bool)) []byte {
	modelMember, model, ok := readModel(payload, scan)
	if !ok {
		return payload
	}
	target, mapped := lookup(model)
	if !mapped || target == model {
		return payload
	}
	quoted, err := jsontext.AppendQuote(nil, target)
	if err != nil {
		return payload
	}
	rewritten := make([]byte, 0, len(payload)-len(modelMember.raw)+len(quoted))
	rewritten = append(rewritten, payload[:modelMember.start]...)
	rewritten = append(rewritten, quoted...)
	return append(rewritten, payload[modelMember.end:]...)
}
