package thorchain

import (
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

// TestFinalQuorumMemolessDustKeepsDebitThroughErrataAndReinclusion: like
// TestErrataKeepsMemolessDustDebitAfterNonFinalQuorum, but the dust payment's
// first quorum is FINAL, where GetTx returns &voter.Tx. The recovered memo must
// not persist there: errata would then credit the principal back, and a later
// re-inclusion of the same signed tx (FinalisedHeight already set) would not
// debit it again, leaving the vault overstated.
func TestFinalQuorumMemolessDustKeepsDebitThroughErrataAndReinclusion(t *testing.T) {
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
	from, err := vaultPubKey.GetAddress(common.ETHChain)
	require.NoError(t, err)
	dust := common.NewCoin(common.ETHAsset, common.ETHChain.DustThreshold())
	gas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(10000))}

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

	mkTx := func(height int64) common.ObservedTx {
		return common.NewObservedTx(common.Tx{
			ID:          txID,
			Chain:       common.ETHChain,
			FromAddress: from,
			ToAddress:   to,
			Coins:       common.Coins{dust},
			Gas:         gas,
			Memo:        "",
		}, height, vaultPubKey, height)
	}

	// FINAL observation of the payment (block 100, finalises at 100)
	final := mkTx(100)
	require.True(t, final.IsFinal())
	require.True(t, isCancelOrApprovalTx(final))
	_, isDust := scheduledDustPayment(ctx, mgr, final)
	require.True(t, isDust, "setup: the observation must match the scheduled memoless dust item")

	before, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	ethBefore := before.GetCoin(common.ETHAsset).Amount
	gasAmt := gas[0].Amount
	want := common.SafeSub(ethBefore, dust.Amount.Add(gasAmt))

	handler := NewInternalHandler(mgr)
	observe := func(c cosmos.Context, obs common.ObservedTx) {
		for _, na := range nas[:3] {
			signers := []cosmos.AccAddress{na.NodeAddress}
			voter, vErr := ensureVaultAndGetTxOutVoter(c, k, obs.ObservedPubKey, txID, signers, 0)
			require.NoError(t, vErr)
			voter, isQuorum := processTxOutAttestation(c, mgr, voter, nas, obs, na.NodeAddress, true)
			require.NoError(t, handleObservedTxOutQuorum(c, mgr, na.NodeAddress, nas, handler, obs, voter, signers, isQuorum))
		}
	}
	observe(ctx, final)

	voter, err := k.GetObservedTxOutVoter(ctx, txID)
	require.NoError(t, err)
	require.Equal(t, int64(100), voter.FinalisedHeight, "setup: final consensus should have formed")

	afterQuorum, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	require.True(t, afterQuorum.GetCoin(common.ETHAsset).Amount.Equal(want),
		"setup: the dust payment should debit principal and gas; got %s want %s",
		afterQuorum.GetCoin(common.ETHAsset).Amount, want)

	require.Equal(t, "", voter.Tx.Tx.Memo, "the stored consensus tx keeps the empty on-chain memo")

	// the transfer is orphaned: errata credits nothing back
	_, errataErr := processErrataOutboundTx(ctx, k, mgr.EventMgr(), &common.ErrataTx{Id: txID, Chain: common.ETHChain})
	require.ErrorContains(t, errataErr, "memo can't be empty")
	afterErrata, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	require.True(t, afterErrata.GetCoin(common.ETHAsset).Amount.Equal(want), "errata must keep the debit")

	// the same signed tx is later re-included in another block
	ctx2 := ctx.WithBlockHeight(105)
	observe(ctx2, mkTx(103))

	afterReinclusion, err := k.GetVault(ctx2, vaultPubKey)
	require.NoError(t, err)
	got := afterReinclusion.GetCoin(common.ETHAsset).Amount
	require.True(t, got.Equal(want),
		"the vault must be debited exactly once (principal %s + gas %s): got %s want %s",
		dust.Amount, gasAmt, got, want)
}

