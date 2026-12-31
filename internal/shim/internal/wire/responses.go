package wire

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"

	"github.com/ningw42/copilotd/internal/protocol/responses"
	"github.com/ningw42/copilotd/internal/sse"
	"github.com/ningw42/copilotd/internal/usage"
)

// ResponseFrame requires both the advisory event type and the joined data.
func ResponseFrame(f sse.Frame) (responses.Completion, bool) {
	if f.Type == "response.completed" {
		if payload, ok := f.Data(); ok {
			return ResponseEvent(payload, usage.TransportSSE)
		}
	}
	return responses.Completion{}, false
}

// ResponseEvent examines just this event. No identity carries between Turns.
func ResponseEvent(raw []byte, transport usage.Transport) (responses.Completion, bool) {
	object, ok := decodeJSONObject(raw)
	if !ok {
		return responses.Completion{}, false
	}
	eventType, ok := requiredNonemptyString(object, "type")
	if !ok || eventType != "response.completed" {
		return responses.Completion{}, false
	}
	response, exists := object["response"]
	if !exists || isJSONNull(response) {
		return responses.Completion{}, false
	}

	return responseCompletion(response, transport)
}

func BufferedResponse(raw []byte) (responses.Completion, bool) {
	return responseCompletion(raw, usage.TransportBuffered)
}

func responseCompletion(raw []byte, transport usage.Transport) (responses.Completion, bool) {
	object, serviceTier, ok := decodeOpenAIResponseObject(raw)
	if !ok {
		return responses.Completion{}, false
	}
	responseID, ok := requiredNonemptyString(object, "id")
	if !ok {
		return responses.Completion{}, false
	}
	model, ok := requiredNonemptyString(object, "model")
	if !ok {
		return responses.Completion{}, false
	}
	status, ok := requiredNonemptyString(object, "status")
	if !ok || status != "completed" {
		return responses.Completion{}, false
	}
	usageObject, ok := requiredJSONObject(object, "usage")
	if !ok {
		return responses.Completion{}, false
	}
	native, ok := decodeNativeUsage(usage.OpenAIProjection(), usageObject)
	if !ok {
		return responses.Completion{}, false
	}
	return responses.Completion{
		ResponseID:  responseID,
		Model:       model,
		ServiceTier: serviceTier,
		Transport:   transport,
		Usage:       native,
	}, true
}

// decodeOpenAIResponseObject performs the one Response-level traversal. It
// preserves encoding/json's existing last-wins behavior for unrelated members
// while retaining enough information to reject ambiguous optional tier evidence.
func decodeOpenAIResponseObject(raw []byte) (map[string]json.RawMessage, *string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, nil, false
	}
	object := make(map[string]json.RawMessage)
	var tierRaw json.RawMessage
	tierOccurrences := 0
	for decoder.More() {
		token, err := decoder.Token()
		key, keyOK := token.(string)
		if err != nil || !keyOK {
			return nil, nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, nil, false
		}
		object[key] = value
		if key == "service_tier" {
			tierOccurrences++
			if tierOccurrences == 1 {
				tierRaw = value
			}
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, nil, false
	}
	if tierOccurrences != 1 {
		return object, nil, true
	}
	decoded, err := jsontext.AppendUnquote(nil, bytes.TrimSpace(tierRaw))
	if err != nil {
		return object, nil, true
	}
	serviceTier := string(decoded)
	return object, &serviceTier, true
}
