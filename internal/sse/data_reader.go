package sse

import (
	"bufio"
	"bytes"
	"io"
)

// dataReader classifies data-only frames as either the exact terminal sentinel
// or "message". Unlike named-event streams they need no data.type fallback.
// Keep the original framing, including an optional BOM and CR, LF or CRLF.
// CR-only framing does not need lookahead into the next frame to flush.
type dataReader struct {
	source           *bufio.Reader
	sentinel         string
	started, afterCR bool
}

func newDataReader(source io.Reader, sentinel string) *dataReader {
	return &dataReader{source: bufio.NewReader(source), sentinel: sentinel}
}

func (r *dataReader) Read() (Frame, error) {
	var raw []byte
	start := 0
	seenData, terminal := false, false
	var crlf bool // line ending immediately before the blank line
	for {
		b, err := r.source.ReadByte()
		if err != nil {
			return Frame{}, err
		}
		raw = append(raw, b)
		if r.afterCR {
			r.afterCR = false
			if b == '\n' {
				crlf = true
				start = len(raw)
				continue
			}
		}
		if b != '\n' && b != '\r' {
			continue
		}
		line := raw[start : len(raw)-1]
		start = len(raw)
		r.afterCR = b == '\r'
		if !r.started {
			line = bytes.TrimPrefix(line, []byte("\uFEFF"))
			r.started = true
		}
		if len(line) == 0 {
			// For CRLF framing, consume LF even if the pair straddles two
			// reads. For bare CR framing do not wait for a new frame to arrive.
			if r.afterCR && (crlf || r.source.Buffered() > 0) {
				if next, err := r.source.Peek(1); err == nil && next[0] == '\n' {
					_, _ = r.source.Discard(1)
					raw = append(raw, '\n')
					r.afterCR = false
				}
			}
			kind := "message"
			if terminal {
				kind = r.sentinel
			}
			return Frame{Raw: raw, Type: kind}, nil
		}
		crlf = false
		// Repeated fields join with a newline; even a bare "data" (empty
		// value) prevents the assembled payload matching a single-line sentinel.
		field, value, _ := bytes.Cut(line, []byte(":"))
		if string(field) == "data" {
			terminal = !seenData && string(bytes.TrimPrefix(value, []byte(" "))) == r.sentinel
			seenData = true
		}
	}
}
