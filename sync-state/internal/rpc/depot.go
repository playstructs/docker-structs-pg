package rpc

import (
	"context"
	"fmt"
	"net/url"
)

// FleetDepotSkipped reads the keeper's explicit migration exception. The
// paginated depot query does not distinguish a skip from an incomplete page.
// Use one exact key, never /subspace (its iterator reads the latest state).
func (c *Client) FleetDepotSkipped(ctx context.Context, guild string, height int64) error {
	key := "FleetDepot/skipped/" + guild
	path := fmt.Sprintf("/abci_query?path=%s&height=%d&data=0x%X", url.QueryEscape(`"/store/structs/key"`), height, key)
	var result struct {
		Response struct {
			Code   uint32
			Height int64 `json:"height,string"`
			Key    []byte
			Value  []byte
		}
	}
	if err := c.get(ctx, path, height, &result); err != nil {
		return err
	}
	r := result.Response
	if r.Code != 0 || r.Height != height || string(r.Key) != key || len(r.Value) != 1 || r.Value[0] != 1 {
		return fmt.Errorf("no confirmed depot migration skip for %s at height %d", guild, height)
	}
	return nil
}
