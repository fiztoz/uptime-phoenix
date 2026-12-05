package handlers

import (
	"encoding/json"
	"testing"
)

// Build the request from a test label, never from a real key or credential.
func TestDecodeInspectionKey(t *testing.T) {
	body, err := json.Marshal(map[string]string{probeCleanupFieldPrivateKey: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	v, ok := decodeInspectionKey(body)
	if !ok || string(v) != t.Name() {
		t.Fatal("valid single member was refused")
	}
	prefix := string(body[:len(body)-1])
	for _, bad := range []string{"null", "{}", "[]", string(body) + "null", prefix + "," + string(body[1:]), prefix + ",\"unknown\":true}", `{"private_key":null}`, `{"PRIVATE_KEY":123}`} {
		if v, ok := decodeInspectionKey([]byte(bad)); ok || v != nil {
			t.Fatal("invalid request accepted")
		}
	}
}
