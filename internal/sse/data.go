package sse

import "bytes"

// Data returns an independent copy of the joined data-field values. It removes
// at most one space after each "data:" prefix and joins repeated values with a
// newline. The bool distinguishes an absent data field from an empty one.
func (f Frame) Data() ([]byte, bool) {
	var payload []byte
	var present bool
	for line := range bytes.Lines(f.raw) {
		line = trimLineEnding(line)
		if start, ok := dataValueStart(line); ok {
			if present {
				payload = append(payload, '\n')
			}
			payload = append(payload, line[start:]...)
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
		if start, ok := dataValueStart(line); ok {
			if found || string(line[start:]) != want {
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

// dataValueStart skips the data: prefix and at most one optional space.
func dataValueStart(line []byte) (int, bool) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return 0, false
	}
	start := len("data:")
	if start < len(line) && line[start] == ' ' {
		start++
	}
	return start, true
}
