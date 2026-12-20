package utxo

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcjson"

	"gitlab.com/thorchain/thornode/v3/common"
)

// getBlockVerboseTxs fetches a block with verbosity 2. For ZEC it also returns
// the zatoshis the block's coinbase moved into the shielded pools, which the
// btcjson types drop. Like rpc.GetBlockVerboseTxs, the block is never nil.
func (c *Client) getBlockVerboseTxs(hash string) (*btcjson.GetBlockVerboseTxResult, int64, error) {
	if !c.cfg.ChainID.Equals(common.ZECChain) {
		block, err := c.rpc.GetBlockVerboseTxs(hash)
		return block, 0, err
	}
	var raw json.RawMessage
	if err := c.rpc.Call(&raw, "getblock", hash, 2); err != nil {
		return &btcjson.GetBlockVerboseTxResult{}, 0, err
	}
	var block btcjson.GetBlockVerboseTxResult
	if err := json.Unmarshal(raw, &block); err != nil {
		return &btcjson.GetBlockVerboseTxResult{}, 0, err
	}
	shielded, err := zecCoinbaseShieldedValue(raw)
	if err != nil {
		// Counting only the transparent outputs, as before, can only require
		// more confirmations, never fewer.
		c.log.Warn().Err(err).Str("hash", hash).Msg("fail to read ZEC coinbase shielded value, counting transparent outputs only")
		shielded = 0
	}
	return &block, shielded, nil
}

// zecMaxMoneyZat is Zcash's 21M ZEC supply cap in zatoshis.
const zecMaxMoneyZat = 21_000_000 * 100_000_000

// zecShieldedPool is the part of a Zebra verbose transaction's Orchard or
// Ironwood bundle that confirmation counting reads.
type zecShieldedPool struct {
	ValueBalanceZat int64 `json:"valueBalanceZat"`
}

// zecCoinbaseShieldedValue returns the zatoshis that a ZEC block's coinbase
// moves into the Sapling, Orchard and Ironwood pools, from a getblock
// verbosity-2 result.
//
// Since NU7 some pools pay the miner share into Ironwood, so the coinbase's
// only transparent output is the funding stream, about 8% of the subsidy.
// Counting the transparent outputs alone then requires 11x the confirmations
// that the same inbound needs in any other block, up to MaxConfirmations-ZEC.
//
// A coinbase cannot spend shielded notes, so each value balance is zero or
// negative, and its negation is paid out like a transparent output. A missing
// bundle counts as zero.
func zecCoinbaseShieldedValue(raw json.RawMessage) (int64, error) {
	var block struct {
		Tx []struct {
			Txid string `json:"txid"`
			Vin  []struct {
				Coinbase string `json:"coinbase"`
			} `json:"vin"`
			ValueBalanceZat int64            `json:"valueBalanceZat"` // Sapling
			Orchard         *zecShieldedPool `json:"orchard"`
			Ironwood        *zecShieldedPool `json:"ironwood"`
		} `json:"tx"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return 0, fmt.Errorf("fail to decode ZEC block: %w", err)
	}
	for _, tx := range block.Tx {
		if len(tx.Vin) != 1 || tx.Vin[0].Coinbase == "" {
			continue
		}
		balances := []int64{tx.ValueBalanceZat}
		for _, pool := range []*zecShieldedPool{tx.Orchard, tx.Ironwood} {
			if pool != nil {
				balances = append(balances, pool.ValueBalanceZat)
			}
		}
		var shielded int64
		for _, balance := range balances {
			if balance > 0 || balance < -zecMaxMoneyZat {
				return 0, fmt.Errorf("ZEC coinbase %s has an invalid shielded value balance %d", tx.Txid, balance)
			}
			shielded -= balance
		}
		return shielded, nil
	}
	return 0, errors.New("fail to find the ZEC coinbase tx")
}
