package evm

import (
	"fmt"
	"math/big"
	"sort"

	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// singleReadConcurrency caps how many balance reads a batch did not answer
// are made alone at once.
const singleReadConcurrency = 8

// VaultBalanceQuery asks for one vault's balance of each of Assets.
type VaultBalanceQuery struct {
	Addr   string
	Router string
	Assets []common.Asset
}

// VaultAssets returns the vault's assets on chain, without duplicates, sorted
// by name. Solvency reports read exactly these, so every node signs the same
// asset set.
func VaultAssets(vault ttypes.Vault, chain common.Chain) []common.Asset {
	assets := make([]common.Asset, 0, len(vault.Coins))
	seen := make(map[string]struct{}, len(vault.Coins))
	for _, coin := range vault.Coins {
		if !coin.Asset.Chain.Equals(chain) {
			continue
		}
		key := coin.Asset.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		assets = append(assets, coin.Asset)
	}
	sort.Slice(assets, func(i, j int) bool {
		return assets[i].String() < assets[j].String()
	})
	return assets
}

// VaultBalanceSource is how an EVM-family client reads vault balances for
// solvency: in batches, then alone for any read a batch did not answer.
type VaultBalanceSource struct {
	// Batch makes reads in JSON-RPC batches. An entry is nil when no batch
	// answered it (see BalanceBatcher.BatchBalances).
	Batch func(reads []BalanceRead, height *big.Int) []*big.Int
	// Read makes one read alone. It is called concurrently.
	Read      func(read BalanceRead, height *big.Int) (*big.Int, error)
	TokenAddr func(asset common.Asset) string
	Convert   func(token string, balance *big.Int) cosmos.Uint
	Logger    zerolog.Logger
}

// ReadVaultCoins reads every query's assets at height and returns the coins
// of each vault, aligned with queries.
//
// A solvency report reads every asset of every vault, so reading them one
// call at a time costs one round trip per asset. All the reads go out
// together in batches instead. Any read a batch does not answer is made alone,
// at most singleReadConcurrency at a time, and one that fails there is logged
// and left out of its vault's coins.
func (s VaultBalanceSource) ReadVaultCoins(queries []VaultBalanceQuery, height *big.Int) []common.Coins {
	var reads []BalanceRead
	for _, q := range queries {
		for _, asset := range q.Assets {
			reads = append(reads, BalanceRead{Addr: q.Addr, Token: s.TokenAddr(asset), Router: q.Router})
		}
	}
	balances := s.Batch(reads, height)

	var g errgroup.Group
	g.SetLimit(singleReadConcurrency)
	for k := range reads {
		if balances[k] != nil {
			continue
		}
		g.Go(func() error {
			balance, err := s.Read(reads[k], height)
			if err != nil {
				s.Logger.Err(err).Str("token", reads[k].Token).Msg("fail to get balance for token")
				return nil
			}
			balances[k] = balance
			return nil
		})
	}
	_ = g.Wait()

	out := make([]common.Coins, len(queries))
	k := 0
	for i, q := range queries {
		coins := make(common.Coins, 0, len(q.Assets))
		for _, asset := range q.Assets {
			read, balance := reads[k], balances[k]
			k++
			if balance == nil {
				continue
			}
			coins = append(coins, common.NewCoin(asset, s.Convert(read.Token, balance)))
		}
		out[i] = coins
	}
	return out
}

// VaultAccounts reads every query's assets at height (see ReadVaultCoins) and
// returns an account per query, with the errors aligned with queries.
// Solvency compares coins only, so no nonce is read. A vault with any asset
// left unread gets an error: a missing asset would read as a zero balance and
// report the vault insolvent.
func (s VaultBalanceSource) VaultAccounts(queries []VaultBalanceQuery, height *big.Int) ([]common.Account, []error) {
	vaultCoins := s.ReadVaultCoins(queries, height)
	accounts := make([]common.Account, len(queries))
	readErrs := make([]error, len(queries))
	for i, q := range queries {
		if missing := len(q.Assets) - len(vaultCoins[i]); missing > 0 {
			readErrs[i] = fmt.Errorf("fail to read %d of %d balances of vault %s", missing, len(q.Assets), q.Addr)
			continue
		}
		accounts[i] = common.NewAccount(0, 0, vaultCoins[i], false)
	}
	return accounts, readErrs
}
