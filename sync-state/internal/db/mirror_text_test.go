package db

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestMirrorTextAndJSON(t *testing.T) {
	for _, text := range []string{"normal", "🔎\x00", "\\u0000", mirrorPrefix + "YWJj", "\x00\x00"} {
		if got := RestoreMirrorText(MirrorText(text)); got != text {
			t.Fatalf("round trip = %q want %q", got, text)
		}
	}
	raw := json.RawMessage(`{"callbacks":[{"ack":"prefix\u0000tail","memo":"\\u0000","amount":18446744073709551616}],"key\u0000":"!structs:base64!YWJj"}`)
	stored := mirrorJSON(raw, false)
	if !json.Valid(stored) || bytes.Contains(stored, []byte("prefix\\u0000")) {
		t.Fatal(string(stored))
	}
	var got, want map[string]json.RawMessage
	if err := json.Unmarshal(mirrorJSON(stored, true), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if string(got["key\x00"]) != string(want["key\x00"]) || !bytes.Contains(got["callbacks"], []byte("18446744073709551616")) {
		t.Fatal(string(mirrorJSON(stored, true)))
	}
}
