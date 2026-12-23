package gitops

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Check names before Unmarshal can overwrite or merge conflicting fields.
func validMAASJSON(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if !utf8.Valid(body) || !readMAASValue(dec, 128) {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

func readMAASValue(dec *json.Decoder, remainingDepth int) bool {
	token, err := dec.Token()
	if err != nil {
		return false
	}
	open, container := token.(json.Delim)
	if !container {
		return true
	}
	if remainingDepth == 0 {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		if open == '{' {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return false
			}
			name = strings.Map(foldMAASFieldRune, name)
			if seen[name] {
				return false
			}
			seen[name] = true
		}
		if !readMAASValue(dec, remainingDepth-1) {
			return false
		}
	}
	_, err = dec.Token() // Decoder checks that the closing delimiter matches.
	return err == nil
}

// Use the smallest rune in each simple-fold class to match encoding/json's
// case-insensitive struct field lookup, including K/k/K and S/s/ſ.
func foldMAASFieldRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}
