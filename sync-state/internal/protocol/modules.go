package protocol

import (
	"crypto/sha256"
	"strings"

	"github.com/cosmos/btcutil/bech32"
)

// ModuleAddress matches auth.NewModuleAddress with no derivation keys.
// The SDK uses the first 20 bytes of SHA-256 of the UTF-8 module name.
func ModuleAddress(name string) string {
	h := sha256.Sum256([]byte(name))
	address, err := bech32.EncodeFromBase256("structs", h[:20])
	if err != nil {
		// Both the HRP and the binary input length are constants.
		panic(err)
	}
	return address
}

// VaultAddress follows types.VaultAddress after the caller has checked the
// owner type. Players, guilds and restricted depots use the same namespace.
func VaultAddress(ownerID string) string {
	return ModuleAddress("structs/vault/" + ownerID)
}

// LocalAddress normalizes the uppercase Bech32 spelling echoed by native
// SDK receipts. Never fold mixed case, remote fields or token denominations.
func LocalAddress(address string) string {
	if (strings.HasPrefix(address, "STRUCTS1") || strings.HasPrefix(address, "STRUCTSVALOPER1")) &&
		strings.ToUpper(address) == address {
		return strings.ToLower(address)
	}
	return address
}
