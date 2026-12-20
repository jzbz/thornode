package thorchain

import (
	"fmt"
	"testing"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
	. "gopkg.in/check.v1"
)

func TestSolvencyHeightTelemetryNormalizesChainLabels(t *testing.T) {
	ctx, mgr := setupBenchmarkManager(t)
	ctx = ctx.WithBlockHeight(1024)
	vault := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{common.TRONChain.String()}, nil)
	if err := mgr.Keeper().SetVault(ctx, vault); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Keeper().SetLastChainHeight(ctx, common.TRONChain, 2000); err != nil {
		t.Fatal(err)
	}
	active := NodeAccounts{
		GetRandomValidatorNode(NodeActive), GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive), GetRandomValidatorNode(NodeActive),
	}
	sink := installRecordingSink(t)
	for _, chain := range []common.Chain{common.TRONChain, "tron", "TrOn"} {
		voter := NewSolvencyVoter(GetRandomTxHash(), chain, vault.PubKey, nil, 1900)
		solvency := &common.Solvency{
			Id: voter.Id, Chain: chain, PubKey: vault.PubKey, Height: voter.Height,
		}
		for _, node := range active[:2] {
			if err := processSolvencyAttestation(ctx, mgr, &voter, node.NodeAddress, active, solvency, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := sink.gauges["thornode.solvency.last_chain_height_delta{chain=TRON}"]; got != 100 {
		t.Fatalf("expected normalized height delta of 100, got %v", got)
	}
	if got := sink.gaugesWithPrefix("thornode.solvency.last_chain_height_delta"); got != 1 {
		t.Fatalf("chain casing must share one height-delta series, got %d", got)
	}
	if got := sink.counters["thornode.solvency.height_check_total{chain=TRON,result=stale}"]; got != 3 {
		t.Fatalf("expected three stale checks in one normalized series, got %v", got)
	}
	if got := countersWithPrefix(sink, "thornode.solvency.height_check_total"); got != 1 {
		t.Fatalf("chain casing must share one height-check series, got %d", got)
	}
	if got := sink.counters["thornode.solvency.report_stale{chain=TRON}"]; got != 3 {
		t.Fatalf("existing stale-report counter must still record all three reports, got %v", got)
	}
}

type HandlerSolvencyHelpersSuite struct{}

var _ = Suite(&HandlerSolvencyHelpersSuite{})

func (s *HandlerSolvencyHelpersSuite) SetUpSuite(c *C) {
	SetupConfigForTest()
}

// setupSolvencyHelpersTest creates common test fixtures for solvency helper tests.
func setupSolvencyHelpersTest(c *C) (cosmos.Context, Manager, NodeAccounts, Vault) {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(1024)

	// 4 active nodes, consensus needs 2 (1/3 of 4 = 1.33, rounded up = 2)
	nas := NodeAccounts{
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
		GetRandomValidatorNode(NodeActive),
	}
	for _, na := range nas {
		c.Assert(mgr.Keeper().SetNodeAccount(ctx, na), IsNil)
	}

	vault := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{
		common.ETHChain.String(),
	}, nil)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))))
	c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)

	// Set up ETH pool: 1000 ETH = 10000 RUNE (1 ETH = 10 RUNE)
	ethPool := NewPool()
	ethPool.Asset = common.ETHAsset
	ethPool.BalanceAsset = cosmos.NewUint(1000 * common.One)
	ethPool.BalanceRune = cosmos.NewUint(10000 * common.One)
	ethPool.Status = PoolAvailable
	c.Assert(mgr.Keeper().SetPool(ctx, ethPool), IsNil)

	// Set RUNE price ($5/RUNE)
	mgr.Keeper().SetMimir(ctx, "DollarsPerRune", 5_00000000)

	return ctx, mgr, nas, vault
}

// bringVoterToConsensus signs a solvency voter with enough nodes to reach consensus.
func bringVoterToConsensus(voter *keeper.SolvencyVoter, nas NodeAccounts) {
	voter.Sign(nas[0].NodeAddress)
	voter.Sign(nas[1].NodeAddress)
}

func setupTRONSolvencyHelpersTest(c *C) (cosmos.Context, Manager, NodeAccounts, Vault, common.Coins) {
	ctx, mgr, nas, _ := setupSolvencyHelpersTest(c)

	usdt, err := common.NewAsset("TRON.USDT-TR7NHQJEKQXGTCI8Q8ZY4PL8OTSZGJLJ6T")
	c.Assert(err, IsNil)
	coins := common.NewCoins(
		common.NewCoin(common.TRXAsset, cosmos.NewUint(1_000_000_000)),
		common.NewCoin(usdt, cosmos.NewUint(10_000_000_000)),
	)
	vault := NewVault(ctx.BlockHeight(), ActiveVault, AsgardVault, GetRandomPubKey(), []string{
		common.TRONChain.String(),
	}, nil)
	vault.AddFunds(coins)
	c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)
	c.Assert(mgr.Keeper().SetLastChainHeight(ctx, common.TRONChain, ctx.BlockHeight()), IsNil)

	return ctx, mgr, nas, vault, coins
}

