package x1cdispatch

import (
	"bytes"
	"encoding/json"
	"strings"
)

// LensNoticeOnly reports whether hms is exactly a list of the one entry 0C00-0100-0001-0004, the X1C lens notice: the
// only HMS entry a reviewed dispatch tolerates. The entry must have the keys attr and code once each and no others,
// both written as these plain JSON integers. Any other list, including one that repeats the notice, reports false.
// Callers must also check the firmware, the printer state and a numeric zero print_error.
func LensNoticeOnly(hms json.RawMessage) bool {
	if !json.Valid(hms) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(hms))
	decoder.UseNumber()
	next := func() json.Token {
		token, err := decoder.Token()
		if err != nil {
			return nil
		}
		return token
	}
	if next() != json.Delim('[') || next() != json.Delim('{') {
		return false
	}
	want := map[string]json.Number{"attr": "201326848", "code": "65540"}
	for range 2 {
		key, _ := next().(string)
		number, ok := want[key]
		if !ok || next() != number {
			return false
		}
		delete(want, key)
	}
	return next() == json.Delim('}') && next() == json.Delim(']')
}

// UnambiguousReport requires ASCII keys in a report envelope and its print object. They must all differ even
// ignoring case. Otherwise encoding/json silently drops or merges one of two statements, such as two hms lists.
func UnambiguousReport(frame []byte) bool {
	if !json.Valid(frame) {
		return false
	}
	envelope, ok := distinctMembers(frame)
	if !ok {
		return false
	}
	_, ok = distinctMembers(envelope["print"])
	return ok
}

// distinctMembers returns the members of one JSON object, or false if two of its keys are equal ignoring case.
func distinctMembers(raw []byte) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	members := make(map[string]json.RawMessage)
	seen := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || decoder.Decode(&value) != nil {
			return nil, false
		}
		// Keep this linear in the report size. Non-ASCII keys could fold to ASCII aliases such as a long s.
		if strings.IndexFunc(key, func(r rune) bool { return r > 127 }) >= 0 {
			return nil, false
		}
		folded := strings.ToLower(key)
		if seen[folded] {
			return nil, false
		}
		seen[folded] = true
		members[key] = value
	}
	return members, true
}
