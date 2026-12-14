package chatbridge

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ningw42/copilotd/internal/sse"
)

func TestToolsAndReplay(t *testing.T) {
	const input = `{"model":"gemini","instructions":"system","reasoning":{"effort":"medium"},"max_output_tokens":30,"tools":[{"type":"custom","name":"patch"},{"type":"namespace","name":"files","tools":[{"type":"function","name":"read"}]}],"input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"rules"}]},{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_image","image_url":"data:image/png;base64,abc"}]},{"type":"custom_tool_call","name":"patch","call_id":"c","input":"a\nb"},{"type":"function_call","namespace":"files","name":"read","call_id":"r","arguments":"{}"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking"}]},{"type":"custom_tool_call_output","call_id":"c","output":"ok"},{"type":"function_call_output","call_id":"r","output":[{"type":"input_text","text":"value"}]}]}`
	r, wire, err := Translate([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	var chat struct {
		Messages []struct {
			Role    string
			Content any
			Calls   []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		Max    int    `json:"max_tokens"`
		Effort string `json:"reasoning_effort"`
	}
	if err = json.Unmarshal(wire, &chat); err != nil {
		t.Fatal(err)
	}
	if len(chat.Messages) != 6 || chat.Messages[1].Role != "system" || chat.Messages[3].Content != "Checking" || len(chat.Messages[3].Calls) != 2 || chat.Messages[3].Calls[0].Function.Arguments != `{"input":"a\nb"}` || chat.Messages[3].Calls[1].Function.Name != "files__read" || chat.Max != 30 || chat.Effort != "medium" {
		t.Fatalf("Chat request %s", wire)
	}
	result, err := r.Buffered([]byte(`{"model":"reported","choices":[{"index":0,"message":{"tool_calls":[{"id":"x","function":{"name":"patch","arguments":"{\"input\":\"a\\nb\"}"}},{"id":"y","function":{"name":"files__read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Model  string
		Output []struct {
			Type, Name, Input, Namespace string
			CallID                       string `json:"call_id"`
		}
	}
	if json.Unmarshal(result, &resp) != nil || resp.Model != "reported" || len(resp.Output) != 2 || resp.Output[0].Type != "custom_tool_call" || resp.Output[0].Input != "a\nb" || resp.Output[0].CallID != "x" || resp.Output[1].Namespace != "files" || resp.Output[1].CallID != "y" {
		t.Fatal(string(result))
	}
}

func TestStreamTerminalsAndUsage(t *testing.T) {
	r, _, err := Translate([]byte(`{"model":"gemini","input":"a","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	s := r.NewStream(1000)
	frame := func(data string) []sse.Frame {
		return s.Transform(t.Context(), sse.Frame{Raw: []byte("data: " + data + "\n\n")})
	}
	first := frame(`{"model":"gemini","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"length"}]}`)
	if len(first) < 3 || first[0].Type != "response.created" || first[len(first)-1].Type != "response.output_text.delta" {
		t.Fatalf("first chunk %#v", first)
	}
	if got := frame(`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`); len(got) != 0 {
		t.Fatal(got)
	}
	last := frame("[DONE]")
	payload, _ := last[len(last)-1].Data()
	if last[len(last)-1].Type != "response.incomplete" || !bytes.Contains(payload, []byte(`"reason":"max_output_tokens"`)) || !bytes.Contains(payload, []byte(`"input_tokens":2`)) {
		t.Fatal(string(payload))
	}
	for _, tc := range []struct {
		input string
		limit int64
	}{
		{"[DONE]", 10}, {`{"error":{"message":"failed"}}`, 10}, {"{", 10}, {`{"choices":[{"delta":{"content":"long"}}]}`, 1},
	} {
		s = r.NewStream(tc.limit)
		out := frame(tc.input)
		if len(out) == 0 || out[len(out)-1].Type != "error" {
			t.Errorf("%s: %#v", tc.input, out)
		}
	}
}

func TestWorkIQCapabilityUnion(t *testing.T) {
	const tool = `{"type":"namespace","name":"mcp__workiq","tools":[{"type":"function","name":"retrieve","parameters":{"properties":{"capabilities":{"type":"array","items":{"type":["object","null"],"properties":{},"required":["name"],"anyOf":[{"type":"object","properties":{"name":{"enum":["People"]}}},{"type":"object","properties":{"name":{"enum":["Email"]},"folder":{"type":"string"}},"required":["folder"]}]}}}}}]}`
	_, wire, err := Translate([]byte(`{"model":"gemini","input":"a","tools":[` + tool + "]}"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := decodeObject(wire)
	schema := data["tools"].([]any)[0].(object)["function"].(object)["parameters"].(object)
	item := schema["properties"].(object)["capabilities"].(object)["items"].(object)
	branches := item["anyOf"].([]any)
	if len(item) != 1 || len(branches) != 2 || len(branches[1].(object)["required"].([]any)) != 2 {
		t.Fatalf("changed capability constraints: %s", wire)
	}
	_, other, err := Translate([]byte(`{"model":"gemini","input":"a","tools":[` + strings.Replace(tool, `"properties":{},"required":["name"]`, `"properties":{},"minProperties":2,"required":["name"]`, 1) + "]}"))
	if err != nil || !bytes.Contains(other, []byte(`"type":["object","null"]`)) {
		t.Fatal(err, string(other))
	}
}

func TestRejectsUnrepresentableOperations(t *testing.T) {
	for _, fragment := range []string{`"previous_response_id":"r"`, `"store":true`, `"conversation":"c"`, `"tools":[{"type":"file_search"}]`, `"tool_choice":{"type":"web_search"}`, `"tools":[{"type":"function","name":"x"},{"type":"custom","name":"x"}]`} {
		if _, _, err := Translate([]byte(`{"model":"gemini","input":"x",` + fragment + "}")); err == nil {
			t.Errorf("accepted %s", fragment)
		}
	}
}

func TestPartialToolCallDoesNotCompleteAnAction(t *testing.T) {
	r, _, err := Translate([]byte(`{"model":"fixture","input":"a","tools":[{"type":"function","name":"read"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := r.NewStream(4096)
	delta := `{"choices":[{"delta":{"tool_calls":[{"id":"c","function":{"name":"read","arguments":"{"}}]},"finish_reason":"length"}]}`
	s.Transform(t.Context(), sse.Frame{Raw: []byte("data: " + delta + "\n\n")})
	out := s.Transform(t.Context(), sse.Frame{Raw: []byte("data: [DONE]\n\n")})
	if len(out) != 1 || out[0].Type != "response.incomplete" || !bytes.Contains(out[0].Raw, []byte(`"status":"incomplete"`)) {
		t.Fatalf("tool stream finished with %#v", out)
	}
}

func TestModelSwitchReplaysConversationWithCurrentTools(t *testing.T) {
	const input = `{
		"model":"chat-model", "tools":[{"type":"function","name":"read"}],
		"input":[
			{"type":"additional_tools","role":"developer","tools":[{"name":"old_registry"}]},
			{"role":"user","content":"read the code"},
			{"type":"reasoning","encrypted_content":"private-to-gpt","summary":[]},
			{"type":"tool_search_call","call_id":"lookup","arguments":{"query":"read"}},
			{"type":"tool_search_output","call_id":"lookup","tools":[{"name":"old_registry"}]},
			{"type":"function_call","call_id":"c","name":"previous_read","arguments":"{}"},
			{"type":"function_call_output","call_id":"c","output":"the previous result"},
			{"role":"assistant","content":"ready"},
			{"role":"user","content":"what was it?"}
		]}`
	_, wire, err := Translate([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	chat, err := decodeObject(wire)
	if err != nil {
		t.Fatal(err)
	}
	tools := chat["tools"].([]any)
	messages := chat["messages"].([]any)
	if len(tools) != 1 || tools[0].(object)["function"].(object)["name"] != "read" ||
		len(messages) != 5 || messages[2].(object)["tool_call_id"] != "c" || messages[2].(object)["content"] != "the previous result" ||
		messages[4].(object)["content"] != "what was it?" || bytes.Contains(wire, []byte("old_registry")) ||
		bytes.Contains(wire, []byte("private-to-gpt")) {
		t.Fatalf("wrong history or tools after a model switch: %s", wire)
	}
}

func TestChatPrivateStateIsNotReplayedToNativeResponses(t *testing.T) {
	r, _, err := Translate([]byte(`{"model":"chat-model","input":"hi","include":["reasoning.encrypted_content"]}`))
	if err != nil {
		t.Fatal(err)
	}
	chat := `{"content":"visible","reasoning_opaque":"private-to-chat"}`
	buffered, err := r.Buffered([]byte(`{"choices":[{"index":0,"message":` + chat + `,"finish_reason":"stop"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := r.NewStream(4096)
	var stream bytes.Buffer
	for _, payload := range []string{`{"choices":[{"index":0,"delta":` + chat + `,"finish_reason":"stop"}]}`, "[DONE]"} {
		for _, frame := range s.Transform(t.Context(), sse.Frame{Raw: []byte("data: " + payload + "\n\n")}) {
			stream.Write(frame.Raw)
		}
	}
	for _, result := range [][]byte{buffered, stream.Bytes()} {
		if !bytes.Contains(result, []byte("visible")) || bytes.Contains(result, []byte("private-to-chat")) || bytes.Contains(result, []byte("encrypted_content")) {
			t.Fatalf("private state escaped its provider: %s", result)
		}
	}
}

func TestModelSwitchReplaysSyntheticAndAsyncToolOutputsAndAgentMessages(t *testing.T) {
	const input = `{
		"model":"chat-model",
		"input":[
			{"type":"function_call_output","id":"fco_goal","namespace":"agent","name":"goal_objective","output":"keep building"},
			{"type":"function_call_output","id":"fco_msg","namespace":"codex_tui","name":"send_message_to_thread","output":"<codex_delegation>hi</codex_delegation>"},
			{"type":"agent_message","id":"amsg_1","author":"/root/reviewer","recipient":"/root","content":[{"type":"input_text","text":"Sender: /root/reviewer"},{"type":"encrypted_content","encrypted_content":"private-blob"}]},
			{"type":"agent_message","id":"amsg_2","author":"/root/reviewer","recipient":"/root","content":[{"type":"encrypted_content","encrypted_content":"only-private"}]},
			{"type":"custom_tool_call","call_id":"call_async","name":"exec","input":"sleep 5"},
			{"type":"custom_tool_call_output","call_id":"call_async","output":"running"},
			{"type":"custom_tool_call_output","call_id":"call_async","name":"exec","output":"finished"},
			{"role":"user","content":"next?"}
		]}`
	_, wire, err := Translate([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	chat, err := decodeObject(wire)
	if err != nil {
		t.Fatal(err)
	}
	messages := chat["messages"].([]any)
	if len(messages) != 7 {
		t.Fatalf("expected 7 messages, got %d: %s", len(messages), wire)
	}
	if messages[0].(object)["role"] != "user" || messages[0].(object)["content"] != "keep building" {
		t.Fatalf("bad goal_objective translation: %#v", messages[0])
	}
	if messages[1].(object)["role"] != "user" || messages[1].(object)["content"] != "<codex_delegation>hi</codex_delegation>" {
		t.Fatalf("bad send_message_to_thread translation: %#v", messages[1])
	}
	if messages[2].(object)["role"] != "user" || messages[2].(object)["content"] != "Sender: /root/reviewer" {
		t.Fatalf("bad agent_message translation: %#v", messages[2])
	}
	if messages[3].(object)["role"] != "assistant" {
		t.Fatalf("expected assistant tool call at index 3: %#v", messages[3])
	}
	if messages[4].(object)["role"] != "tool" || messages[4].(object)["tool_call_id"] != "call_async" || messages[4].(object)["content"] != "running" {
		t.Fatalf("bad paired tool output at index 4: %#v", messages[4])
	}
	if messages[5].(object)["role"] != "user" || messages[5].(object)["content"] != "finished" {
		t.Fatalf("bad late async tool output at index 5: %#v", messages[5])
	}
	if messages[6].(object)["role"] != "user" || messages[6].(object)["content"] != "next?" {
		t.Fatalf("bad trailing user message at index 6: %#v", messages[6])
	}
	if bytes.Contains(wire, []byte("private-blob")) || bytes.Contains(wire, []byte("only-private")) {
		t.Fatalf("encrypted_content leaked into Chat wire request: %s", wire)
	}

	// A genuinely malformed tool output with neither call_id nor name is still rejected.
	if _, _, err := Translate([]byte(`{"model":"chat-model","input":[{"type":"function_call_output","output":"orphan"}]}`)); err == nil {
		t.Fatal("expected missing call_id and name to fail")
	}
}