func assertSlashPoints(c *C, ctx cosmos.Context, mgr Manager, nas NodeAccounts, expected int64) {
	for _, na := range nas {
		points, err := mgr.Keeper().GetNodeAccountSlashPoints(ctx, na.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(points, Equals, expected)
	}
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_DuplicateSigner(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	// First sign succeeds
	err := processSolvencyAttestation(ctx, mgr, &voter, nas[0].NodeAddress, nas, sol, true)
	c.Assert(err, IsNil)

	// Duplicate sign with shouldSlashForDuplicate=true should slash but not error
	err = processSolvencyAttestation(ctx, mgr, &voter, nas[0].NodeAddress, nas, sol, true)
	c.Assert(err, IsNil)
	pts, err := mgr.Keeper().GetNodeAccountSlashPoints(ctx, nas[0].NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(pts > 1, Equals, true) // extra slash for duplicate
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_TRONFragmentationDoesNotSlash(c *C) {
	ctx, mgr, nas, vault, coins := setupTRONSolvencyHelpersTest(c)
	const initialSlashPoints = int64(100)
	for _, na := range nas {
		mgr.Keeper().SetNodeAccountSlashPoints(ctx, na.NodeAddress, initialSlashPoints)
	}

	// A different current-state TRC-20 balance produces a competing voter for
	// the same canonical height. Its signer must not retain a pre-consensus
	// observation penalty.
	fragmentedCoins := coins.Copy()
	fragmentedCoins[1].Amount = fragmentedCoins[1].Amount.Sub(cosmos.OneUint())
	fragmentedVoter := NewSolvencyVoter(
		GetRandomTxHash(), common.TRONChain, vault.PubKey, fragmentedCoins, ctx.BlockHeight(),
	)
	fragmented := &common.Solvency{
		Id: fragmentedVoter.Id, Chain: fragmentedVoter.Chain, PubKey: fragmentedVoter.PubKey,
		Coins: fragmentedVoter.Coins, Height: fragmentedVoter.Height,
	}
	c.Assert(processSolvencyAttestation(
		ctx, mgr, &fragmentedVoter, nas[0].NodeAddress, nas, fragmented, false,
	), IsNil)
	assertSlashPoints(c, ctx, mgr, nas, initialSlashPoints)

	// A second payload reaches the 1/3 solvency threshold. Neither its signers
	// nor the fragmented signer and other non-signers receive slash points.
	winnerVoter := NewSolvencyVoter(
		GetRandomTxHash(), common.TRONChain, vault.PubKey, coins, ctx.BlockHeight(),
	)
	winner := &common.Solvency{
		Id: winnerVoter.Id, Chain: winnerVoter.Chain, PubKey: winnerVoter.PubKey,
		Coins: winnerVoter.Coins, Height: winnerVoter.Height,
	}
	c.Assert(processSolvencyAttestation(
		ctx, mgr, &winnerVoter, nas[1].NodeAddress, nas, winner, false,
	), IsNil)
	c.Assert(processSolvencyAttestation(
		ctx, mgr, &winnerVoter, nas[2].NodeAddress, nas, winner, false,
	), IsNil)
	c.Assert(winnerVoter.ConsensusBlockHeight, Equals, ctx.BlockHeight())
	assertSlashPoints(c, ctx, mgr, nas, initialSlashPoints)

	flex := mgr.Keeper().GetConfigInt64(ctx, constants.ObservationDelayFlexibility)
	entries, err := mgr.Keeper().PopObservationTallies(ctx, ctx.BlockHeight()+flex)
	c.Assert(err, IsNil)
	c.Assert(entries, HasLen, 0)
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_TRONStaleConsensusDoesNotSlashOrAct(c *C) {
	ctx, mgr, nas, vault, coins := setupTRONSolvencyHelpersTest(c)
	const initialSlashPoints = int64(100)
	for _, na := range nas {
		mgr.Keeper().SetNodeAccountSlashPoints(ctx, na.NodeAddress, initialSlashPoints)
	}

	// Make the report both insolvent and stale. The consensus is recorded, but
	// it must neither change slash accounting nor halt TRON.
	c.Assert(mgr.Keeper().SetLastChainHeight(ctx, common.TRONChain, ctx.BlockHeight()+1), IsNil)
	reportedCoins := coins.Copy()
	reportedCoins[1].Amount = reportedCoins[1].Amount.QuoUint64(2)
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.TRONChain, vault.PubKey, reportedCoins, ctx.BlockHeight(),
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	c.Assert(processSolvencyAttestation(ctx, mgr, &voter, nas[0].NodeAddress, nas, sol, false), IsNil)
	c.Assert(processSolvencyAttestation(ctx, mgr, &voter, nas[1].NodeAddress, nas, sol, false), IsNil)
	c.Assert(voter.ConsensusBlockHeight, Equals, ctx.BlockHeight())
	assertSlashPoints(c, ctx, mgr, nas, initialSlashPoints)

	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltTRONChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(-1))
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_TRONLateSignerDoesNotReceivePhantomRefund(c *C) {
	ctx, mgr, nas, vault, coins := setupTRONSolvencyHelpersTest(c)
	const initialSlashPoints = int64(100)
	mgr.Keeper().SetNodeAccountSlashPoints(ctx, nas[2].NodeAddress, initialSlashPoints)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.TRONChain, vault.PubKey, coins, ctx.BlockHeight(),
	)
	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = ctx.BlockHeight()
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	c.Assert(processSolvencyAttestation(
		ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false,
	), IsNil)
	points, err := mgr.Keeper().GetNodeAccountSlashPoints(ctx, nas[2].NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(points, Equals, initialSlashPoints)
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_TRONDuplicateStillSlashes(c *C) {
	ctx, mgr, nas, vault, coins := setupTRONSolvencyHelpersTest(c)
	const initialSlashPoints = int64(100)
	mgr.Keeper().SetNodeAccountSlashPoints(ctx, nas[0].NodeAddress, initialSlashPoints)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.TRONChain, vault.PubKey, coins, ctx.BlockHeight(),
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	c.Assert(processSolvencyAttestation(ctx, mgr, &voter, nas[0].NodeAddress, nas, sol, true), IsNil)
	c.Assert(processSolvencyAttestation(ctx, mgr, &voter, nas[0].NodeAddress, nas, sol, true), IsNil)
	points, err := mgr.Keeper().GetNodeAccountSlashPoints(ctx, nas[0].NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(points, Equals, initialSlashPoints+1)
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_StopSolvencyCheckMimir(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Set StopSolvencyCheck to a height before current block (active stop)
	mgr.Keeper().SetMimir(ctx, "StopSolvencyCheck", ctx.BlockHeight()-1)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	// Bring to consensus
	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Even though vault is insolvent, StopSolvencyCheck prevents halting
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(-1))

	flex := mgr.Keeper().GetConfigInt64(ctx, constants.ObservationDelayFlexibility)
	entries, err := mgr.Keeper().PopObservationTallies(ctx, ctx.BlockHeight()+flex)
	c.Assert(err, IsNil)
	c.Assert(entries, HasLen, 1)
	c.Assert(entries[0].Kind, Equals, observationTallyKindSolvency)
	c.Assert(entries[0].Chain, Equals, common.ETHChain)
	c.Assert(entries[0].Ref, DeepEquals, []string{voter.Id.String()})
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_StopSolvencyCheckChainMimir(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Set chain-specific StopSolvencyCheck
	mgr.Keeper().SetMimir(ctx, "StopSolvencyCheckETH", ctx.BlockHeight()-1)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(-1))
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_HaltChainAlreadySet(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Set SolvencyHaltETHChain to current block height (already halted)
	mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", ctx.BlockHeight())

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Halt value should not have changed
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, ctx.BlockHeight())
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_HaltChainManuallyHalted(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Set SolvencyHaltETHChain to 1 (indefinite manual halt)
	mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", 1)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Should stay at 1 (manually halted)
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(1))
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_SolvencyHeightBelowLastChainHeight(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Set last chain height higher than solvency msg height
	c.Assert(mgr.Keeper().SetLastChainHeight(ctx, common.ETHChain, 2000), IsNil)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024, // lower than lastChainHeight=2000
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Should not halt because solvency height is stale
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(-1))
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_GetVaultError(c *C) {
	ctx, mgr, nas, _ := setupSolvencyHelpersTest(c)

	// Use a pubkey that has no vault stored
	unknownPK := GetRandomPubKey()
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, unknownPK,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, NotNil)
	c.Assert(err.Error(), Matches, ".*fail to get vault.*")
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_AutoUnhalt(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Chain was previously halted at block 500 (earlier than current 1024)
	mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", 500)

	// Vault has 1000 ETH, wallet also reports 1000 ETH → solvent
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Chain should be auto-unhalted (mimir set to 0)
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(0))
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_FlagsVaultInsolvent(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Vault holds 1000 ETH but wallet only reports 100 ETH → insolvent.
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Chain halted and the specific vault flagged insolvent for its chain.
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, ctx.BlockHeight())

	flag, err := mgr.Keeper().GetMimir(ctx, solvencyHaltVaultKey(vault.PubKey, common.ETHChain))
	c.Assert(err, IsNil)
	c.Assert(flag, Equals, ctx.BlockHeight())

	insolvent, err := isVaultInsolvent(ctx, mgr.Keeper(), vault)
	c.Assert(err, IsNil)
	c.Assert(insolvent, Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_ClearsVaultInsolventFlag(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Chain previously halted and vault previously flagged insolvent.
	mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", 500)
	flagVaultInsolvent(ctx.WithBlockHeight(500), mgr.Keeper(), vault.PubKey, common.ETHChain)

	// Vault has 1000 ETH and wallet also reports 1000 ETH → solvent again.
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Both the chain halt and the vault flag are cleared.
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(0))

	insolvent, err := isVaultInsolvent(ctx, mgr.Keeper(), vault)
	c.Assert(err, IsNil)
	c.Assert(insolvent, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_ClearsVaultInsolventFlagWithoutUnhaltingChain(c *C) {
	testCases := []struct {
		name             string
		halt             int64
		haltCurrentBlock bool
	}{
		{name: "halted this block", haltCurrentBlock: true},
		{name: "manual halt", halt: 1},
	}

	for _, tc := range testCases {
		ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

		expectedHalt := tc.halt
		if tc.haltCurrentBlock {
			expectedHalt = ctx.BlockHeight()
		}
		mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", expectedHalt)
		flagVaultInsolvent(ctx.WithBlockHeight(500), mgr.Keeper(), vault.PubKey, common.ETHChain)

		// Vault has 1000 ETH and wallet also reports 1000 ETH -> solvent again.
		voter := NewSolvencyVoter(
			GetRandomTxHash(), common.ETHChain, vault.PubKey,
			common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))),
			1024,
		)
		sol := &common.Solvency{
			Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
		}

		bringVoterToConsensus(&voter, nas)
		voter.ConsensusBlockHeight = 0

		err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
		c.Assert(err, IsNil, Commentf(tc.name))

		// Chain-wide halt state is preserved, but the recovered vault's exclusion
		// flag is cleared so unrelated healthy chains can elect it again.
		halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Assert(halt, Equals, expectedHalt, Commentf(tc.name))

		flag, err := mgr.Keeper().GetMimir(ctx, solvencyHaltVaultKey(vault.PubKey, common.ETHChain))
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Assert(flag, Equals, int64(0), Commentf(tc.name))

		insolvent, err := isVaultInsolvent(ctx, mgr.Keeper(), vault)
		c.Assert(err, IsNil, Commentf(tc.name))
		c.Assert(insolvent, Equals, false, Commentf(tc.name))
	}
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_DoesNotClearVaultInsolventFlagForStaleHeight(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", ctx.BlockHeight())
	flagVaultInsolvent(ctx.WithBlockHeight(500), mgr.Keeper(), vault.PubKey, common.ETHChain)
	c.Assert(mgr.Keeper().SetLastChainHeight(ctx, common.ETHChain, 2000), IsNil)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	flag, err := mgr.Keeper().GetMimir(ctx, solvencyHaltVaultKey(vault.PubKey, common.ETHChain))
	c.Assert(err, IsNil)
	c.Assert(flag, Equals, int64(500))

	insolvent, err := isVaultInsolvent(ctx, mgr.Keeper(), vault)
	c.Assert(err, IsNil)
	c.Assert(insolvent, Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_EmptyCoin(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Add an empty coin to vault
	vault.Coins = append(vault.Coins, common.NewCoin(common.BTCAsset, cosmos.ZeroUint()))
	c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)

	walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One)))

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_WalletCoinEmpty(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Wallet has no ETH at all → gap = vault amount
	walletCoins := common.Coins{}

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_PendingOutboundCoversWalletGap(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	prevHeight := ctx.BlockHeight() - 1
	txOut := NewTxOut(prevHeight)
	txOut.TxArray = []TxOutItem{
		{
			Chain:       common.ETHChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(20*common.One)),
		},
	}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)

	// Vault has 1000 ETH, wallet has 980 ETH, and the remaining 20 ETH is
	// already committed to an outstanding outbound.
	walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(980*common.One)))

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_PendingOutboundCanExceedWalletBalance(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	prevHeight := ctx.BlockHeight() - 1
	txOut := NewTxOut(prevHeight)
	txOut.TxArray = []TxOutItem{
		{
			Chain:       common.ETHChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One)),
		},
	}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)

	// The wallet can be empty without being insolvent if the full vault amount
	// is already represented by pending outbounds.
	walletCoins := common.Coins{}

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_PendingOutboundExceedsVaultBalance(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	prevHeight := ctx.BlockHeight() - 1
	txOut := NewTxOut(prevHeight)
	txOut.TxArray = []TxOutItem{
		{
			Chain:       common.ETHChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(1500*common.One)),
		},
	}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)

	// Over-scheduled pending outbounds are handled by outbound recovery and
	// should not make solvency fall back to checking the full vault balance.
	walletCoins := common.Coins{}

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_GapWithinPermittedRange(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Vault has 1000 ETH, wallet has 999.99 ETH → small gap
	walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(999_99000000)))

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_NoPoolLiquidity(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Replace ETH pool with empty pool
	ethPool := NewPool()
	ethPool.Asset = common.ETHAsset
	ethPool.BalanceAsset = cosmos.ZeroUint()
	ethPool.BalanceRune = cosmos.ZeroUint()
	ethPool.Status = PoolAvailable
	c.Assert(mgr.Keeper().SetPool(ctx, ethPool), IsNil)

	// Wallet has less ETH than vault
	walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(500*common.One)))

	// Pool has no liquidity → gap can't be valued in RUNE → treat as insolvent (conservative)
	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_WalletMoreThanVault(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Wallet has more than vault → no gap
	walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(2000*common.One)))

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_DifferentChainCoinSkipped(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Check BTC chain insolvency - vault has no BTC coins
	walletCoins := common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(100*common.One)))

	result := insolvencyCheck(ctx, mgr, vault, walletCoins, common.BTCChain)
	c.Assert(result, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestDeductVaultBlockPendingOutbound_NoMatchingVault(c *C) {
	ctx, mgr, _, _ := setupSolvencyHelpersTest(c)

	vault := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{
		common.ETHChain.String(),
	}, nil)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))))

	block := &TxOut{
		Height: 1024,
		TxArray: []TxOutItem{
			{
				Chain:       common.ETHChain,
				VaultPubKey: GetRandomPubKey(), // different vault
				Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One)),
			},
		},
	}

	signingPeriod := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	result, _ := deductVaultBlockPendingOutbound(ctx, mgr, vault, block, make(map[string]cosmos.Uint), common.ETHChain, signingPeriod, signingWindowStarts(ctx, mgr.Keeper()))
	// Balance should be unchanged since VaultPubKey doesn't match
	ethCoin := result.Coins.GetCoin(common.ETHAsset)
	c.Assert(ethCoin.Amount.Equal(cosmos.NewUint(1000*common.One)), Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestDeductVaultBlockPendingOutbound_AlreadySent(c *C) {
	ctx, mgr, _, _ := setupSolvencyHelpersTest(c)

	vault := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{
		common.ETHChain.String(),
	}, nil)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))))

	block := &TxOut{
		Height: 1024,
		TxArray: []TxOutItem{
			{
				Chain:       common.ETHChain,
				VaultPubKey: vault.PubKey,
				Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One)),
				OutHash:     GetRandomTxHash(), // already sent
			},
		},
	}

	signingPeriod := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	result, _ := deductVaultBlockPendingOutbound(ctx, mgr, vault, block, make(map[string]cosmos.Uint), common.ETHChain, signingPeriod, signingWindowStarts(ctx, mgr.Keeper()))
	// Balance should be unchanged since tx already has OutHash
	ethCoin := result.Coins.GetCoin(common.ETHAsset)
	c.Assert(ethCoin.Amount.Equal(cosmos.NewUint(1000*common.One)), Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestDeductVaultBlockPendingOutbound_WithGas(c *C) {
	ctx, mgr, _, _ := setupSolvencyHelpersTest(c)

	vault := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{
		common.ETHChain.String(),
	}, nil)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))))

	block := &TxOut{
		Height: 1024,
		TxArray: []TxOutItem{
			{
				Chain:       common.ETHChain,
				VaultPubKey: vault.PubKey,
				Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One)),
				MaxGas: common.Gas{
					common.NewCoin(common.ETHAsset, cosmos.NewUint(1*common.One)),
				},
			},
		},
	}

	signingPeriod := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	result, _ := deductVaultBlockPendingOutbound(ctx, mgr, vault, block, make(map[string]cosmos.Uint), common.ETHChain, signingPeriod, signingWindowStarts(ctx, mgr.Keeper()))
	// Should deduct both the coin amount and gas
	ethCoin := result.Coins.GetCoin(common.ETHAsset)
	expected := cosmos.NewUint(899 * common.One) // 1000 - 100 - 1
	c.Assert(ethCoin.Amount.Equal(expected), Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVault_Success(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)

	// Set a pending outbound at a height within the signing period (before current block)
	prevHeight := ctx.BlockHeight() - 1
	txOut := NewTxOut(prevHeight)
	txOut.TxArray = []TxOutItem{
		{
			Chain:       common.ETHChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(50*common.One)),
		},
	}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)

	adjusted, _, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.ETHChain)
	c.Assert(err, IsNil)
	ethCoin := adjusted.Coins.GetCoin(common.ETHAsset)
	expected := cosmos.NewUint(950 * common.One) // 1000 - 50
	c.Assert(ethCoin.Amount.Equal(expected), Equals, true)

	// Original vault coins should not be mutated
	originalETH := vault.Coins.GetCoin(common.ETHAsset)
	c.Assert(originalETH.Amount.Equal(cosmos.NewUint(1000*common.One)), Equals, true)
}

