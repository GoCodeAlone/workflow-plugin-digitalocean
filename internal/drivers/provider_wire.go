package drivers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const ProviderWireBodyLimit = 1 << 20

// ReadBoundedJSONObject reads and closes exactly one bounded JSON object.
// All malformed, incomplete, oversized or aliased evidence is refused
// without including any provider content in the failure.
func ReadBoundedJSONObject(body io.ReadCloser, limit int64) ([]byte, bool) {
	if body == nil || limit <= 0 || limit > ProviderWireBodyLimit {
		if body != nil {
			_ = body.Close()
		}
		return nil, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(body, limit+1))
	closeErr := body.Close()
	if readErr != nil || closeErr != nil || int64(len(raw)) > limit || !ValidStrictJSONObject(raw) {
		return nil, false
	}
	return raw, true
}

// ValidStrictJSONObject rejects non-object top levels, duplicate names
// under encoding/json's Unicode fold, invalid UTF-8 and trailing documents.
func ValidStrictJSONObject(body []byte) bool {
	if !utf8.Valid(body) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') || !wireJSONContainer(dec, '{', 0) {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
}

// Match encoding/json's Unicode case-fold equivalence without quadratic
// comparisons over an attacker-controlled object.
func foldWireKey(name string) string {
	var b strings.Builder
	for _, r := range name {
		minimum := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < minimum {
				minimum = next
			}
		}
		b.WriteRune(minimum)
	}
	return b.String()
}

func wireJSONContainer(dec *json.Decoder, kind json.Delim, depth int) bool {
	if depth >= 64 {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		if kind == '{' {
			key, err := dec.Token()
			name, ok := key.(string)
			folded := foldWireKey(name)
			if err != nil || !ok || seen[folded] {
				return false
			}
			seen[folded] = true
		}
		value, err := dec.Token()
		if err != nil {
			return false
		}
		if child, ok := value.(json.Delim); ok {
			if (child != '{' && child != '[') || !wireJSONContainer(dec, child, depth+1) {
				return false
			}
		}
	}
	end, err := dec.Token()
	return err == nil && ((kind == '{' && end == json.Delim('}')) || (kind == '[' && end == json.Delim(']')))
}
