package chatbridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ningw42/copilotd/internal/sse"
)

type chatCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}
type message struct {
	Content string     `json:"content"`
	Calls   []chatCall `json:"tool_calls"`
}
type chunk struct {
	Model   string `json:"model"`
	Created int64  `json:"created"`
	Choices []struct {
		Index   int     `json:"index"`
		Delta   message `json:"delta"`
		Message message `json:"message"`
		Finish  string  `json:"finish_reason"`
	} `json:"choices"`
	Usage map[string]json.RawMessage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type outputItem struct {
	id, kind, callID, wireName string
	tool                       tool
	value                      strings.Builder
	index                      int
	added                      bool
}

type Stream struct {
	request           *Request
	id, model, finish string
	created           int64
	sequence          int
	started, buffered bool
	remaining         int64
	items             []*outputItem
	text              *outputItem
	calls             map[int]*outputItem
	usage             object
	frames            []sse.Frame
}

func (r *Request) NewStream(limit int64) *Stream {
	return &Stream{request: r, id: "resp_" + uuid.NewString(), model: r.model, created: time.Now().Unix(), remaining: limit, calls: make(map[int]*outputItem)}
}

func (s *Stream) emit(kind string, data object) {
	if s.buffered {
		return
	}
	data["type"] = kind
	data["sequence_number"] = s.sequence
	s.sequence++
	payload, _ := json.Marshal(data)
	wire := append([]byte("event: "+kind+"\ndata: "), payload...)
	s.frames = append(s.frames, sse.Frame{Type: kind, Raw: append(wire, '\n', '\n')})
}

func (s *Stream) envelope(status string, output []object) object {
	return object{"id": s.id, "object": "response", "model": s.model, "created_at": s.created, "status": status, "output": output, "error": nil, "incomplete_details": nil, "usage": s.usage}
}

func (s *Stream) start() {
	if !s.started {
		s.started = true
		for _, kind := range []string{"response.created", "response.in_progress"} {
			s.emit(kind, object{"response": s.envelope("in_progress", []object{})})
		}
	}
}

func textPart(text string) object {
	return object{"type": "output_text", "text": text, "annotations": []any{}}
}

func (p *outputItem) render(done bool) object {
	item := object{"id": p.id, "type": p.kind, "status": "in_progress"}
	if done {
		item["status"] = "completed"
	}
	switch p.kind {
	case "message":
		item["role"] = "assistant"
		item["content"] = []object{}
		if done {
			item["content"] = []object{textPart(p.value.String())}
		}
	default:
		item["call_id"], item["name"] = p.callID, p.tool.name
		if p.tool.namespace != "" {
			item["namespace"] = p.tool.namespace
		}
		field := "arguments"
		if p.tool.custom {
			field = "input"
		}
		item[field] = ""
		if done {
			item[field] = p.value.String()
		}
	}
	return item
}

func (s *Stream) add(p *outputItem) {
	p.added = true
	s.emit("response.output_item.added", object{"output_index": p.index, "item": p.render(false)})
}

func (s *Stream) newItem(kind, prefix string) *outputItem {
	p := &outputItem{id: prefix + uuid.NewString(), kind: kind, index: len(s.items)}
	s.items = append(s.items, p)
	return p
}

func (s *Stream) accept(c *chunk, buffered bool) error {
	if c.Error != nil {
		return errors.New("Copilot returned a Chat stream error: " + c.Error.Message)
	}
	if !s.started {
		if c.Model != "" {
			s.model = c.Model
		}
		if c.Created > 0 {
			s.created = c.Created
		}
		s.start()
	}
	if c.Usage != nil {
		s.usage = object{}
		for from, to := range map[string]string{"prompt_tokens": "input_tokens", "completion_tokens": "output_tokens", "total_tokens": "total_tokens", "prompt_tokens_details": "input_tokens_details", "completion_tokens_details": "output_tokens_details"} {
			if v, ok := c.Usage[from]; ok {
				s.usage[to] = v
			}
		}
	}
	if len(c.Choices) == 0 {
		return nil
	} // A separate usage-only chunk is valid.
	if len(c.Choices) != 1 || c.Choices[0].Index != 0 {
		return errors.New("invalid Chat choice index")
	}
	choice := c.Choices[0]
	delta := choice.Delta
	if buffered {
		delta = choice.Message
	}
	if delta.Content != "" {
		if s.text == nil {
			s.text = s.newItem("message", "msg_")
			s.add(s.text)
			s.emit("response.content_part.added", object{"item_id": s.text.id, "output_index": s.text.index, "content_index": 0, "part": textPart("")})
		}
		s.text.value.WriteString(delta.Content)
		s.emit("response.output_text.delta", object{"item_id": s.text.id, "output_index": s.text.index, "content_index": 0, "delta": delta.Content})
	}
	for i, call := range delta.Calls {
		if buffered {
			call.Index = i
		}
		if err := s.acceptCall(call); err != nil {
			return err
		}
	}
	if choice.Finish != "" {
		s.finish = choice.Finish
	}
	return nil
}

func (s *Stream) acceptCall(call chatCall) error {
	if call.Index < 0 {
		return errors.New("invalid Chat tool index")
	}
	p := s.calls[call.Index]
	if p == nil {
		p = s.newItem("function_call", "fc_")
		s.calls[call.Index] = p
	}
	if call.ID != "" {
		if p.callID != "" && p.callID != call.ID {
			return errors.New("Chat tool call changed ID")
		}
		p.callID = call.ID
	}
	if !p.added {
		p.wireName += call.Function.Name
	} else if call.Function.Name != "" && call.Function.Name != p.wireName {
		return errors.New("Chat tool name changed after arguments started")
	}
	p.value.WriteString(call.Function.Arguments)
	if p.added {
		if call.Function.Arguments != "" {
			s.argumentsDelta(p, call.Function.Arguments)
		}
		return nil
	}
	desc, ok := s.request.tools[p.wireName]
	if !ok || p.callID == "" || desc.custom {
		return nil
	}
	if call.Function.Arguments == "" {
		return nil
	}
	// A name fragment can itself be a declared tool. In that case the
	// terminal disambiguates it without committing an irreversible wrong name.
	for name := range s.request.tools {
		if name != p.wireName && strings.HasPrefix(name, p.wireName) {
			return nil
		}
	}
	p.tool = desc
	s.add(p)
	s.argumentsDelta(p, p.value.String())
	return nil
}

func (s *Stream) argumentsDelta(p *outputItem, delta string) {
	s.emit("response.function_call_arguments.delta", object{"item_id": p.id, "output_index": p.index, "delta": delta})
}

// Validate the whole group before emitting a done event for any parallel call.
func (s *Stream) resolveCalls(completed bool) error {
	ids := make(map[string]bool, len(s.calls))
	for _, p := range s.calls {
		desc, ok := s.request.tools[p.wireName]
		if !ok || p.callID == "" || ids[p.callID] {
			return errors.New("unknown, incomplete or duplicate Chat tool call")
		}
		ids[p.callID] = true
		p.tool = desc
		if !desc.custom {
			continue
		}
		p.kind = "custom_tool_call"
		var args struct {
			Input *string `json:"input"`
		}
		err := json.Unmarshal([]byte(p.value.String()), &args)
		p.value.Reset()
		if err != nil || args.Input == nil {
			if completed {
				return errors.New("invalid custom tool input from Chat")
			}
			continue
		}
		p.value.WriteString(*args.Input)
	}
	return nil
}

func (s *Stream) complete() (object, error) {
	status := "completed"
	var incomplete object
	switch s.finish {
	case "stop", "tool_calls":
	case "length", "content_filter":
		status = "incomplete"
		reason := s.finish
		if reason == "length" {
			reason = "max_output_tokens"
		}
		incomplete = object{"reason": reason}
	default:
		return nil, errors.New("Chat completion has no supported finish reason")
	}
	if err := s.resolveCalls(status == "completed"); err != nil {
		return nil, err
	}
	output := make([]object, 0, len(s.items))
	for _, p := range s.items {
		switch p.kind {
		case "message":
			s.emit("response.output_text.done", object{"item_id": p.id, "output_index": p.index, "content_index": 0, "text": p.value.String()})
			s.emit("response.content_part.done", object{"item_id": p.id, "output_index": p.index, "content_index": 0, "part": textPart(p.value.String())})
		case "function_call", "custom_tool_call":
			if status == "incomplete" {
				// A partial tool request is evidence in the terminal response,
				// but must never trigger execution as a completed output item.
				item := p.render(true)
				item["status"] = status
				output = append(output, item)
				continue
			}
			if p.tool.custom {
				s.add(p)
				s.emit("response.custom_tool_call_input.delta", object{"item_id": p.id, "output_index": p.index, "delta": p.value.String()})
				s.emit("response.custom_tool_call_input.done", object{"item_id": p.id, "output_index": p.index, "input": p.value.String()})
			} else {
				if !p.added {
					s.add(p)
					s.argumentsDelta(p, p.value.String())
				}
				s.emit("response.function_call_arguments.done", object{"item_id": p.id, "output_index": p.index, "name": p.tool.name, "arguments": p.value.String()})
			}
		}
		item := p.render(true)
		item["status"] = status
		output = append(output, item)
		s.emit("response.output_item.done", object{"output_index": p.index, "item": item})
	}
	response := s.envelope(status, output)
	if incomplete != nil {
		response["incomplete_details"] = incomplete
	}
	s.emit("response."+status, object{"response": response})
	return response, nil
}

func (s *Stream) fail(err error) {
	s.emit("error", object{"code": "upstream_error", "message": err.Error(), "param": nil})
}

// Transform receives complete upstream Chat frames. Only [DONE] may commit a
// successful turn. The SSE pump owns cancellation, idle timeouts and truncation.
func (s *Stream) Transform(_ context.Context, frame sse.Frame) []sse.Frame {
	s.frames = nil
	data, ok := frame.Data()
	if !ok {
		return nil
	}
	if string(data) == "[DONE]" {
		if _, err := s.complete(); err != nil {
			s.fail(err)
		}
	} else {
		var c chunk
		switch {
		case json.Unmarshal(data, &c) != nil:
			s.fail(errors.New("invalid Chat stream chunk"))
		default:
			// Limit retained output throughout the stream, including item overhead.
			cost := int64(0)
			for _, ch := range c.Choices {
				d := ch.Delta
				cost += int64(len(d.Content))
				for _, tc := range d.Calls {
					cost += int64(len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments))
					if s.calls[tc.Index] == nil {
						cost += 128
					}
				}
			}
			s.remaining -= cost
			if s.remaining < 0 {
				s.fail(errors.New("Chat response exceeds the configured translation limit"))
			} else if err := s.accept(&c, false); err != nil {
				s.fail(err)
			}
		}
	}
	return s.frames
}

func (s *Stream) Finalize(context.Context) []sse.Frame { return nil }

// Buffered converts the single completed Chat choice using the same output
// item and usage mapping as a streamed turn.
func (r *Request) Buffered(body []byte) ([]byte, error) {
	var c chunk
	if json.Unmarshal(body, &c) != nil {
		return nil, errors.New("invalid Chat completion JSON")
	}
	s := r.NewStream(int64(len(body)))
	s.buffered = true
	if err := s.accept(&c, true); err != nil {
		return nil, err
	}
	out, err := s.complete()
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}