func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVaultScopesToReportedChain(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(1000*common.One))))

	prevHeight := ctx.BlockHeight() - 1
	txOut := NewTxOut(prevHeight)
	txOut.TxArray = []TxOutItem{
		{
			Chain:       common.BTCChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.BTCAsset, cosmos.NewUint(50*common.One)),
		},
		{
			Chain:       common.ETHChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(75*common.One)),
		},
	}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)

	adjusted, pending, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(adjusted.Coins.GetCoin(common.BTCAsset).Amount.Equal(cosmos.NewUint(950*common.One)), Equals, true)
	c.Assert(adjusted.Coins.GetCoin(common.ETHAsset).Amount.Equal(cosmos.NewUint(1000*common.One)), Equals, true)
	c.Assert(pending[common.BTCAsset.String()].Equal(cosmos.NewUint(50*common.One)), Equals, true)
	_, hasETHPending := pending[common.ETHAsset.String()]
	c.Assert(hasETHPending, Equals, false)
}

func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVaultRetainsExtendedEVMClasses(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	defaultSigningPeriod := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	overrideSigningPeriod := defaultSigningPeriod * 2
	mgr.Keeper().SetMimir(ctx, constants.SigningTransactionPeriod.String(), overrideSigningPeriod)
	signingPeriod := mgr.Keeper().GetConfigInt64(ctx, constants.SigningTransactionPeriod)
	c.Assert(signingPeriod, Equals, overrideSigningPeriod)
	c.Assert(signingPeriod > 0, Equals, true)
	ctx = ctx.WithBlockHeight(signingPeriod*4 + 10)
	usdc, err := common.NewAsset("ETH.USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48")
	c.Assert(err, IsNil)
	vault.AddFunds(common.NewCoins(common.NewCoin(usdc, cosmos.NewUint(1000*common.One))))

	addTxOut := func(height int64, items ...TxOutItem) {
		txOut := NewTxOut(height)
		txOut.TxArray = items
		c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
	}
	justPastStandard := ctx.BlockHeight() - signingPeriod - 1
	justInsideExtended := ctx.BlockHeight() - signingPeriod*3 + 1
	addTxOut(justPastStandard,
		TxOutItem{Chain: common.ETHChain, VaultPubKey: vault.PubKey, Coin: common.NewCoin(common.ETHAsset, cosmos.NewUint(50*common.One)), Aggregator: "0xaggregator"},
		TxOutItem{Chain: common.ETHChain, VaultPubKey: vault.PubKey, Coin: common.NewCoin(usdc, cosmos.NewUint(70*common.One))},
		TxOutItem{Chain: common.ETHChain, VaultPubKey: vault.PubKey, Coin: common.NewCoin(common.ETHAsset, cosmos.NewUint(200*common.One))},
	)
	addTxOut(justInsideExtended,
		TxOutItem{Chain: common.ETHChain, VaultPubKey: vault.PubKey, Coin: common.NewCoin(common.ETHAsset, cosmos.NewUint(50*common.One)), Aggregator: "0xaggregator"},
		TxOutItem{Chain: common.ETHChain, VaultPubKey: vault.PubKey, Coin: common.NewCoin(usdc, cosmos.NewUint(80*common.One))},
	)

	adjusted, pending, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.ETHChain)
	c.Assert(err, IsNil)
	c.Assert(adjusted.Coins.GetCoin(common.ETHAsset).Amount.Equal(cosmos.NewUint(900*common.One)), Equals, true)
	c.Assert(adjusted.Coins.GetCoin(usdc).Amount.Equal(cosmos.NewUint(850*common.One)), Equals, true)
	c.Assert(pending[common.ETHAsset.String()].Equal(cosmos.NewUint(100*common.One)), Equals, true)
	c.Assert(pending[usdc.String()].Equal(cosmos.NewUint(150*common.One)), Equals, true)
}

