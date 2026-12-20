package solana

import (
	"errors"

	. "gopkg.in/check.v1"

	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// Every read SignTx needs before it can build a SOL transaction, and fails to
// make, retains the outbound as ErrPrerequisiteUnreadable, so the signer does
// not count it as the item's own failure: nothing that fails before the build
// starts the failure clock. Each case also pins the branch by its message.
func (s *SolTestSuite) TestSignTxPrerequisiteReadsAreUnreadable(c *C) {
	target := testConsensusBlockTimeUnix - solFinalizationMarginSeconds
	noWitness := happyConsensusScenario()
	noWitness.tip = 950 // newest == selected slot: no strict upper witness yet
	tied := tiedConsensusBlockTimes(target, 950)
	nullInterior := solRPCScenario{tip: 1000, floorSlot: 1, target: target, blockTime: func(slot uint64) (int64, bool) {
		if slot == 800 { // first midpoint of [600, 1000]: no ordering, so the search errors
			return 0, false
		}
		return tied(slot)
	}}
	for _, tc := range []struct {
		name     string
		scenario solRPCScenario
		msg      string
	}{
		{"consensus blockhash not derivable", nullInterior, ".*fail to derive consensus blockhash.*"},
		{"no consensus blockhash yet", noWitness, ".*no consensus blockhash for SOL height yet.*"},
		{"history too shallow to prove expiry", shallowHistoryScenario(target), ".*no consensus blockhash for SOL height yet.*"},
		{"blockhash validity unreadable", solRPCScenario{tip: 1000, floorSlot: 1, alignSlot: 950, target: target, isBlockhashValidResp: blockhashRPCError}, ".*cannot verify SOL blockhash validity.*"},
		{"lagging backend", solRPCScenario{tip: 1000, floorSlot: 1, alignSlot: 950, target: target, isBlockhashValidResp: blockhashLagging}, ".*cannot verify SOL blockhash validity.*"},
	} {
		srv := tc.scenario.server(c)
		toAddr, err := types2.GetRandomEd25519PubKey().GetAddress(common.SOLChain)
		c.Assert(err, IsNil)
		client := &SOLClient{
			bridge:             &mockSOLThorchainBridge{},
			localPubKey:        "not-local",
			rpcClient:          newSolRPCForServer(srv),
			solScanner:         &SOLScanner{},
			tssKeyManager:      &mockSOLThorchainKeyManager{},
			signerCacheManager: newTestSignerCacheManager(c),
		}
		tx := stypes.TxOutItem{
			Chain:            common.SOLChain,
			ToAddress:        toAddr,
			VaultPubKeyEddsa: types2.GetRandomEd25519PubKey(),
			Coins:            common.Coins{common.NewCoin(common.SOLAsset, cosmos.NewUint(11047250))},
			MaxGas:           common.Gas{common.NewCoin(common.SOLAsset, cosmos.NewUint(15000))},
			GasRate:          1,
			Memo:             "MIGRATE:838",
		}
		result, _, _, err := client.SignTx(tx, keysignHeight)
		c.Check(result, IsNil, Commentf(tc.name))
		c.Check(err, ErrorMatches, tc.msg, Commentf(tc.name))
		c.Check(errors.Is(err, chainclienttypes.ErrPrerequisiteUnreadable), Equals, true, Commentf("%s: %v", tc.name, err))
		srv.Close()
	}

	// The committed durable nonce of the vault cannot be read.
	srv := strandedHistoryScenario(target).server(c)
	defer srv.Close()
	cl := s.durableTestClient(c, &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, err: errors.New("thornode unavailable")}, srv)
	_, _, _, err := cl.SignTx(durableTestTx(c, types2.GetRandomEd25519PubKey()), keysignHeight)
	c.Check(err, ErrorMatches, ".*fail to read committed durable nonce.*")
	c.Check(errors.Is(err, chainclienttypes.ErrPrerequisiteUnreadable), Equals, true)
}
