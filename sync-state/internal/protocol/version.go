package protocol

const TestnetChainID = "structstestnet-111"

// The coordinated testnet release boundary. Other networks must add their
// verified boundary before relying on height-based required-field checks.
const V022TestnetHeight int64 = 3353000

func V022Active(chainID string, height int64) bool {
	return chainID == TestnetChainID && height >= V022TestnetHeight
}

// Proposal 10. Use the height being applied, including upgrade pre-block
// events. The RPC tip and the last committed database cursor may differ.
const V024TestnetHeight int64 = 4796000

func V024Active(chainID string, height int64) bool {
	return chainID == TestnetChainID && height >= V024TestnetHeight
}