// A retiring vault's pending MIGRATE stays deducted for THORChain's migrate
// lifetime, not only the rolling signing window: bifrost keeps a MIGRATE that
// long, so one broadcast after the rolling window must not read as a gap.
// Only the exact migrate a PendingTxBlockHeights entry refers to counts, once,
// and nothing is deducted twice.
func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVaultCountsPendingMigrates(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	signingPeriod := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	c.Assert(signingPeriod > 0, Equals, true)
	ctx = ctx.WithBlockHeight(signingPeriod*12 + 10)
	now := ctx.BlockHeight()
	vault.AddFunds(common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(1000*common.One))))
	other := GetRandomPubKey()

	migrate := func(height int64) string { return fmt.Sprintf("MIGRATE:%d", height) }
	btc := func(amount uint64) common.Coin {
		return common.NewCoin(common.BTCAsset, cosmos.NewUint(amount*common.One))
	}
	addTxOut := func(height int64, items ...TxOutItem) {
		txOut := NewTxOut(height)
		txOut.TxArray = items
		c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
	}

	recent := now - 10                    // inside the rolling window
	old := now - signingPeriod*2          // past it, inside the migrate lifetime
	signed := now - signingPeriod*3       // observed already
	expired := now - signingPeriod*10 - 1 // past the migrate lifetime
	addTxOut(recent,
		TxOutItem{Chain: common.BTCChain, VaultPubKey: vault.PubKey, Coin: btc(10), Memo: migrate(recent)},
	)
	addTxOut(old,
		TxOutItem{Chain: common.BTCChain, VaultPubKey: vault.PubKey, Coin: btc(20), Memo: migrate(old)},
		TxOutItem{Chain: common.BTCChain, VaultPubKey: vault.PubKey, Coin: btc(5), Memo: "OUT:" + GetRandomTxHash().String()},
		TxOutItem{Chain: common.BTCChain, VaultPubKey: other, Coin: btc(7), Memo: migrate(old)},
		TxOutItem{Chain: common.ETHChain, VaultPubKey: vault.PubKey, Coin: common.NewCoin(common.ETHAsset, cosmos.NewUint(9*common.One)), Memo: migrate(old)},
	)
	addTxOut(signed,
		TxOutItem{Chain: common.BTCChain, VaultPubKey: vault.PubKey, Coin: btc(30), Memo: migrate(signed), OutHash: GetRandomTxHash()},
	)
	addTxOut(expired,
		TxOutItem{Chain: common.BTCChain, VaultPubKey: vault.PubKey, Coin: btc(40), Memo: migrate(expired)},
	)
	vault.PendingTxBlockHeights = []int64{old, recent, old, signed, expired}

	// while migration rounds run, the unmarked migrate past its lifetime still
	// nets: migrateFunds clears its marker only when it schedules the reissue
	vault.Status = RetiringVault
	adjusted, pending, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(adjusted.Coins.GetCoin(common.BTCAsset).Amount.Uint64(), Equals, uint64(930*common.One))
	c.Assert(pending[common.BTCAsset.String()].Uint64(), Equals, uint64(70*common.One))

	// with no migration rounds to clear it, it lapses at the lifetime
	mgr.Keeper().SetMimir(ctx, constants.FundMigrationInterval.String(), 0)
	adjusted, pending, err = excludePendingOutboundFromVault(ctx, mgr, vault, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(adjusted.Coins.GetCoin(common.BTCAsset).Amount.Uint64(), Equals, uint64(970*common.One))
	c.Assert(pending[common.BTCAsset.String()].Uint64(), Equals, uint64(30*common.One))
	c.Assert(vault.Coins.GetCoin(common.BTCAsset).Amount.Uint64(), Equals, uint64(1000*common.One))

	// an Active vault has no pending migrates: only the rolling window counts
	vault.Status = ActiveVault
	adjusted, _, err = excludePendingOutboundFromVault(ctx, mgr, vault, common.BTCChain)
	c.Assert(err, IsNil)
	c.Assert(adjusted.Coins.GetCoin(common.BTCAsset).Amount.Uint64(), Equals, uint64(990*common.One))
}

// The pending-migrate extension nets a TRON or SOL migrate only up to its
// ordinary period, the raw constant bifrost signs it within, so a mimir
// override that shortens the rolling scan does not shorten it. The rolling scan
// itself nets every item for its own period, as before, so a mimir above raw
// keeps it netted there. An item inside both is netted once.
func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVaultBaseWindowMigrate(c *C) {
	raw := s.rawSigningPeriod(c)
	for _, chain := range []common.Chain{common.TRONChain, common.SOLChain} {
		s.checkBaseWindowMigrateNetting(c, chain, raw)
	}
}

func (s *HandlerSolvencyHelpersSuite) checkBaseWindowMigrateNetting(c *C, chain common.Chain, raw int64) {
	asset := chain.GetGasAsset()
	for _, tc := range []struct {
		name   string
		mimir  int64 // 0: no override
		age    int64
		netted bool
	}{
		{"mimir below raw, age between the two", raw / 3, raw / 2, true},
		{"mimir below raw, age past raw", raw / 3, raw + 1, false},
		{"no mimir, age past raw", 0, raw * 2, false},
		{"no mimir, recent", 0, 10, true},
		{"mimir below raw, recent", raw / 3, 10, true},
		// a mimir above raw lengthens the rolling scan, which nets every item
		// for its own period as before; the extension adds nothing for these chains
		{"mimir above raw, age between the two", raw * 2, raw + raw/3, true},
		{"mimir above raw, inside raw", raw * 2, raw / 2, true},
		{"mimir above raw, past both", raw * 2, raw*2 + 1, false},
	} {
		ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
		if tc.mimir > 0 {
			mgr.Keeper().SetMimir(ctx, constants.SigningTransactionPeriod.String(), tc.mimir)
		}
		ctx = ctx.WithBlockHeight(raw*12 + 10)
		height := ctx.BlockHeight() - tc.age
		vault.AddFunds(common.NewCoins(common.NewCoin(asset, cosmos.NewUint(1000*common.One))))
		txOut := NewTxOut(height)
		txOut.TxArray = []TxOutItem{{
			Chain: chain, VaultPubKey: vault.PubKey,
			Coin: common.NewCoin(asset, cosmos.NewUint(20*common.One)), Memo: fmt.Sprintf("MIGRATE:%d", height),
		}}
		c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
		vault.PendingTxBlockHeights = []int64{height}
		vault.Status = RetiringVault

		adjusted, pending, err := excludePendingOutboundFromVault(ctx, mgr, vault, chain)
		c.Assert(err, IsNil, Commentf("%s: %s", chain, tc.name))
		want := uint64(1000 * common.One)
		if tc.netted {
			want -= 20 * common.One
		}
		c.Check(adjusted.Coins.GetCoin(asset).Amount.Uint64(), Equals, want, Commentf("%s: %s", chain, tc.name))
		got, ok := pending[asset.String()]
		c.Check(ok, Equals, tc.netted, Commentf("%s: %s", chain, tc.name))
		if ok {
			c.Check(got.Uint64(), Equals, uint64(20*common.One), Commentf("%s: %s", chain, tc.name))
		}
	}
}

// The pending-migrate extension measures ages in wall-clock time, as the
// rolling scan and migrateFunds do. With blocks at half the reference block
// time, a period P of reference blocks spans 2P blocks: a migrate 15P blocks
// old is 7.5P of wall-clock time, inside the 10P migrate lifetime, and stays
// netted; one 1.5P blocks old is inside the rolling window, which already
// netted it, so it is netted once; one 21P blocks old is past the lifetime. A
// TRON migrate 1.5P blocks old, under a Mimir period of P/3, is past the
// rolling scan but inside TRON's raw base window, so the extension nets it.
// Counted in plain blocks, each of these would come out the other way.
func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVaultPendingMigrateAcrossBlockTimeChange(c *C) {
	refMs := constants.ThorchainBlockTime.Milliseconds()
	migrate := func(height int64) string { return fmt.Sprintf("MIGRATE:%d", height) }

	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	raw := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	c.Assert(raw >= 30, Equals, true)
	mgr.Keeper().SetBlockTimeHistory(ctx, refMs/2, constants.BlockTimeHistory{{Height: 1, Ms: refMs / 2}})
	// no migration rounds, so a migrate past its lifetime lapses
	mgr.Keeper().SetMimir(ctx, constants.FundMigrationInterval.String(), 0)
	ctx = ctx.WithBlockHeight(raw * 25)
	now := ctx.BlockHeight()
	btc := func(amount uint64) common.Coin {
		return common.NewCoin(common.BTCAsset, cosmos.NewUint(amount*common.One))
	}
	vault.AddFunds(common.NewCoins(btc(1000)))
	inLifetime, recent, expired := now-raw*15, now-raw*3/2, now-raw*21
	for _, tc := range []struct {
		height int64
		amount uint64
	}{{inLifetime, 20}, {recent, 10}, {expired, 40}} {
		txOut := NewTxOut(tc.height)
		txOut.TxArray = []TxOutItem{{Chain: common.BTCChain, VaultPubKey: vault.PubKey, Coin: btc(tc.amount), Memo: migrate(tc.height)}}
		c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
	}
	vault.PendingTxBlockHeights = []int64{inLifetime, recent, expired}
	vault.Status = RetiringVault
	adjusted, pending, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.BTCChain)
	c.Assert(err, IsNil)
	c.Check(adjusted.Coins.GetCoin(common.BTCAsset).Amount.Uint64(), Equals, uint64(970*common.One))
	c.Check(pending[common.BTCAsset.String()].Uint64(), Equals, uint64(30*common.One))

	ctx, mgr, _, vault = setupSolvencyHelpersTest(c)
	mgr.Keeper().SetBlockTimeHistory(ctx, refMs/2, constants.BlockTimeHistory{{Height: 1, Ms: refMs / 2}})
	// no migration rounds, so a migrate past its lifetime lapses
	mgr.Keeper().SetMimir(ctx, constants.FundMigrationInterval.String(), 0)
	mgr.Keeper().SetMimir(ctx, constants.SigningTransactionPeriod.String(), raw/3)
	ctx = ctx.WithBlockHeight(raw * 25)
	height := ctx.BlockHeight() - raw*3/2
	vault.AddFunds(common.NewCoins(common.NewCoin(common.TRXAsset, cosmos.NewUint(1000*common.One))))
	txOut := NewTxOut(height)
	txOut.TxArray = []TxOutItem{{
		Chain: common.TRONChain, VaultPubKey: vault.PubKey,
		Coin: common.NewCoin(common.TRXAsset, cosmos.NewUint(20*common.One)), Memo: migrate(height),
	}}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
	vault.PendingTxBlockHeights = []int64{height}
	vault.Status = RetiringVault
	adjusted, _, err = excludePendingOutboundFromVault(ctx, mgr, vault, common.TRONChain)
	c.Assert(err, IsNil)
	c.Check(adjusted.Coins.GetCoin(common.TRXAsset).Amount.Uint64(), Equals, uint64(980*common.One))
}

