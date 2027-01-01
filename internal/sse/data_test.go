package sse_test

import (
	"testing"

	"github.com/ningw42/copilotd/internal/sse"
)

func TestFrameDataPresenceAndExistingFieldGrammar(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		want    string
		present bool
	}{
		{name: "zero frame"},
		{name: "metadata only", raw: ": keepalive\r\nretry: 1000\r\n\r\n"},
		{name: "empty field", raw: "data:\n\n", present: true},
		{name: "empty spaced field", raw: "data: \r\n\r\n", present: true},
		{name: "repeated empty fields", raw: "data:\ndata: \n\n", want: "\n", present: true},
		{name: "spaces and tabs", raw: "data:  first\ndata:\tsecond\ndata:third\n\n", want: " first\n\tsecond\nthird", present: true},
		{name: "unrecognized field spellings", raw: " data: ignored\nData: ignored\ndata\ndata : ignored\n\n"},
		{name: "unterminated field", raw: "data: last", want: "last", present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, present := sse.NewFrame("", []byte(tc.raw)).Data()
			if string(payload) != tc.want || present != tc.present {
				t.Fatalf("Data() = (%q, %t), want (%q, %t)", payload, present, tc.want, tc.present)
			}
		})
	}
}

func TestFrameDataReturnsIndependentBytes(t *testing.T) {
	raw := []byte("data: original\n\n")
	frame := sse.NewFrame("", raw)
	payload, present := frame.Data()
	if !present || string(payload) != "original" {
		t.Fatalf("Data() = (%q, %t), want original", payload, present)
	}
	payload[0] = 'O'
	if string(raw) != "data: original\n\n" {
		t.Fatal("changing extracted data mutated Raw")
	}
	raw[6] = 'X'
	if string(payload) != "Original" {
		t.Fatal("changing Raw mutated extracted data")
	}
}

func TestFrameDataJoinsFieldsAndRemovesOnlyOneSpace(t *testing.T) {
	const raw = ": metadata\r\nevent: response.completed\r\ndata: {\r\ndata:  \"type\":\"response.completed\"}\r\nid: opaque\r\n\r\n"
	frame := sse.NewFrame("advisory", []byte(raw))

	payload, present := frame.Data()

	if !present || string(payload) != "{\n \"type\":\"response.completed\"}" {
		t.Fatalf("Data() = (%q, %t), want joined payload with one remaining space", payload, present)
	}
}

func FuzzFrameDataPreservesInput(f *testing.F) {
	f.Add("data: one\n\n")
	f.Add(": metadata\r\ndata:first\r\nid: between\r\ndata: second\r\n\r\n")
	f.Add("data: unterminated")
	f.Add(": no data\n\n")
	f.Fuzz(func(t *testing.T, raw string) {
		input := []byte(raw)
		payload, _ := sse.NewFrame("advisory", input).Data()
		if len(payload) > 0 {
			payload[0] ^= 0xff
		}
		if string(input) != raw {
			t.Fatal("extracted payload aliases input")
		}
	})
}
