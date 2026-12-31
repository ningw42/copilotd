package wire

import (
	"encoding/json"

	"github.com/ningw42/copilotd/internal/protocol/messages"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

// MessageStream belongs to one observer, not to a shared decoded stream.
type MessageStream struct {
	active    bool
	poisoned  bool
	messageID string
	model     string
	// counts holds one nullable value per declared Anthropic count while a
	// candidate is active. Required counts are checked only at message_stop.
	counts []*int64
}

func (m *MessageStream) Observe(frame sse.Frame, observe func(messages.Completion)) {
	switch frame.Type {
	case "message_start", "message_delta", "message_stop", "error":
		payload, present := frame.Data()
		m.observeEvent(frame.Type, payload, present, observe)
	}
}

func (m *MessageStream) observeEvent(advisoryType string, payload []byte, present bool, observe func(messages.Completion)) {
	if m.poisoned {
		return
	}
	if !present {
		m.poisoned = true
		return
	}
	object, ok := decodeJSONObject(payload)
	if !ok {
		m.poisoned = true
		return
	}
	decodedType, ok := requiredNonemptyString(object, "type")
	if !ok || decodedType != advisoryType {
		m.poisoned = true
		return
	}

	switch advisoryType {
	case "message_start":
		m.observeStart(object)
	case "message_delta":
		m.observeDelta(object)
	case "message_stop":
		m.observeStop(observe)
	case "error":
		m.poisoned = true
	}
}

func (m *MessageStream) observeStart(event map[string]json.RawMessage) {
	if m.active {
		m.poisoned = true
		return
	}
	message, ok := requiredJSONObject(event, "message")
	if !ok {
		m.poisoned = true
		return
	}
	messageID, ok := requiredNonemptyString(message, "id")
	if !ok {
		m.poisoned = true
		return
	}
	model, ok := requiredNonemptyString(message, "model")
	if !ok {
		m.poisoned = true
		return
	}
	counts, ok := decodeOptionalAnthropicCounts(message, "usage")
	if !ok {
		m.poisoned = true
		return
	}
	m.active = true
	m.messageID = messageID
	m.model = model
	m.counts = make([]*int64, usage.AnthropicProjection().Len())
	m.apply(counts)
}

func (m *MessageStream) observeDelta(event map[string]json.RawMessage) {
	counts, ok := decodeOptionalAnthropicCounts(event, "usage")
	if !ok {
		m.poisoned = true
		return
	}
	if m.active {
		m.apply(counts)
	}
}

func (m *MessageStream) observeStop(observe func(messages.Completion)) {
	if m.active {
		if native, err := usage.AnthropicProjection().Usage(m.counts); err == nil {
			observe(messages.Completion{
				ResponseID: m.messageID,
				Model:      m.model,
				Transport:  usage.TransportSSE,
				Usage:      native,
			})
		}
	}
	m.clearCandidate()
}

func (m *MessageStream) clearCandidate() {
	*m = MessageStream{poisoned: m.poisoned}
}

// apply replaces each accumulated count with a later reported value, even a
// smaller or zero one. An unreported count keeps the earlier value.
func (m *MessageStream) apply(update []*int64) {
	for index, value := range update {
		if value != nil {
			m.counts[index] = value
		}
	}
}

func BufferedMessage(raw []byte) (messages.Completion, bool) {
	object, ok := decodeJSONObject(raw)
	if !ok {
		return messages.Completion{}, false
	}
	messageType, ok := requiredNonemptyString(object, "type")
	if !ok || messageType != "message" {
		return messages.Completion{}, false
	}
	messageID, ok := requiredNonemptyString(object, "id")
	if !ok {
		return messages.Completion{}, false
	}
	model, ok := requiredNonemptyString(object, "model")
	if !ok {
		return messages.Completion{}, false
	}
	if _, ok := requiredNonemptyString(object, "stop_reason"); !ok {
		return messages.Completion{}, false
	}
	usageObject, ok := requiredJSONObject(object, "usage")
	if !ok {
		return messages.Completion{}, false
	}
	native, ok := decodeNativeUsage(usage.AnthropicProjection(), usageObject)
	if !ok {
		return messages.Completion{}, false
	}
	return messages.Completion{ResponseID: messageID, Model: model, Transport: usage.TransportBuffered, Usage: native}, true
}

// decodeOptionalAnthropicCounts treats a missing or null usage object as an
// update that reports nothing; a present non-object usage is invalid.
func decodeOptionalAnthropicCounts(object map[string]json.RawMessage, key string) ([]*int64, bool) {
	usageObject, present, valid := optionalJSONObject(object, key)
	if !valid {
		return nil, false
	}
	if !present {
		return nil, true
	}
	return decodeNativeCounts(usage.AnthropicProjection(), usageObject)
}