// The pending-migrate extension nets for the migrate lifetime of the raw
// constant, as migrateFunds and GetPendingOutbounds use: a Mimir override that
// shortens the rolling scan does not shorten how long bifrost can still sign
// and broadcast the migrate.
func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundFromVaultMigrateLifetimeIgnoresMimir(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	raw := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	c.Assert(raw >= 30, Equals, true)
	mgr.Keeper().SetMimir(ctx, constants.SigningTransactionPeriod.String(), raw/3)
	ctx = ctx.WithBlockHeight(raw * 12)
	height := ctx.BlockHeight() - raw*5 // past ten Mimir periods, inside ten raw ones
	vault.AddFunds(common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(1000*common.One))))
	txOut := NewTxOut(height)
	txOut.TxArray = []TxOutItem{{
		Chain: common.BTCChain, VaultPubKey: vault.PubKey,
		Coin: common.NewCoin(common.BTCAsset, cosmos.NewUint(20*common.One)), Memo: fmt.Sprintf("MIGRATE:%d", height),
	}}
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
	vault.PendingTxBlockHeights = []int64{height}
	vault.Status = RetiringVault
	adjusted, _, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.BTCChain)
	c.Assert(err, IsNil)
	c.Check(adjusted.Coins.GetCoin(common.BTCAsset).Amount.Uint64(), Equals, uint64(980*common.One))
}

func (s *HandlerSolvencyHelpersSuite) rawSigningPeriod(c *C) int64 {
	_, mgr, _, _ := setupSolvencyHelpersTest(c)
	raw := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	c.Assert(raw >= 30, Equals, true)
	return raw
}

func TestMigrateKeepsBaseWindow(t *testing.T) {
	for chain, want := range map[common.Chain]bool{
		common.TRONChain: true, common.SOLChain: true, common.BTCChain: false, common.ETHChain: false, common.XMRChain: false, common.ZECChain: false,
	} {
		if got := thortypes.MigrateKeepsBaseWindow(chain); got != want {
			t.Errorf("%s: got %v want %v", chain, got, want)
		}
	}
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_InsolventButAlreadyHalted(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// Chain was previously halted at block 500 (haltChain > 0, but < blockHeight)
	mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", 500)

	// Vault has 1000 ETH, wallet only has 100 ETH → insolvent
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Halt value should be refreshed to the current block height to prevent
	// a different solvent vault from unhalting the chain prematurely.
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, ctx.BlockHeight())
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_InsolventAndUnhalted(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	// No halt set (default -1)

	// Vault has 1000 ETH, wallet only has 100 ETH → insolvent
	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0

	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Should halt the chain
	halt, err := mgr.Keeper().GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, ctx.BlockHeight())
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_ConsensusAlreadyReached(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)

	voter := NewSolvencyVoter(
		GetRandomTxHash(), common.ETHChain, vault.PubKey,
		common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))),
		1024,
	)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}

	// Mark consensus already reached
	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 100

	// Late observer within flex period should get slash points decremented
	err := processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)

	// Late observer beyond flex period
	ctx = ctx.WithBlockHeight(voter.ConsensusBlockHeight + 100)
	err = processSolvencyAttestation(ctx, mgr, &voter, nas[3].NodeAddress, nas, sol, false)
	c.Assert(err, IsNil)
}

// queuePendingOutbound adds an unsent ETH outbound of amount from the vault to the
// block at height and returns it.
func queuePendingOutbound(c *C, ctx cosmos.Context, mgr Manager, vault Vault, height int64, amount uint64) TxOutItem {
	inHash := GetRandomTxHash()
	item := TxOutItem{
		Chain:       common.ETHChain,
		ToAddress:   GetRandomETHAddress(),
		VaultPubKey: vault.PubKey,
		InHash:      inHash,
		Memo:        "OUT:" + inHash.String(),
		Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(amount*common.One)),
	}
	appendTxOutItem(c, ctx, mgr, height, item)
	return item
}

func appendTxOutItem(c *C, ctx cosmos.Context, mgr Manager, height int64, item TxOutItem) {
	txOut, err := mgr.Keeper().GetTxOut(ctx, height)
	c.Assert(err, IsNil)
	txOut.TxArray = append(txOut.TxArray, item)
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
}

// replaceOutbound marks the unsent item in the block at from as replaced and, when
// to is positive, adds its copy for vault to the block at to, as LackSigning does.
func replaceOutbound(c *C, ctx cosmos.Context, mgr Manager, item TxOutItem, from, to int64, vault common.PubKey) {
	txOut, err := mgr.Keeper().GetTxOut(ctx, from)
	c.Assert(err, IsNil)
	found := false
	for i := range txOut.TxArray {
		if txOut.TxArray[i].InHash.Equals(item.InHash) && txOut.TxArray[i].Coin.Equals(item.Coin) && txOut.TxArray[i].OutHash.IsEmpty() {
			txOut.TxArray[i].OutHash = common.BlankTxID
			found = true
			break
		}
	}
	c.Assert(found, Equals, true)
	c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
	if to > 0 {
		item.VaultPubKey = vault
		appendTxOutItem(c, ctx, mgr, to, item)
	}
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_SolvencyHaltNetsOutOnlyEarlierOutbounds(c *C) {
	// The vault books 1000 ETH and its wallet holds 900 ETH. A 150 ETH outbound is
	// queued; whether it may net out the 100 ETH gap depends on whether Bifrost could
	// have sent it before the halt stopped signing.
	testCases := []struct {
		name      string
		halt      int64 // SolvencyHaltETHChain; 0 leaves it unset
		lag       int64 // SolvencyHaltSigningLagBlocks Mimir; 0 keeps the default
		block     int64 // block holding the outbound
		insolvent bool
	}{
		{name: "not halted: nets out", block: 1010},
		{name: "halted at 1000: released after the halt, still in the wallet", halt: 1000, block: 1010, insolvent: true},
		{name: "halted at 1000: released before the halt nets out", halt: 1000, block: 999},
		{name: "halted at 1000: released within the signing lag nets out", halt: 1000, block: 1002},
		{name: "halted at 1000: released once the signing lag ends, still in the wallet", halt: 1000, block: 1003, insolvent: true},
		{name: "halted at 1000, lag set to 20 by Mimir: nets out", halt: 1000, lag: 20, block: 1010},
		{name: "halted at 1022: the signing lag hasn't passed, nets out", halt: 1022, block: 1023},
		{name: "halted manually (1), with no height: nets out", halt: 1, block: 1010},
		{name: "halt scheduled for 2000: nets out", halt: 2000, block: 1010},
	}
	for _, tc := range testCases {
		c.Logf("case: %s", tc.name)
		ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
		if tc.halt != 0 {
			mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", tc.halt)
		}
		if tc.lag != 0 {
			mgr.Keeper().SetMimir(ctx, constants.SolvencyHaltSigningLagBlocks.String(), tc.lag)
		}
		queuePendingOutbound(c, ctx, mgr, vault, tc.block, 150)

		walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(900*common.One)))
		c.Check(insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain), Equals, tc.insolvent, Commentf(tc.name))
	}
}

// A retiring vault's MIGRATE that was pending at the solvency-halt cutoff still
// nets out there, judged at the cutoff: past the rolling window then, inside the
// migrate lifetime then, though the lifetime has run out by now. Not halted, it
// still nets while migration rounds run, since migrateFunds has not reissued it,
// and lapses at the lifetime without them.
func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_SolvencyHaltNetsMigratePendingAtCutoff(c *C) {
	signingPeriod := s.rawSigningPeriod(c)
	halt := signingPeriod * 12
	cutoff := halt + 3 // SolvencyHaltSigningLagBlocks default
	migrateAt := cutoff - signingPeriod*5
	now := signingPeriod * 20
	c.Assert(now-migrateAt > signingPeriod*constants.StaleMigratePendingSigningPeriodMultiplier, Equals, true)

	testCases := []struct {
		name      string
		status    VaultStatus
		halt      int64
		noRounds  bool
		insolvent bool
	}{
		{name: "retiring, halted: the migrate pending at the cutoff nets out", status: RetiringVault, halt: halt},
		{name: "active, halted: no pending-migrate netting", status: ActiveVault, halt: halt, insolvent: true},
		{name: "retiring, not halted: not yet reissued, still nets", status: RetiringVault},
		{name: "retiring, not halted, no migration rounds: past the migrate lifetime now", status: RetiringVault, noRounds: true, insolvent: true},
	}
	for _, tc := range testCases {
		c.Logf("case: %s", tc.name)
		ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
		ctx = ctx.WithBlockHeight(now)
		if tc.halt != 0 {
			mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", tc.halt)
		}
		if tc.noRounds {
			mgr.Keeper().SetMimir(ctx, constants.FundMigrationInterval.String(), 0)
		}
		appendTxOutItem(c, ctx, mgr, migrateAt, TxOutItem{
			Chain:       common.ETHChain,
			ToAddress:   GetRandomETHAddress(),
			VaultPubKey: vault.PubKey,
			Memo:        fmt.Sprintf("MIGRATE:%d", migrateAt),
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(150*common.One)),
		})
		vault.Status = tc.status
		vault.PendingTxBlockHeights = []int64{migrateAt}

		walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(900*common.One)))
		c.Check(insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain), Equals, tc.insolvent, Commentf(tc.name))
	}
}

