package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
)

func TestChatModelPickerOptIn(t *testing.T) {
	body := []byte(`{"data":[
		{"id":"native","name":"Native","vendor":"Vendor","model_picker_enabled":true,"supported_endpoints":["/responses","/chat/completions"]},
		{"id":"chat-one","name":"Chat One","vendor":"Vendor","model_picker_enabled":true,"supported_endpoints":["/chat/completions"],"capabilities":{"limits":{"max_prompt_tokens":12000,"max_context_window_tokens":15000},"supports":{"reasoning_effort":["low","medium","xhigh","medium"],"vision":true}}},
		{"id":"hidden","model_picker_enabled":false,"supported_endpoints":["/chat/completions"]},
		{"id":"wrong-route","model_picker_enabled":true,"supported_endpoints":["/v1/messages"]},
		{"id":"unconfigured","model_picker_enabled":true,"supported_endpoints":["/chat/completions"]}
	]}`)
	descriptors := RenderDescriptors{Codex: CodexDescriptor{Models: pinnedCodexModels(t, "native"), RenderConfig: CodexRenderConfig{AutoReviewModel: "native"}}}
	get := func(path string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		Handler(discardHandlerLogger(), endpoint.OpenAICatalog(), descriptors, stubSource{status: 200, body: body}, nil)(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 200 {
			t.Fatalf("catalog status %d: %s", w.Code, w.Body.Bytes())
		}
		return w.Body.Bytes()
	}
	const picker = "/openai/v1/models?client_version=0.173.0"
	before := decodeRenderedCodex(t, get(picker))
	providerBefore := get("/openai/v1/models")
	if len(before) != 1 {
		t.Fatalf("unexpected native models: %v", renderedSlugs(t, before))
	}
	descriptors.Codex.ChatModels = map[string]bool{"native": true, "chat-one": true, "hidden": true, "wrong-route": true, "missing": true}
	after := decodeRenderedCodex(t, get(picker))
	if got := renderedSlugs(t, after); !reflect.DeepEqual(got, []string{"native", "chat-one"}) {
		t.Fatalf("picker slugs %v", got)
	}
	if !reflect.DeepEqual(before[0], after[0]) {
		t.Fatal("native model metadata changed")
	}
	if !bytes.Equal(providerBefore, get("/openai/v1/models")) {
		t.Fatal("provider-shaped catalog changed")
	}
	bridge := after[1]
	raw, err := json.Marshal(bridge)
	if err != nil {
		t.Fatal(err)
	}
	if err = validateCodexModel(1, raw, bridge); err != nil {
		t.Fatal(err)
	}
	var model struct {
		Display    string                `json:"display_name"`
		Visibility string                `json:"visibility"`
		Default    string                `json:"default_reasoning_level"`
		Levels     []codexReasoningLevel `json:"supported_reasoning_levels"`
		Context    int                   `json:"context_window"`
		MaxContext int                   `json:"max_context_window"`
		Modes      []string              `json:"input_modalities"`
		Reviewer   string                `json:"auto_review_model_override"`
		Messages   codexModelMessages    `json:"model_messages"`
	}
	if err = json.Unmarshal(raw, &model); err != nil {
		t.Fatal(err)
	}
	if model.Display != "Chat One" || model.Visibility != "list" || model.Default != "medium" || len(model.Levels) != 3 || model.Levels[2].Effort != "xhigh" || model.Context != 12000 || model.MaxContext != 15000 || model.Reviewer != "native" || !reflect.DeepEqual(model.Modes, []string{"text", "image"}) {
		t.Fatalf("wrong picker metadata for %s", bridge["slug"])
	}
	if model.Messages.InstructionsTemplate == nil || fmt.Sprintf("%x", sha256.Sum256([]byte(*model.Messages.InstructionsTemplate))) != "ac8ae107a0d72fe3476b430afb161ea4e67da2e446d778aefc44828160559807" {
		t.Fatal("missing generic Codex instructions")
	}
	descriptors.Codex.Models = nil
	if !bytes.Equal(providerBefore, get(picker)) {
		t.Fatal("disabled Codex catalog advertised its picker-only row")
	}
}

func TestChatPickerHandlesMissingCapabilities(t *testing.T) {
	fields, err := chatPickerEntry(Model{ID: "by-id"})
	if err != nil {
		t.Fatal(err)
	}
	if string(fields["display_name"]) != `"by-id"` || string(fields["supported_reasoning_levels"]) != "[]" ||
		fields["default_reasoning_level"] != nil || fields["context_window"] != nil || fields["max_context_window"] != nil ||
		string(fields["input_modalities"]) != `["text"]` || string(fields["prefer_websockets"]) != "false" || string(fields["use_responses_lite"]) != "false" {
		t.Fatal("unreported capabilities or an unsupported transport were advertised")
	}
}
