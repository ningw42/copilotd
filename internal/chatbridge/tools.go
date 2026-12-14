package chatbridge

import (
	"errors"
	"fmt"
	"slices"
)

type tool struct {
	name      string
	namespace string
	custom    bool
}

func wireName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "__" + name
}

func (r *Request) addTools(out, in object) error {
	var tools []object
	var add func(any, string) error
	add = func(raw any, namespace string) error {
		spec, ok := raw.(object)
		if !ok {
			return errors.New("invalid Responses tool")
		}
		name := str(spec, "name")
		switch kind := str(spec, "type"); kind {
		case "namespace":
			children, ok := spec["tools"].([]any)
			if name == "" || !ok || namespace != "" {
				return errors.New("invalid tool namespace")
			}
			for _, child := range children {
				if err := add(child, name); err != nil {
					return err
				}
			}
		case "function", "custom":
			if name == "" {
				return errors.New("tool requires a name")
			}
			wire := wireName(namespace, name)
			if _, exists := r.tools[wire]; exists {
				return fmt.Errorf("ambiguous Chat tool name %q", wire)
			}
			desc := tool{name: name, namespace: namespace, custom: kind == "custom"}
			r.tools[wire] = desc
			f := object{"name": wire}
			if description, ok := spec["description"].(string); ok {
				f["description"] = description
			}
			if desc.custom {
				// Chat transports free-form arguments inside a single JSON string.
				f["parameters"] = object{"type": "object", "properties": object{"input": object{"type": "string"}}, "required": []string{"input"}, "additionalProperties": false}
				if format, ok := spec["format"].(object); ok && str(format, "type") == "grammar" {
					f["description"] = str(f, "description") + "\nInput grammar:\n" + str(format, "definition")
				}
			} else {
				if schema, ok := spec["parameters"].(object); ok {
					normalizeToolSchema(schema)
					f["parameters"] = schema
				}
				if strict, ok := spec["strict"].(bool); ok {
					f["strict"] = strict
				}
			}
			tools = append(tools, object{"type": "function", "function": f})
		case "web_search", "web_search_preview":
			// Codex advertises optional hosted search even with the cached policy.
			// Chat-backed models can choose only the supplied client-side tools.
		default:
			return fmt.Errorf("unsupported Chat-backed tool type %q", kind)
		}
		return nil
	}
	if specs := in["tools"]; specs != nil {
		list, ok := specs.([]any)
		if !ok {
			return errors.New("tools must be a list")
		}
		for _, spec := range list {
			if err := add(spec, ""); err != nil {
				return err
			}
		}
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	switch choice := in["tool_choice"].(type) {
	case nil:
	case string:
		if choice != "auto" && choice != "none" && choice != "required" {
			return errors.New("unsupported tool_choice")
		}
		if choice == "required" && len(tools) == 0 {
			return errors.New("a client-side tool is required")
		}
		if len(tools) > 0 {
			out["tool_choice"] = choice
		}
	case object:
		name := wireName(str(choice, "namespace"), str(choice, "name"))
		if _, ok := r.tools[name]; !ok {
			return errors.New("requested tool is unavailable on Chat Completions")
		}
		out["tool_choice"] = object{"type": "function", "function": object{"name": name}}
	default:
		return errors.New("invalid tool_choice")
	}
	return nil
}

// Walk schema positions only. Values in examples, defaults and enums are data.
func normalizeToolSchema(schema object) {
	props, _ := schema["properties"].(object)
	for _, prop := range props {
		if child, ok := prop.(object); ok {
			normalizeToolSchema(child)
		}
	}
	if child, ok := schema["items"].(object); ok {
		normalizeToolSchema(child)
	}
	variants, _ := schema["anyOf"].([]any)
	for _, branch := range variants {
		if child, ok := branch.(object); ok {
			normalizeToolSchema(child)
		}
	}
	if len(variants) != 0 {
		distributeRequired(schema, variants)
	}
}

// Copilot's Gemini Chat route rejects required beside anyOf in nullable
// object unions (for example WorkIQ's retrieval capabilities). Move only
// equivalent constraints, independent of the connector or property name.
func distributeRequired(item object, variants []any) {
	for k := range item {
		if k != "type" && k != "properties" && k != "required" && k != "anyOf" {
			return
		}
	}
	types, _ := item["type"].([]any)
	required, _ := item["required"].([]any)
	outer, _ := item["properties"].(object)
	if len(types) != 2 || !slices.Contains(types, any("object")) || !slices.Contains(types, any("null")) || len(required) == 0 || len(outer) != 0 {
		return
	}
	branches := make([]any, 0, len(variants)+1)
	allowsNull := false
	for _, v := range variants {
		b, ok := v.(object)
		fields, _ := b["properties"].(object)
		if !ok {
			return
		}
		for k := range b {
			if k != "type" && k != "properties" && k != "required" {
				return
			}
		}
		switch b["type"] {
		case nil:
			allowsNull = true
		case "object":
		default:
			return
		}
		names, _ := b["required"].([]any)
		// Copy before appending so a declined conversion cannot alter input.
		next := slices.Clone(names)
		for _, value := range required {
			name, ok := value.(string)
			if !ok || fields[name] == nil {
				return
			}
			if !slices.Contains(next, any(name)) {
				next = append(next, name)
			}
		}
		branches = append(branches, object{"type": "object", "properties": fields, "required": next})
	}
	if allowsNull {
		branches = append(branches, object{"type": "null"})
	}
	clear(item)
	item["anyOf"] = branches
}
