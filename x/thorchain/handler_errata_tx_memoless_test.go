package thorchain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

// TestErrataKeepsMemolessDustDebitAfterNonFinalQuorum: a memoless ETH outbound
// of exactly DustThreshold that pays a scheduled memoless item reaches NON-final
// consensus, which debits principal and gas. If the tx is then orphaned, errata
// leaves that debit in place, as for every memoless outbound: the stored memo is
// empty, so errata cannot tell what was paid. Keeping the debit errs toward the
// vault holding more than recorded; crediting it back would overstate the vault
// if the same signed tx is later re-included, since a reverted voter does not
// re-run outbound accounting.
func TestErrataKeepsMemolessDustDebitAfterNonFinalQuorum(t *testing.T) {
	ctx, mgr := setupManagerWith(t, t.TempDir, logger())
	ctx = ctx.WithBlockHeight(100)
	k := mgr.Keeper()

	nas := NodeAccounts{
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
	}
	vaultPubKey := GetRandomPubKey()
	vault := GetRandomVault()
	vault.PubKey = vaultPubKey
	vault.AddFunds(common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))})
	require.NoError(t, k.SetVault(ctx, vault))

	txID := GetRandomTxHash()
	to := GetRandomETHAddress()
	dust := common.NewCoin(common.ETHAsset, common.ETHChain.DustThreshold())
	gas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10000))}

	// a scheduled memoless item of exactly DustThreshold to the recipient
	inHash := GetRandomTxHash()
	txOut := NewTxOut(100)
	txOut.TxArray = append(txOut.TxArray, TxOutItem{
		Chain:        common.ETHChain,
		ToAddress:    to,
		VaultPubKey:  vaultPubKey,
		Coin:         dust,
		Memo:         "",
		OriginalMemo: "OUT:" + inHash.String(),
		InHash:       inHash,
		MaxGas:       gas,
	})
	require.NoError(t, k.SetTxOut(ctx, txOut))

	// the non-final observation of the payment (block 97, finalises at 100)
	vaultAddr, err := vaultPubKey.GetAddress(common.ETHChain)
	require.NoError(t, err)
	nonFinal := common.NewObservedTx(common.Tx{
		ID:          txID,
		Chain:       common.ETHChain,
		FromAddress: vaultAddr,
		ToAddress:   to,
		Coins:       common.Coins{dust},
		Gas:         gas,
		Memo:        "",
	}, 97, vaultPubKey, 100)
	require.False(t, nonFinal.IsFinal())
	require.True(t, isCancelOrApprovalTx(nonFinal))
	_, isDust := scheduledDustPayment(ctx, mgr, nonFinal)
	require.True(t, isDust, "setup: the observation must match the scheduled memoless dust item")

	before, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	ethBefore := before.GetCoin(common.ETHAsset).Amount

	handler := NewInternalHandler(mgr)
	for _, na := range nas[:3] {
		signers := []cosmos.AccAddress{na.NodeAddress}
		voter, vErr := ensureVaultAndGetTxOutVoter(ctx, k, nonFinal.ObservedPubKey, txID, signers, 0)
		require.NoError(t, vErr)
		voter, isQuorum := processTxOutAttestation(ctx, mgr, voter, nas, nonFinal, na.NodeAddress, true)
		require.NoError(t, handleObservedTxOutQuorum(ctx, mgr, na.NodeAddress, nas, handler, nonFinal, voter, signers, isQuorum))
	}
	paid, err := k.GetTxOut(ctx, 100)
	require.NoError(t, err)
	require.True(t, paid.TxArray[0].OutHash.Equals(txID), "setup: the payment settles the scheduled item")

	voter, err := k.GetObservedTxOutVoter(ctx, txID)
	require.NoError(t, err)
	require.Equal(t, int64(100), voter.Height, "setup: non-final consensus should have formed")
	require.Equal(t, int64(0), voter.FinalisedHeight, "setup: consensus must be non-final")

	afterQuorum, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	gasAmt := gas[0].Amount
	require.True(t, afterQuorum.GetCoin(common.ETHAsset).Amount.Equal(common.SafeSub(ethBefore, dust.Amount.Add(gasAmt))),
		"setup: the dust payment should debit principal and gas from the vault; got %s from %s",
		afterQuorum.GetCoin(common.ETHAsset).Amount, ethBefore)

	// the transfer is orphaned: errata credits nothing back
	_, errataErr := processErrataOutboundTx(ctx, k, mgr.EventMgr(), &common.ErrataTx{Id: txID, Chain: common.ETHChain})
	require.ErrorContains(t, errataErr, "memo can't be empty")

	afterErrata, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	require.True(t, afterErrata.GetCoin(common.ETHAsset).Amount.Equal(afterQuorum.GetCoin(common.ETHAsset).Amount),
		"errata must not credit a memoless payment back; got %s want %s",
		afterErrata.GetCoin(common.ETHAsset).Amount, afterQuorum.GetCoin(common.ETHAsset).Amount)
}

// TestErrataMemolessApprovalStaysGasOnly: an empty-memo DustThreshold tx that
// paid no scheduled item is a gas-only cancel or approval. Its principal was
// never debited, so errata must not credit it back.
func TestErrataMemolessApprovalStaysGasOnly(t *testing.T) {
	ctx, mgr := setupManagerWith(t, t.TempDir, logger())
	ctx = ctx.WithBlockHeight(100)
	k := mgr.Keeper()

	nas := NodeAccounts{
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
	}
	vault := GetRandomVault()
	vault.AddFunds(common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))})
	require.NoError(t, k.SetVault(ctx, vault))

	approvalFrom, err := vault.PubKey.GetAddress(common.ETHChain)
	require.NoError(t, err)
	txID := GetRandomTxHash()
	dust := common.NewCoin(common.ETHAsset, common.ETHChain.DustThreshold())
	gas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10000))}
	approval := common.NewObservedTx(common.Tx{
		ID:          txID,
		Chain:       common.ETHChain,
		FromAddress: approvalFrom,
		ToAddress:   GetRandomETHAddress(),
		Coins:       common.Coins{dust},
		Gas:         gas,
	}, 97, vault.PubKey, 100)
	_, isDust := scheduledDustPayment(ctx, mgr, approval)
	require.False(t, isDust, "setup: nothing is scheduled, so this is an approval")

	noop := func(cosmos.Context, cosmos.Msg) (*cosmos.Result, error) {
		return &cosmos.Result{}, nil
	}
	for _, na := range nas[:3] {
		signers := []cosmos.AccAddress{na.NodeAddress}
		voter, vErr := ensureVaultAndGetTxOutVoter(ctx, k, approval.ObservedPubKey, txID, signers, 0)
		require.NoError(t, vErr)
		voter, isQuorum := processTxOutAttestation(ctx, mgr, voter, nas, approval, na.NodeAddress, true)
		require.NoError(t, handleObservedTxOutQuorum(ctx, mgr, na.NodeAddress, nas, noop, approval, voter, signers, isQuorum))
	}
	afterQuorum, err := k.GetVault(ctx, vault.PubKey)
	require.NoError(t, err)

	_, errataErr := processErrataOutboundTx(ctx, k, mgr.EventMgr(), &common.ErrataTx{Id: txID, Chain: common.ETHChain})
	require.ErrorContains(t, errataErr, "memo can't be empty")

	afterErrata, err := k.GetVault(ctx, vault.PubKey)
	require.NoError(t, err)
	require.True(t, afterErrata.GetCoin(common.ETHAsset).Amount.Equal(afterQuorum.GetCoin(common.ETHAsset).Amount),
		"errata must not credit an approval's DustThreshold back to the vault")
}
