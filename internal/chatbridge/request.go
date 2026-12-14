// Package chatbridge translates stateless HTTP Responses turns to Chat Completions.
package chatbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

type object = map[string]any

type Request struct {
	model     string
	tools     map[string]tool
	Streaming bool
}

func decodeObject(body []byte) (object, error) {
	var v object
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if !json.Valid(body) || d.Decode(&v) != nil || v == nil {
		return nil, errors.New("expected a JSON object")
	}
	return v, nil
}

func str(o object, k string) string {
	s, _ := o[k].(string)
	return s
}

// Translate converts one full-history request. The returned Request owns only
// the tool names needed to interpret this call's response.
func Translate(body []byte) (*Request, []byte, error) {
	in, err := decodeObject(body)
	if err != nil {
		return nil, nil, err
	}
	r := &Request{model: str(in, "model"), tools: make(map[string]tool)}
	out := object{"model": r.model}
	for k, value := range in {
		if value == nil {
			continue
		}
		switch k {
		case "model", "input", "instructions", "tools", "tool_choice":
			// Handled together below.
		case "stream", "temperature", "top_p", "parallel_tool_calls", "prompt_cache_key", "user", "service_tier":
			out[k] = value
		case "max_output_tokens":
			out["max_tokens"] = value
		case "reasoning":
			options, ok := value.(object)
			if !ok {
				return nil, nil, errors.New("invalid reasoning options")
			}
			if effort := str(options, "effort"); effort != "" {
				out["reasoning_effort"] = effort
			}
		case "text":
			opts, ok := value.(object)
			if !ok {
				return nil, nil, errors.New("invalid text options")
			}
			if format, ok := opts["format"].(object); ok {
				if str(format, "type") == "json_schema" {
					schema := object{}
					for _, field := range []string{"name", "schema", "strict", "description"} {
						if v, exists := format[field]; exists {
							schema[field] = v
						}
					}
					out["response_format"] = object{"type": "json_schema", "json_schema": schema}
				} else {
					out["response_format"] = format
				}
			}
			if v, ok := opts["verbosity"]; ok {
				out["verbosity"] = v
			}
		case "store", "background":
			if value != false {
				return nil, nil, fmt.Errorf("Chat-backed Responses requires %s=false", k)
			}
		case "truncation":
			if value != "disabled" {
				return nil, nil, errors.New("automatic truncation is unavailable for Chat-backed Responses")
			}
		case "client_metadata", "metadata", "include":
			// Client annotations and requested optional output fields do not select a Chat operation.
		default:
			return nil, nil, fmt.Errorf("unsupported Chat-backed Responses field %q (send full input history)", k)
		}
	}
	messages, err := inputMessages(in)
	if err != nil {
		return nil, nil, err
	}
	out["messages"] = messages
	r.Streaming = out["stream"] == true
	if r.Streaming {
		out["stream_options"] = object{"include_usage": true}
	}
	if err := r.addTools(out, in); err != nil {
		return nil, nil, err
	}
	wire, err := json.Marshal(out)
	return r, wire, err
}

