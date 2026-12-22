package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestV024FleetDepotSkip(t *testing.T) {
	const h = int64(4796000)
	const key = "FleetDepot/skipped/0-9"
	for _, tc := range []struct {
		name   string
		key    string
		height int64
		value  []byte
		code   uint32
		ok     bool
	}{
		{"confirmed", key, h, []byte{1}, 0, true},
		{"ordinary missing", key, h, nil, 0, false},
		{"wrong guild", key + "1", h, []byte{1}, 0, false},
		{"wrong block", key, h + 1, []byte{1}, 0, false},
		{"wrong marker", key, h, []byte{0}, 0, false},
		{"query error", key, h, []byte{1}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/abci_query" || q.Get("path") != `"/store/structs/key"` || q.Get("height") != "4796000" || q.Get("data") != fmt.Sprintf("0x%X", key) {
					http.Error(w, "wrong query", 400)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"response": map[string]any{
					"height": fmt.Sprint(tc.height), "value": tc.value, "key": []byte(tc.key), "code": tc.code,
				}}})
			}))
			defer server.Close()
			client := NewClient([]string{server.URL}, time.Second, 1)
			if err := client.FleetDepotSkipped(context.Background(), "0-9", h); (err == nil) != tc.ok {
				t.Fatalf("check skip: %v", err)
			}
		})
	}
}