// markCopyObserved sets an observed hash on the copy of item in the block at height,
// as the outbound handler does once the payment is observed.
func markCopyObserved(c *C, ctx cosmos.Context, mgr Manager, item TxOutItem, height int64) {
	txOut, err := mgr.Keeper().GetTxOut(ctx, height)
	c.Assert(err, IsNil)
	for i := range txOut.TxArray {
		if txOut.TxArray[i].InHash.Equals(item.InHash) && txOut.TxArray[i].Coin.Equals(item.Coin) && txOut.TxArray[i].OutHash.IsEmpty() {
			txOut.TxArray[i].OutHash = GetRandomTxHash()
			c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
			return
		}
	}
	c.Fatalf("no unsent copy at %d", height)
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_SolvencyHaltCountsReplacedOutbounds(c *C) {
	// The chain halted at 1000, so the cutoff is 1003. LackSigning replaces an item
	// 300 blocks after its block (the signing period) and adds the copy there, so an
	// item from 710 is replaced at 1010, after the cutoff. Each vault books 1000 ETH
	// unless book says otherwise; payouts are 150 ETH. The check runs at 1024 unless
	// at says otherwise.
	testCases := []struct {
		name       string
		coalesce   int64 // RescheduleCoalesceBlocks Mimir; 0 leaves it unset
		at         int64
		setup      func(c *C, ctx cosmos.Context, mgr Manager, vault, other Vault)
		checkOther bool // check the other vault instead of this one
		book       uint64
		wallet     uint64
		insolvent  bool
	}{
		{
			name: "replaced after the cutoff, copy unsent: the original nets out",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
			},
			wallet: 850,
		},
		{
			name: "replaced before the cutoff: only the copy nets out, not the original too",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 690, 150)
				replaceOutbound(c, ctx, mgr, item, 690, 990, vault.PubKey)
			},
			wallet:    700,
			insolvent: true,
		},
		{
			name:     "copy coalesced past the cutoff: the original nets out",
			coalesce: 20,
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				// Replaced at 1001, before the cutoff, but the copy landed at 1020.
				item := queuePendingOutbound(c, ctx, mgr, vault, 701, 150)
				replaceOutbound(c, ctx, mgr, item, 701, 1020, vault.PubKey)
			},
			wallet: 850,
		},
		{
			name: "copy observed after the cutoff: already debited, so the original doesn't count again",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 703, 150)
				replaceOutbound(c, ctx, mgr, item, 703, 1003, vault.PubKey)
				markCopyObserved(c, ctx, mgr, item, 1003)
			},
			book:      850,
			wallet:    750,
			insolvent: true,
		},
		{
			name: "replaced without a copy (treasury recovery): doesn't count",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 701, 150)
				replaceOutbound(c, ctx, mgr, item, 701, 0, vault.PubKey)
			},
			wallet:    850,
			insolvent: true,
		},
		{
			name: "copy at another height (a SOL reissue): doesn't count",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1015, vault.PubKey)
			},
			wallet:    850,
			insolvent: true,
		},
		{
			name: "replaced migration: doesn't count",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := TxOutItem{
					Chain:       common.ETHChain,
					ToAddress:   GetRandomETHAddress(),
					VaultPubKey: vault.PubKey,
					InHash:      common.BlankTxID,
					Memo:        NewMigrateMemo(500).String(),
					Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(150*common.One)),
				}
				appendTxOutItem(c, ctx, mgr, 710, item)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
			},
			wallet:    850,
			insolvent: true,
		},
		{
			name: "reassigned after the cutoff: nets out for the original vault",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, other Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, other.PubKey)
			},
			wallet: 850,
		},
		{
			name: "reassigned after the cutoff: doesn't net out for the new vault",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, other Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, other.PubKey)
			},
			checkOther: true,
			wallet:     850,
			insolvent:  true,
		},
		{
			name: "another vault's replaced original doesn't count",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, _, other Vault) {
				item := queuePendingOutbound(c, ctx, mgr, other, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, other.PubKey)
			},
			wallet:    850,
			insolvent: true,
		},
		{
			name: "a sibling released after the cutoff doesn't drop the earlier payout",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				payout := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, payout, 710, 1010, vault.PubKey)
				refund := payout
				refund.ToAddress = GetRandomETHAddress()
				refund.Coin = common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))
				appendTxOutItem(c, ctx, mgr, 1005, refund)
			},
			wallet: 850,
		},
		{
			name: "a sibling released after the cutoff doesn't net out itself",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				payout := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, payout, 710, 1010, vault.PubKey)
				refund := payout
				refund.ToAddress = GetRandomETHAddress()
				refund.Coin = common.NewCoin(common.ETHAsset, cosmos.NewUint(100*common.One))
				appendTxOutItem(c, ctx, mgr, 1005, refund)
			},
			wallet:    750,
			insolvent: true,
		},
		{
			name: "replaced twice, latest copy unsent: the original nets out",
			at:   1320,
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
				replaceOutbound(c, ctx, mgr, item, 1010, 1310, vault.PubKey)
			},
			wallet: 850,
		},
		{
			name: "replaced twice, latest copy observed: doesn't count again",
			at:   1320,
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
				replaceOutbound(c, ctx, mgr, item, 1010, 1310, vault.PubKey)
				markCopyObserved(c, ctx, mgr, item, 1310)
			},
			book:      850,
			wallet:    750,
			insolvent: true,
		},
		{
			name: "two identical originals with two copies: both net out",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				appendTxOutItem(c, ctx, mgr, 710, item)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
			},
			wallet: 700,
		},
		{
			name: "two identical originals with one copy: only one nets out",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				item := queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
				appendTxOutItem(c, ctx, mgr, 710, item)
				replaceOutbound(c, ctx, mgr, item, 710, 1010, vault.PubKey)
				replaceOutbound(c, ctx, mgr, item, 710, 0, vault.PubKey)
			},
			wallet:    700,
			insolvent: true,
		},
		{
			name: "an unsent outbound within its signing period at the cutoff counts after it runs out",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				// 293 blocks old at the cutoff, 314 at the check.
				queuePendingOutbound(c, ctx, mgr, vault, 710, 150)
			},
			wallet: 850,
		},
		{
			name: "an unsent outbound past its signing period at the cutoff doesn't count",
			setup: func(c *C, ctx cosmos.Context, mgr Manager, vault, _ Vault) {
				queuePendingOutbound(c, ctx, mgr, vault, 650, 150)
			},
			wallet:    850,
			insolvent: true,
		},
	}
	for _, tc := range testCases {
		c.Logf("case: %s", tc.name)
		ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
		if tc.at != 0 {
			ctx = ctx.WithBlockHeight(tc.at)
		}
		other := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{common.ETHChain.String()}, nil)
		other.AddFunds(common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(1000*common.One))))
		c.Assert(mgr.Keeper().SetVault(ctx, other), IsNil)
		mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", 1000)
		if tc.coalesce != 0 {
			mgr.Keeper().SetMimir(ctx, constants.RescheduleCoalesceBlocks.String(), tc.coalesce)
		}
		tc.setup(c, ctx, mgr, vault, other)

		checked := vault
		if tc.checkOther {
			checked = other
		}
		if tc.book != 0 {
			checked.Coins = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(tc.book*common.One)))
		}
		walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(tc.wallet*common.One)))
		c.Check(insolvencyCheck(ctx, mgr, checked, walletCoins, common.ETHChain), Equals, tc.insolvent, Commentf(tc.name))
	}
}

// reportSolvency brings a solvency report for the vault with the wallet coins to
// consensus at ctx's height.
func reportSolvency(c *C, ctx cosmos.Context, mgr Manager, nas NodeAccounts, pubKey common.PubKey, wallet uint64, height int64) {
	coins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(wallet*common.One)))
	voter := NewSolvencyVoter(GetRandomTxHash(), common.ETHChain, pubKey, coins, height)
	sol := &common.Solvency{
		Id: voter.Id, Chain: voter.Chain, PubKey: voter.PubKey, Coins: voter.Coins, Height: voter.Height,
	}
	bringVoterToConsensus(&voter, nas)
	voter.ConsensusBlockHeight = 0
	c.Assert(processSolvencyAttestation(ctx, mgr, &voter, nas[2].NodeAddress, nas, sol, false), IsNil)
}