// A memoless ETH outbound of exactly DustThreshold pays a scheduled memoless
// item. The sign-time observation (gas = the signer's gas limit) reaches FINAL
// quorum first, so the vault is debited the gas limit. Every validator then
// observes the receipt: same tx, same empty on-chain memo, lower actual gas. A
// supermajority agrees on the lower gas, so the vault must be credited the
// difference. The correction compares memos, so voter.Tx must keep the empty
// on-chain memo rather than the recovered OriginalMemo.
func TestMemolessDustPaymentGasCorrection(t *testing.T) {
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
	from, err := vaultPubKey.GetAddress(common.ETHChain)
	require.NoError(t, err)
	to := GetRandomETHAddress()
	dust := common.NewCoin(common.ETHAsset, common.ETHChain.DustThreshold())
	gasLimit := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(960000))}
	actualGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(420000))}

	// a scheduled memoless item of exactly DustThreshold to the recipient
	inHash := GetRandomTxHash()
	originalMemo := "REFUND:" + inHash.String()
	txOut := NewTxOut(100)
	txOut.TxArray = append(txOut.TxArray, TxOutItem{
		Chain:        common.ETHChain,
		ToAddress:    to,
		VaultPubKey:  vaultPubKey,
		Coin:         dust,
		Memo:         "",
		OriginalMemo: originalMemo,
		InHash:       inHash,
		MaxGas:       gasLimit,
	})
	require.NoError(t, k.SetTxOut(ctx, txOut))

	mkObs := func(gas common.Gas) common.ObservedTx {
		return common.NewObservedTx(common.Tx{
			ID:          txID,
			Chain:       common.ETHChain,
			FromAddress: from,
			ToAddress:   to,
			Coins:       common.Coins{dust},
			Gas:         gas,
			Memo:        "",
		}, 100, vaultPubKey, 100)
	}

	signTime := mkObs(gasLimit)
	require.True(t, signTime.IsFinal())
	require.True(t, isCancelOrApprovalTx(signTime))
	_, isDust := scheduledDustPayment(ctx, mgr, signTime)
	require.True(t, isDust, "setup: the observation must match the scheduled memoless dust item")

	handler := NewInternalHandler(mgr)
	observe := func(obs common.ObservedTx, signer NodeAccount) {
		signers := []cosmos.AccAddress{signer.NodeAddress}
		voter, vErr := ensureVaultAndGetTxOutVoter(ctx, k, obs.ObservedPubKey, txID, signers, 0)
		require.NoError(t, vErr)
		voter, isQuorum := processTxOutAttestation(ctx, mgr, voter, nas, obs, signer.NodeAddress, true)
		require.NoError(t, handleObservedTxOutQuorum(ctx, mgr, signer.NodeAddress, nas, handler, obs, voter, signers, isQuorum))
	}

	// phase 1: the sign-time observation (gas limit) reaches FINAL quorum
	for _, na := range nas[:3] {
		observe(signTime, na)
	}
	voter, err := k.GetObservedTxOutVoter(ctx, txID)
	require.NoError(t, err)
	require.Equal(t, int64(100), voter.FinalisedHeight, "setup: final consensus should have formed")
	require.True(t, voter.Tx.Tx.Gas.Equals(gasLimit), "setup: consensus gas is the gas limit")
	require.Equal(t, "", voter.Tx.Tx.Memo, "voter.Tx keeps the empty on-chain memo")

	afterQuorum, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	ethAfterQuorum := afterQuorum.GetCoin(common.ETHAsset).Amount

	// phase 2: every validator observes the receipt with the actual (lower) gas
	ctx = ctx.WithBlockHeight(101)
	receipt := mkObs(actualGas)
	for _, na := range nas {
		observe(receipt, na)
	}

	voter, err = k.GetObservedTxOutVoter(ctx, txID)
	require.NoError(t, err)
	afterReceipt, err := k.GetVault(ctx, vaultPubKey)
	require.NoError(t, err)
	ethAfterReceipt := afterReceipt.GetCoin(common.ETHAsset).Amount

	wantCredit := gasLimit[0].Amount.Sub(actualGas[0].Amount)
	require.True(t, ethAfterReceipt.Equal(ethAfterQuorum.Add(wantCredit)),
		"a supermajority agreed on lower actual gas, so the vault is credited the difference; "+
			"memo %q, vault ETH %s, want %s (credit %s); consensus gas %s",
		voter.Tx.Tx.Memo, ethAfterReceipt, ethAfterQuorum.Add(wantCredit), wantCredit, common.Coins(voter.Tx.Tx.Gas).String())
}
