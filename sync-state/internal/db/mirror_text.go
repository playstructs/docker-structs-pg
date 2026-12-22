package db

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// PostgreSQL text and JSONB reject U+0000. ICS-20 memos, remote addresses,
// results and error strings are controlled by a counterparty. Preserve their
// bytes (and escape literal marker prefixes) without changing ordinary text
// or the JSON structure used by archive queries.
const mirrorPrefix = "!structs:base64!"

func MirrorText(value string) string {
	if !strings.ContainsRune(value, 0) && !strings.HasPrefix(value, mirrorPrefix) {
		return value
	}
	return mirrorPrefix + base64.StdEncoding.EncodeToString([]byte(value))
}

func RestoreMirrorText(value string) string {
	if encoded, ok := strings.CutPrefix(value, mirrorPrefix); ok {
		if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			return string(raw)
		}
	}
	return value
}

func mirrorJSON(raw json.RawMessage, restore bool) json.RawMessage {
	if !bytes.Contains(raw, []byte(`\u0000`)) && !bytes.Contains(raw, []byte(mirrorPrefix)) {
		return raw
	}
	convert := MirrorText
	if restore {
		convert = RestoreMirrorText
	}
	// Only exceptional payloads incur a decode. Keep exact numeric values.
	var data any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&data); err != nil {
		return raw // let PostgreSQL reject invalid JSON as before
	}
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case string:
			return convert(v)
		case map[string]any:
			out := make(map[string]any, len(v))
			for key, child := range v {
				out[convert(key)] = walk(child)
			}
			return out
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		}
		return v
	}
	out, _ := json.Marshal(walk(data))
	return out
}
