package events

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func TestGridOrphanReceipts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block BlockContext
		value string
	}{
		{"genesis", BlockContext{
			ChainID: protocol.TestnetChainID, Height: 1,
			BlockHash: "42D10A3B589218FE043F5EE26FB9ACE9032FAF8F0D5D3BEBEB15E7BA34F63EEF",
			Phase:     rpc.BeginBlock, TxIndex: -1, MsgIndex: -1, EventIndex: 1179,
		}, "840000"},
		{"pruned", BlockContext{
			ChainID: protocol.TestnetChainID, Height: 867678,
			BlockHash: "C52A5967418561A2CDF54FA2075F1F623DB70A843FDF8EA6EA5A3E67A7C0A9B7",
			Phase:     rpc.PreBlock, TxIndex: -1, MsgIndex: -1, EventIndex: 2,
		}, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := func(b BlockContext, raw string) error {
				t.Helper()
				b.Buf = buffers.New()
				// Neither a recognized orphan nor a malformed warning should
				// touch SQL or append a capacity sample.
				err := (gridHandler{}).Handle(context.Background(), nil, b, json.RawMessage(raw))
				if len(b.Buf.StatCapacity) != 0 {
					t.Fatal("wrote capacity for an ownerless key")
				}
				return err
			}
			want := `{"attributeId":"2-","value":"` + tc.value + `"}`
			for _, raw := range []string{want, `{"value": "` + tc.value + `", "attributeId": "2-"}`} {
				if err := call(tc.block, raw); err != nil {
					t.Fatalf("receipt %s: %v", raw, err)
				}
			}
			for name, change := range map[string]func(*BlockContext){
				"chain":  func(b *BlockContext) { b.ChainID = "other" },
				"height": func(b *BlockContext) { b.Height++ },
				"future": func(b *BlockContext) { b.Height = protocol.V024TestnetHeight },
				"hash":   func(b *BlockContext) { b.BlockHash = "0" + b.BlockHash[1:] },
				"phase":  func(b *BlockContext) { b.Phase = rpc.EndBlock },
				"tx":     func(b *BlockContext) { b.TxIndex = 0 },
				"msg":    func(b *BlockContext) { b.MsgIndex = 0 },
				"event":  func(b *BlockContext) { b.EventIndex++ },
			} {
				b := tc.block
				change(&b)
				if err := call(b, want); !errors.Is(err, ErrSkipWithWarn) {
					t.Errorf("%s mismatch: expected warning, got %v", name, err)
				}
			}
			for _, raw := range []string{
				`{"attributeId":"3-","value":"` + tc.value + `"}`,
				`{"attributeId":"2-","value":"1"}`,
				`{"attributeId":"2-"}`,
				`{"attributeId":"2-","value":"` + tc.value + `","extra":true}`,
				`{"attributeId":"2-","value":"1","value":"` + tc.value + `"}`,
			} {
				if err := call(tc.block, raw); !errors.Is(err, ErrSkipWithWarn) {
					t.Errorf("payload %s: expected warning, got %v", raw, err)
				}
			}
		})
	}
}
