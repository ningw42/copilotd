// Package sse contains the frame-aware, payload-opaque streaming engine.
package sse

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
)

// Frame is one SSE event: its identified type and the exact bytes to re-emit
// downstream, including the terminating blank line. Type is the non-empty event
// name, the configured JSON fallback, or "message". Data-only frames always have
// type "message"; their terminal event is recognized from the wire, not Type.
type Frame struct {
	Type string
	raw  []byte
}

// NewFrame pairs an advisory type with the original event bytes. The caller
// retains ownership of raw and must not change it while the frame is in use.
func NewFrame(eventType string, raw []byte) Frame {
	return Frame{Type: eventType, raw: raw}
}

// Reader splits an upstream byte stream into SSE frames.
type Reader struct {
	source        *bufio.Reader
	onFallback    func()
	fallbackField string
	dataOnly      bool
}

// NewReader returns a frame reader over source. onFallback is called exactly
// once whenever an absent or empty event line sends classification down the
// data.type fallback path, even when data is absent or invalid; nil is a no-op.
func NewReader(source io.Reader, onFallback func()) *Reader {
	return &Reader{source: bufio.NewReader(source), onFallback: onFallback}
}

// Read returns the next complete SSE frame. A frame is complete only once its
// terminating blank line has been read.
func (r *Reader) Read() (Frame, error) {
	var raw []byte
	for {
		line, err := r.source.ReadBytes('\n')
		raw = append(raw, line...)
		if err != nil {
			return Frame{}, err
		}
		if bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n")) {
			if r.dataOnly {
				return NewFrame("message", raw), nil
			}
			typeName := eventType(raw)
			if typeName == "" {
				if r.onFallback != nil {
					r.onFallback()
				}
				typeName = dataType(raw, r.fallbackField)
				if typeName == "" {
					typeName = "message"
				}
			}
			return NewFrame(typeName, raw), nil
		}
	}
}

func eventType(raw []byte) string {
	var eventType string
	for len(raw) > 0 {
		end := bytes.IndexByte(raw, '\n')
		if end < 0 {
			end = len(raw)
		}
		line := bytes.TrimSuffix(raw[:end], []byte("\r"))
		// A bare field has an empty value, so a final "event" resets the name.
		field, value, _ := bytes.Cut(line, []byte(":"))
		if string(field) == "event" {
			eventType = string(bytes.TrimPrefix(value, []byte(" ")))
		}
		if end == len(raw) {
			break
		}
		raw = raw[end+1:]
	}
	return eventType
}

func dataType(raw []byte, field string) string {
	payload, present := (Frame{raw: raw}).Data()
	if !present {
		return ""
	}
	if field == "" || field == "type" {
		// Preserve NewReader's original JSON decoding (including field casing
		// and duplicate keys) for existing named-event dialects.
		var data struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(payload, &data) != nil {
			return ""
		}
		return data.Type
	}
	var data map[string]json.RawMessage
	var name string
	if json.Unmarshal(payload, &data) != nil || json.Unmarshal(data[field], &name) != nil {
		return ""
	}
	return name
}