// The 2026-10-31 mode: a solvency halt stops Bifrost signing the chain, swaps keep
// queueing outbounds from the short vault, and once the queue exceeds the gap the
// vault nets solvent and lifts the halt with nothing paid. Each insolvent report
// moves SolvencyHaltETHChain forward, so the cutoff must come from the recorded
// start, not the current halt height.
func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_HaltBacklogDoesNotLiftHalt(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)
	k := mgr.Keeper()
	// readHalt returns the halt height and the recorded start, 0 when none is set.
	readHalt := func() (int64, int64) {
		halt, err := k.GetMimir(ctx, "SolvencyHaltETHChain")
		c.Assert(err, IsNil)
		start, err := k.GetMimir(ctx, solvencyHaltStartKey(common.ETHChain))
		c.Assert(err, IsNil)
		return halt, max(start, 0)
	}

	// The vault books 1000 ETH but its wallet holds 900 ETH: the first report halts the chain.
	reportSolvency(c, ctx.WithBlockHeight(1000), mgr, nas, vault.PubKey, 900, 100)
	halt, start := readHalt()
	c.Assert(halt, Equals, int64(1000))
	c.Assert(start, Equals, int64(0))

	// The next insolvent report refreshes the halt and records where it began.
	reportSolvency(c, ctx.WithBlockHeight(1001), mgr, nas, vault.PubKey, 900, 101)
	halt, start = readHalt()
	c.Assert(halt, Equals, int64(1001))
	c.Assert(start, Equals, int64(1000))

	// Outbounds queued after the cutoff (1003), and before the refreshed halt
	// height plus the signing lag, together exceed the 100 ETH gap. Nobody signs them.
	queuePendingOutbound(c, ctx, mgr, vault, 1004, 80)
	queuePendingOutbound(c, ctx, mgr, vault, 1006, 70)

	// The wallet is unchanged at each later report, so the vault is still short
	// and the chain stays halted. Dating the cutoff from the halt as it stood
	// before the report (1005 at the last one) would net both outbounds out and
	// lift it.
	for i, height := range []int64{1005, 1010} {
		reportSolvency(c, ctx.WithBlockHeight(height), mgr, nas, vault.PubKey, 900, 102+int64(i))
		halt, start = readHalt()
		c.Assert(halt, Equals, height)
		c.Assert(start, Equals, int64(1000))
	}

	// A report with the wallet back at 1000 ETH lifts the halt and clears the
	// recorded start.
	reportSolvency(c, ctx.WithBlockHeight(1011), mgr, nas, vault.PubKey, 1000, 104)
	halt, start = readHalt()
	c.Assert(halt, Equals, int64(0))
	c.Assert(start, Equals, int64(0))
}

func (s *HandlerSolvencyHelpersSuite) TestProcessSolvencyAttestation_ScheduledHaltDatesTheCutoff(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)
	k := mgr.Keeper()

	// A halt is scheduled for 1000. A report at 900 finds the vault 100 ETH short and
	// flags it; the halt isn't active yet, so it stays as scheduled.
	k.SetMimir(ctx, "SolvencyHaltETHChain", 1000)
	reportSolvency(c, ctx.WithBlockHeight(900), mgr, nas, vault.PubKey, 900, 100)
	halt, err := k.GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(1000))

	// Still short at 1010, the first report after the scheduled height refreshes
	// the halt and records the scheduled height as its start.
	reportSolvency(c, ctx.WithBlockHeight(1010), mgr, nas, vault.PubKey, 900, 101)
	start, err := k.GetMimir(ctx, solvencyHaltStartKey(common.ETHChain))
	c.Assert(err, IsNil)
	c.Assert(start, Equals, int64(1000))

	// The gap is covered, and a 100 ETH outbound released at 1002 was sent before
	// signing stopped. The halted scanner never observes it, so the wallet holds 900
	// ETH against the 1000 booked. The cutoff comes from the scheduled start, not the
	// refreshed halt or the earlier flag: the outbound nets out, the vault is
	// solvent, and the report lifts the halt and clears the start.
	queuePendingOutbound(c, ctx, mgr, vault, 1002, 100)
	reportSolvency(c, ctx.WithBlockHeight(1020), mgr, nas, vault.PubKey, 900, 102)
	insolvent, err := isVaultInsolvent(ctx, k, vault)
	c.Assert(err, IsNil)
	c.Assert(insolvent, Equals, false)
	halt, err = k.GetMimir(ctx, "SolvencyHaltETHChain")
	c.Assert(err, IsNil)
	c.Assert(halt, Equals, int64(0))
	start, err = k.GetMimir(ctx, solvencyHaltStartKey(common.ETHChain))
	c.Assert(err, IsNil)
	c.Assert(start, Equals, int64(0))
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_LackSigningRescheduleStillNetsOut(c *C) {
	testCases := []struct {
		name     string
		coalesce int64
		original int64 // block of the outbound, released before the halt at 1000
	}{
		{name: "copy in the current block", original: 900},
		{name: "copy coalesced into a later block, not yet reached", coalesce: 20, original: 901},
	}
	for _, tc := range testCases {
		c.Logf("case: %s", tc.name)
		ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
		if tc.coalesce != 0 {
			mgr.Keeper().SetMimir(ctx, constants.RescheduleCoalesceBlocks.String(), tc.coalesce)
		}
		signingPeriod := mgr.Keeper().GetConfigInt64(ctx, constants.SigningTransactionPeriod)

		// A 150 ETH outbound was broadcast, but its observation is held up: the
		// chain halted at 1000. The wallet holds 850 ETH against the 1000 booked.
		inHash := GetRandomTxHash()
		item := TxOutItem{
			Chain:       common.ETHChain,
			ToAddress:   GetRandomETHAddress(),
			VaultPubKey: vault.PubKey,
			InHash:      inHash,
			Memo:        "OUT:" + inHash.String(),
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(150*common.One)),
		}
		voter := NewObservedTxVoter(inHash, nil)
		voter.FinalisedHeight = tc.original
		voter.Actions = []TxOutItem{item}
		mgr.Keeper().SetObservedTxInVoter(ctx, voter)
		appendTxOutItem(c, ctx, mgr, tc.original, item)
		mgr.Keeper().SetMimir(ctx, "SolvencyHaltETHChain", 1000)

		// After the signing period LackSigning marks the original replaced and adds
		// the copy, rounded up to the coalescing interval.
		rescheduled := ctx.WithBlockHeight(tc.original + signingPeriod)
		c.Assert(mgr.Slasher().LackSigning(rescheduled, mgr), IsNil)
		copyHeight := rescheduled.BlockHeight()
		if tc.coalesce > 1 && copyHeight%tc.coalesce != 0 {
			copyHeight += tc.coalesce - copyHeight%tc.coalesce
		}
		moved, err := mgr.Keeper().GetTxOut(rescheduled, copyHeight)
		c.Assert(err, IsNil)
		c.Assert(moved.TxArray, HasLen, 1)
		c.Assert(moved.TxArray[0].InHash.Equals(inHash), Equals, true)
		original, err := mgr.Keeper().GetTxOut(rescheduled, tc.original)
		c.Assert(err, IsNil)
		c.Assert(original.TxArray[0].OutHash.Equals(common.BlankTxID), Equals, true)

		// The outbound still nets out, so the vault is not reported short.
		check := rescheduled.WithBlockHeight(rescheduled.BlockHeight() + 1)
		walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(850*common.One)))
		c.Check(insolvencyCheck(check, mgr, vault, walletCoins, common.ETHChain), Equals, false, Commentf(tc.name))
	}
}

func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_SolvencyHaltCoalescedCopyOnShortWindowChain(c *C) {
	// BTC's signing window is the plain SigningTransactionPeriod, so the original
	// of a copy coalesced past the cutoff sits before the window and is reached only
	// through the coalescing allowance.
	ctx, mgr, _, _ := setupSolvencyHelpersTest(c)
	signingPeriod := mgr.Keeper().GetConfigInt64(ctx, constants.SigningTransactionPeriod)
	c.Assert(thortypes.MaxTxOutSigningTransactionPeriodForChain(common.BTCChain, signingPeriod), Equals, signingPeriod)

	vault := NewVault(1024, ActiveVault, AsgardVault, GetRandomPubKey(), []string{common.BTCChain.String()}, nil)
	vault.AddFunds(common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(1000*common.One))))
	c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)
	btcPool := NewPool()
	btcPool.Asset = common.BTCAsset
	btcPool.BalanceAsset = cosmos.NewUint(1000 * common.One)
	btcPool.BalanceRune = cosmos.NewUint(10000 * common.One)
	btcPool.Status = PoolAvailable
	c.Assert(mgr.Keeper().SetPool(ctx, btcPool), IsNil)
	mgr.Keeper().SetMimir(ctx, "SolvencyHaltBTCChain", 1000)
	mgr.Keeper().SetMimir(ctx, constants.RescheduleCoalesceBlocks.String(), 20)

	// Released at 701 and broadcast; LackSigning ran at 1001, before the cutoff at
	// 1003, and its copy landed at 1020.
	inHash := GetRandomTxHash()
	item := TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   GetRandomBTCAddress(),
		VaultPubKey: vault.PubKey,
		InHash:      inHash,
		Memo:        "OUT:" + inHash.String(),
		Coin:        common.NewCoin(common.BTCAsset, cosmos.NewUint(150*common.One)),
	}
	appendTxOutItem(c, ctx, mgr, 701, item)
	replaceOutbound(c, ctx, mgr, item, 701, 1020, vault.PubKey)

	walletCoins := common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(850*common.One)))
	c.Assert(insolvencyCheck(ctx, mgr, vault, walletCoins, common.BTCChain), Equals, false)
}

