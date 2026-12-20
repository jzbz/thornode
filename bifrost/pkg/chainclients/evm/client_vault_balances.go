package evm

import (
	"math/big"

	evm "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// vaultBalanceSource reads vault balances for solvency through this client's
// token manager: in batches of at most the configured solvency batch size,
// then alone with GetBalance for any read a batch did not answer.
func (c *EVMClient) vaultBalanceSource() evm.VaultBalanceSource {
	batchSize := c.cfg.BlockScanner.SolvencyReadBatchSize()
	tokens := c.evmScanner.tokenManager
	return evm.VaultBalanceSource{
		Batch: func(reads []evm.BalanceRead, height *big.Int) []*big.Int {
			return tokens.BatchBalances(reads, height, batchSize)
		},
		Read: func(read evm.BalanceRead, height *big.Int) (*big.Int, error) {
			return c.GetBalance(read.Addr, read.Token, height, read.Router)
		},
		TokenAddr: c.getTokenAddressFromAsset,
		Convert:   tokens.ConvertAmount,
		Logger:    c.logger,
	}
}

// vaultBalanceQuery asks for the vault's balance of each of its assets on
// this chain.
func (c *EVMClient) vaultBalanceQuery(vault types.Vault) evm.VaultBalanceQuery {
	return evm.VaultBalanceQuery{
		Addr:   c.GetAddress(vault.PubKey),
		Router: c.getSmartContractAddr(vault.PubKey).String(),
		Assets: evm.VaultAssets(vault, c.cfg.ChainID),
	}
}

// GetVaultAccounts reads every asset of every vault at height, all together,
// for the solvency reporter (see evm.VaultBalanceSource.VaultAccounts).
func (c *EVMClient) GetVaultAccounts(vaults types.Vaults, height *big.Int) ([]common.Account, []error) {
	queries := make([]evm.VaultBalanceQuery, len(vaults))
	for i, vault := range vaults {
		queries[i] = c.vaultBalanceQuery(vault)
	}
	return c.vaultBalanceSource().VaultAccounts(queries, height)
}
