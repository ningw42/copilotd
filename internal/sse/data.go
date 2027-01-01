package sse

import "bytes"

// Data returns an independent copy of the joined data-field values. It removes
// at most one space after each "data:" prefix and joins repeated values with a
// newline. The bool distinguishes an absent data field from an empty one.
func (f Frame) Data() ([]byte, bool) {
	var payload []byte
	var present bool
	for line := range bytes.Lines(f.raw) {
		if value, ok := dataValue(trimLineEnding(line)); ok {
			if present {
				payload = append(payload, '\n')
			}
			payload = append(payload, value...)
			present = true
		}
	}
	return payload, present
}

// hasSingleDataValue tests the complete terminal event without decoding a chunk.
func (f Frame) hasSingleDataValue(want string) bool {
	if !bytes.Contains(f.raw, []byte(want)) {
		return false
	}
	found := false
	for line := range bytes.Lines(f.raw) {
		line = trimLineEnding(line)
		// A bare data field has an empty value; alone or joined to another
		// field, it cannot match the nonempty single-line terminal value.
		if string(line) == "data" {
			return false
		}
		if value, ok := dataValue(line); ok {
			if found || string(value) != want {
				return false
			}
			found = true
		}
	}
	return found
}

func trimLineEnding(line []byte) []byte {
	return bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
}

// dataValue skips the data: prefix and at most one optional space.
func dataValue(line []byte) ([]byte, bool) {
	value, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return nil, false
	}
	return bytes.TrimPrefix(value, []byte(" ")), true
}
