package ethereum

import (
	"math/big"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// vaultBalanceSource reads vault balances for solvency through this client's
// RPC: in batches of at most the configured solvency batch size, then alone
// with GetBalance for any read a batch did not answer.
func (c *Client) vaultBalanceSource() evm.VaultBalanceSource {
	batcher := evm.BalanceBatcher{
		Client:   c.client,
		VaultABI: c.vaultABI,
		Timeout:  c.cfg.BlockScanner.HTTPRequestTimeout,
		// GetBalance refuses a token read without a router.
		RequireRouter: true,
		Logger:        c.logger,
	}
	batchSize := c.cfg.BlockScanner.SolvencyReadBatchSize()
	return evm.VaultBalanceSource{
		Batch: func(reads []evm.BalanceRead, height *big.Int) []*big.Int {
			return batcher.BatchBalances(reads, height, batchSize)
		},
		Read: func(read evm.BalanceRead, height *big.Int) (*big.Int, error) {
			return c.GetBalance(read.Addr, read.Token, height, read.Router)
		},
		TokenAddr: getTokenAddressFromAsset,
		Convert:   c.ethScanner.ConvertAmount,
		Logger:    c.logger,
	}
}

// vaultBalanceQuery asks for the vault's balance of each of its ETH assets.
func (c *Client) vaultBalanceQuery(vault types.Vault) evm.VaultBalanceQuery {
	return evm.VaultBalanceQuery{
		Addr:   c.GetAddress(vault.PubKey),
		Router: c.getSmartContractAddr(vault.PubKey).String(),
		Assets: evm.VaultAssets(vault, c.cfg.ChainID),
	}
}

// GetVaultAccounts reads every asset of every vault at height, all together,
// for the solvency reporter (see evm.VaultBalanceSource.VaultAccounts).
func (c *Client) GetVaultAccounts(vaults types.Vaults, height *big.Int) ([]common.Account, []error) {
	queries := make([]evm.VaultBalanceQuery, len(vaults))
	for i, vault := range vaults {
		queries[i] = c.vaultBalanceQuery(vault)
	}
	return c.vaultBalanceSource().VaultAccounts(queries, height)
}