func inputMessages(in object) ([]object, error) {
	var messages []object
	if ins, ok := in["instructions"].(string); ok && ins != "" {
		messages = append(messages, object{"role": "system", "content": ins})
	} else if in["instructions"] != nil && !ok {
		return nil, errors.New("instructions must be text")
	}
	switch input := in["input"].(type) {
	case string:
		return append(messages, object{"role": "user", "content": input}), nil
	case []any:
		var assistant object
		pendingCalls := map[string]bool{}
		// Adjacent assistant text and parallel tool calls belong to
		// the same Chat message. A tool result starts the next message.
		addAssistant := func() object {
			if assistant == nil {
				assistant = object{"role": "assistant"}
				messages = append(messages, assistant)
			}
			return assistant
		}
		for _, raw := range input {
			item, ok := raw.(object)
			if !ok {
				return nil, errors.New("invalid Responses input item")
			}
			switch kind := str(item, "type"); kind {
			case "additional_tools", "tool_search_call", "tool_search_output":
				// Codex replays its previous model's tool declarations and
				// registry lookups across /model switches. The current top-level
				// tools declare what Chat may call. Actual calls and their results
				// are replayed by the cases below.
				continue
			case "message", "":
				role := str(item, "role")
				switch role {
				case "developer":
					role = "system"
				case "system", "user", "assistant":
				default:
					return nil, errors.New("unsupported input message role")
				}
				content, err := chatContent(item["content"])
				if err != nil {
					return nil, err
				}
				if role == "assistant" && assistant != nil && assistant["content"] == nil {
					assistant["content"] = content
				} else {
					message := object{"role": role, "content": content}
					messages = append(messages, message)
					assistant = nil
					clear(pendingCalls)
					if role == "assistant" {
						assistant = message
					}
				}
			case "agent_message":
				// Codex records inter-agent messages with optional provider-scoped
				// encrypted_content parts. Replay visible text parts as a user
				// message so cross-protocol switches retain the readable payload.
				content, err := chatContentSkipEncrypted(item["content"])
				if err != nil {
					return nil, err
				}
				if content != nil {
					messages = append(messages, object{"role": "user", "content": content})
					assistant = nil
					clear(pendingCalls)
				}
			case "function_call", "custom_tool_call":
				id, name := str(item, "call_id"), str(item, "name")
				if id == "" || name == "" {
					return nil, errors.New("tool call requires call_id and name")
				}
				args, ok := item["arguments"].(string)
				if kind == "custom_tool_call" {
					input, ok := item["input"].(string)
					if !ok {
						return nil, errors.New("custom tool input must be text")
					}
					wrapped, _ := json.Marshal(object{"input": input})
					args = string(wrapped)
				} else if !ok {
					return nil, errors.New("function arguments must be text")
				}
				a := addAssistant()
				calls, _ := a["tool_calls"].([]object)
				a["tool_calls"] = append(calls, object{"id": id, "type": "function", "function": object{"name": wireName(str(item, "namespace"), name), "arguments": args}})
				pendingCalls[id] = true
			case "function_call_output", "custom_tool_call_output":
				callID := str(item, "call_id")
				name := str(item, "name")
				if callID == "" && name == "" {
					return nil, errors.New("tool result requires call_id")
				}
				content, err := chatContent(item["output"])
				if err != nil {
					return nil, err
				}
				if callID == "" || !pendingCalls[callID] {
					// Codex injects host-authored notifications (e.g. goal objectives,
					// cross-thread delegations) without a call_id, and late async tool
					// updates after a call's initial output. Chat Completions rejects
					// role="tool" messages without an adjacent pending tool_call, so
					// preserve their content as a user message.
					messages = append(messages, object{"role": "user", "content": content})
					assistant = nil
					clear(pendingCalls)
					continue
				}
				delete(pendingCalls, callID)
				messages = append(messages, object{"role": "tool", "tool_call_id": callID, "content": content})
				assistant = nil
			case "reasoning":
				// Responses encrypted_content is scoped to the originating
				// provider. It is not a Copilot Chat reasoning token.
				continue
			default:
				return nil, fmt.Errorf("unsupported Responses input item %q", kind)
			}
		}
	default:
		return nil, errors.New("input must be a string or a list of Responses items")
	}
	if len(messages) == 0 {
		return nil, errors.New("input contains no messages")
	}
	return messages, nil
}

func chatContent(value any) (any, error) {
	return translateContent(value, false)
}

func chatContentSkipEncrypted(value any) (any, error) {
	return translateContent(value, true)
}

func translateContent(value any, skipEncrypted bool) (any, error) {
	if text, ok := value.(string); ok {
		return text, nil
	}
	parts, ok := value.([]any)
	if !ok {
		return nil, errors.New("invalid Responses content")
	}
	out := make([]object, 0, len(parts))
	for _, p := range parts {
		part, ok := p.(object)
		if !ok {
			return nil, errors.New("invalid Responses content part")
		}
		switch str(part, "type") {
		case "input_text", "output_text", "text":
			text, ok := part["text"].(string)
			if !ok {
				return nil, errors.New("text content requires text")
			}
			out = append(out, object{"type": "text", "text": text})
		case "input_image":
			url := str(part, "image_url")
			if url == "" {
				return nil, errors.New("Chat-backed images require an image_url")
			}
			image := object{"url": url}
			if detail := str(part, "detail"); detail != "" {
				image["detail"] = detail
			}
			out = append(out, object{"type": "image_url", "image_url": image})
		case "encrypted_content":
			if skipEncrypted {
				continue
			}
			return nil, fmt.Errorf("unsupported Responses content type %q", str(part, "type"))
		default:
			return nil, fmt.Errorf("unsupported Responses content type %q", str(part, "type"))
		}
	}
	if skipEncrypted && len(out) == 0 {
		return nil, nil
	}
	if len(out) == 1 && out[0]["type"] == "text" {
		return out[0]["text"], nil
	}
	return out, nil
}