// After the block time goes from 1500ms to 6000ms, an outbound scheduled under
// the faster block time stays deducted until it is a full signing period old in
// wall-clock time, though more blocks than the new period lie behind it, so a
// signed-but-unobserved outbound does not read as insolvency.
func (s *HandlerSolvencyHelpersSuite) TestExcludePendingOutboundAcrossBlockTimeIncrease(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	k := mgr.Keeper()
	c.Assert(constants.ThorchainBlockTime.Milliseconds(), Equals, int64(1000))
	c.Assert(k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod), Equals, int64(300))
	// a 1500ms to 6000ms change, past the rate limit
	k.SetBlockTimeHistory(ctx, 6000, constants.BlockTimeHistory{{Height: 100, Ms: 1500}, {Height: 10100, Ms: 6000}})
	ctx = ctx.WithBlockHeight(10120)
	// the current period is 50 blocks
	c.Assert(k.GetConfigInt64(ctx, constants.SigningTransactionPeriod), Equals, int64(50))

	add := func(height int64, amount uint64) {
		txOut := NewTxOut(height)
		txOut.TxArray = []TxOutItem{{
			Chain:       common.ETHChain,
			VaultPubKey: vault.PubKey,
			Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(amount*common.One)),
		}}
		c.Assert(k.SetTxOut(ctx, txOut), IsNil)
	}
	// 70 blocks back, but 50 of 1500ms and 20 of 6000ms: 195 reference blocks
	add(10050, 10)
	// the window ends at the previous block: 120 of 1500ms and 19 of 6000ms
	// make 294 reference blocks, and one more fast block crosses 300
	add(9980, 20)
	add(9979, 40)

	adjusted, pending, err := excludePendingOutboundFromVault(ctx, mgr, vault, common.ETHChain)
	c.Assert(err, IsNil)
	c.Check(pending[common.ETHAsset.String()].String(), Equals, cosmos.NewUint(30*common.One).String())
	c.Check(adjusted.Coins.GetCoin(common.ETHAsset).Amount.String(), Equals, cosmos.NewUint(970*common.One).String())
}

func (s *HandlerSolvencyHelpersSuite) TestSolvencyHaltStart_ClearedOnlyWhenTheChainIsUnhalted(c *C) {
	ctx, mgr, nas, vault := setupSolvencyHelpersTest(c)
	k := mgr.Keeper()
	key := solvencyHaltStartKey(common.ETHChain)
	readStart := func() int64 {
		start, err := k.GetMimir(ctx, key)
		c.Assert(err, IsNil)
		return start
	}

	// A start left by a halt that votes lifted is cleared by the next report the
	// chain receives unhalted, whether it is solvent or halts the chain anew.
	k.SetMimir(ctx, key, 500)
	reportSolvency(c, ctx.WithBlockHeight(900), mgr, nas, vault.PubKey, 1000, 100)
	c.Check(readStart(), Equals, int64(0))
	k.SetMimir(ctx, key, 500)
	reportSolvency(c, ctx.WithBlockHeight(1000), mgr, nas, vault.PubKey, 900, 101)
	c.Check(readStart(), Equals, int64(0))

	// The first refresh records the height the halt began, and later refreshes keep it.
	reportSolvency(c, ctx.WithBlockHeight(1001), mgr, nas, vault.PubKey, 900, 102)
	c.Check(readStart(), Equals, int64(1000))
	reportSolvency(c, ctx.WithBlockHeight(1002), mgr, nas, vault.PubKey, 900, 103)
	c.Check(readStart(), Equals, int64(1000))

	// A start above the halt height can't belong to the halt, so the refresh replaces it.
	k.SetMimir(ctx, key, 5000)
	reportSolvency(c, ctx.WithBlockHeight(1003), mgr, nas, vault.PubKey, 900, 104)
	c.Check(readStart(), Equals, int64(1002))

	// A manual halt (1) is left alone, start and all.
	k.SetMimir(ctx, "SolvencyHaltETHChain", 1)
	reportSolvency(c, ctx.WithBlockHeight(1004), mgr, nas, vault.PubKey, 1000, 105)
	c.Check(readStart(), Equals, int64(1002))
}

func (s *HandlerSolvencyHelpersSuite) TestSolvencyHaltReleaseCutoff_UsesOnlyAStartThatFitsTheHalt(c *C) {
	testCases := []struct {
		name   string
		halt   int64
		start  int64
		cutoff int64
	}{
		{name: "no start recorded: the halt height", halt: 1000, cutoff: 1003},
		{name: "start below the halt", halt: 1010, start: 1000, cutoff: 1003},
		{name: "start equal to the halt", halt: 1010, start: 1010, cutoff: 1013},
		{name: "start above the halt is ignored", halt: 1010, start: 1020, cutoff: 1013},
		{name: "start of 1 is ignored", halt: 1010, start: 1, cutoff: 1013},
		{name: "manual halt (1): no cutoff", halt: 1, start: 900},
		{name: "not halted: no cutoff", start: 900},
	}
	for _, tc := range testCases {
		ctx, mgr, _, _ := setupSolvencyHelpersTest(c)
		k := mgr.Keeper()
		k.SetMimir(ctx, "SolvencyHaltETHChain", tc.halt)
		k.SetMimir(ctx, solvencyHaltStartKey(common.ETHChain), tc.start)
		cutoff, err := solvencyHaltReleaseCutoff(ctx, k, common.ETHChain)
		c.Assert(err, IsNil)
		c.Check(cutoff, Equals, tc.cutoff, Commentf(tc.name))
	}
}

// At half the reference block time every period spans twice the blocks, so
// plain block counts give the opposite answer in each case below.
func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_SolvencyHaltCutoffInWallClockTime(c *C) {
	testCases := []struct {
		name      string
		history   constants.BlockTimeHistory
		now       int64
		block     int64 // block holding the 150 ETH outbound
		insolvent bool
	}{
		// The halt began at 1000 and blocks have been 500ms since 100: the 3
		// reference blocks of signing lag are 6 blocks, so the cutoff is 1006.
		{name: "500ms blocks: released within the lag nets out", history: constants.BlockTimeHistory{{Height: 100, Ms: 500}}, now: 1100, block: 1005},
		{name: "500ms blocks: released once the lag ends, still in the wallet", history: constants.BlockTimeHistory{{Height: 100, Ms: 500}}, now: 1100, block: 1006, insolvent: true},
		// Windows run back from the cutoff, where 300 reference blocks are 600
		// blocks, though at now they reach back to 1000 only.
		{name: "500ms blocks: window measured from the cutoff, not now", history: constants.BlockTimeHistory{{Height: 100, Ms: 500}}, now: 1600, block: 950},
		{name: "500ms blocks: older than the window at the cutoff", history: constants.BlockTimeHistory{{Height: 100, Ms: 500}}, now: 1100, block: 405, insolvent: true},
		// A change latched after the cutoff (1003) doesn't move its window (704 on).
		{name: "change after the cutoff: inside the cutoff's window", history: constants.BlockTimeHistory{{Height: 1200, Ms: 500}}, now: 1600, block: 704},
		{name: "change after the cutoff: before the cutoff's window", history: constants.BlockTimeHistory{{Height: 1200, Ms: 500}}, now: 1600, block: 702, insolvent: true},
	}
	for _, tc := range testCases {
		c.Logf("case: %s", tc.name)
		ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
		k := mgr.Keeper()
		k.SetBlockTimeHistory(ctx, tc.history[len(tc.history)-1].Ms, tc.history)
		ctx = ctx.WithBlockHeight(tc.now)
		k.SetMimir(ctx, "SolvencyHaltETHChain", 1000)
		queuePendingOutbound(c, ctx, mgr, vault, tc.block, 150)

		walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(900*common.One)))
		c.Check(insolvencyCheck(ctx, mgr, vault, walletCoins, common.ETHChain), Equals, tc.insolvent, Commentf(tc.name))
	}
}

// LackSigning reschedules in wall-clock time once the block time changes. The
// copy of an outbound released before the halt then lands where RescheduleHeight
// puts it, not one plain block period on, and the original still nets out.
func (s *HandlerSolvencyHelpersSuite) TestInsolvencyCheck_LackSigningRescheduleAcrossBlockTimeChange(c *C) {
	ctx, mgr, _, vault := setupSolvencyHelpersTest(c)
	k := mgr.Keeper()
	k.SetMimir(ctx, constants.RescheduleCoalesceBlocks.String(), 20)
	history := constants.BlockTimeHistory{{Height: 100, Ms: 500}}
	k.SetBlockTimeHistory(ctx, 500, history)
	refMs := constants.ThorchainBlockTime.Milliseconds()
	refPeriod := k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)

	inHash := GetRandomTxHash()
	item := TxOutItem{
		Chain:       common.ETHChain,
		ToAddress:   GetRandomETHAddress(),
		VaultPubKey: vault.PubKey,
		InHash:      inHash,
		Memo:        "OUT:" + inHash.String(),
		Coin:        common.NewCoin(common.ETHAsset, cosmos.NewUint(150*common.One)),
	}
	const released = 900
	voter := NewObservedTxVoter(inHash, nil)
	voter.FinalisedHeight = released
	voter.Actions = []TxOutItem{item}
	k.SetObservedTxInVoter(ctx, voter)
	appendTxOutItem(c, ctx, mgr, released, item)
	k.SetMimir(ctx, "SolvencyHaltETHChain", 1000)

	// 300 reference blocks of 500ms blocks: LackSigning handles the original at
	// 1500, and its coalesced copy lands at 1520, not at 1200 or 1220.
	due, retry := history.RescheduleHeight(released, refPeriod*refMs, 20, refMs)
	c.Assert(due, Equals, int64(1500))
	c.Assert(retry, Equals, int64(1520))
	rescheduled := ctx.WithBlockHeight(due)
	c.Assert(mgr.Slasher().LackSigning(rescheduled, mgr), IsNil)
	moved, err := k.GetTxOut(rescheduled, retry)
	c.Assert(err, IsNil)
	c.Assert(moved.TxArray, HasLen, 1)
	c.Assert(moved.TxArray[0].InHash.Equals(inHash), Equals, true)

	walletCoins := common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(850*common.One)))
	check := rescheduled.WithBlockHeight(due + 1)
	c.Check(insolvencyCheck(check, mgr, vault, walletCoins, common.ETHChain), Equals, false)
}
