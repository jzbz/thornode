package thorchain

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/btcsuite/btcutil/bech32"
	"gitlab.com/thorchain/thornode/v3/cmd"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/common/tcysmartcontract"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type GenesisTestSuite struct{}

var _ = Suite(&GenesisTestSuite{})

var genesisFixtureBech32 = regexp.MustCompile(`thor[a-z]*1[0-9a-z]+`)

func normalizeGenesisFixtureBech32(input string) string {
	return genesisFixtureBech32.ReplaceAllStringFunc(input, func(raw string) string {
		_, data, err := bech32.DecodeNoLimit(raw)
		if err != nil {
			return raw
		}

		targetPrefix := cmd.Bech32PrefixAccAddr
		switch {
		case strings.HasPrefix(raw, "thorcpub1"):
			targetPrefix = cmd.Bech32PrefixConsPub
		case strings.HasPrefix(raw, "thorpub1"):
			targetPrefix = cmd.Bech32PrefixAccPub
		case strings.HasPrefix(raw, "thorc1"):
			targetPrefix = cmd.Bech32PrefixConsAddr
		}

		normalized, err := bech32.Encode(targetPrefix, data)
		if err != nil {
			return raw
		}
		return normalized
	})
}

func (GenesisTestSuite) TestGenesis(c *C) {
	SetupConfigForTest()
	genesisState := DefaultGenesisState()
	c.Assert(ValidateGenesis(genesisState), IsNil)
	ctx, mgr := setupManagerForTest(c)
	gs := ExportGenesis(ctx, mgr.Keeper())
	c.Assert(ValidateGenesis(gs), IsNil)
	content, err := os.ReadFile("../../test/fixtures/genesis/genesis.json")
	c.Assert(err, IsNil)
	c.Assert(content, NotNil)
	normalizedContent := normalizeGenesisFixtureBech32(string(content))
	ctx, mgr = setupManagerForTest(c)
	var state GenesisState
	c.Assert(ModuleCdc.UnmarshalJSON([]byte(normalizedContent), &state), IsNil)
	result := InitGenesis(ctx, mgr.Keeper(), state)
	c.Assert(result, NotNil)
	gs1 := ExportGenesis(ctx, mgr.Keeper())
	c.Assert(len(gs1.Pools) > 0, Equals, true)
}

func (GenesisTestSuite) TestGenesisPOLReserveDepositRoundTrip(c *C) {
	SetupConfigForTest()

	srcCtx, srcMgr := setupManagerForTest(c)
	usdc, err := common.NewAsset("ETH.USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48")
	c.Assert(err, IsNil)

	btcDeposit := NewPOLReserveDeposit(common.BTCAsset)
	btcDeposit.RuneDeposited = cosmos.NewUint(12345 * common.One)
	c.Assert(srcMgr.Keeper().SetPOLReserveDeposit(srcCtx, btcDeposit), IsNil)

	usdcDeposit := NewPOLReserveDeposit(usdc)
	usdcDeposit.RuneDeposited = cosmos.NewUint(678 * common.One)
	c.Assert(srcMgr.Keeper().SetPOLReserveDeposit(srcCtx, usdcDeposit), IsNil)

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	found := map[string]cosmos.Uint{}
	for _, prd := range exported.PolReserveDeposits {
		found[prd.Asset.String()] = prd.RuneDeposited
	}
	c.Check(found[common.BTCAsset.String()].String(), Equals, btcDeposit.RuneDeposited.String())
	c.Check(found[usdc.String()].String(), Equals, usdcDeposit.RuneDeposited.String())

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), exported)

	gotBTC, err := dstMgr.Keeper().GetPOLReserveDeposit(dstCtx, common.BTCAsset)
	c.Assert(err, IsNil)
	c.Check(gotBTC.Asset.Equals(common.BTCAsset), Equals, true)
	c.Check(gotBTC.RuneDeposited.String(), Equals, btcDeposit.RuneDeposited.String())

	gotUSDC, err := dstMgr.Keeper().GetPOLReserveDeposit(dstCtx, usdc)
	c.Assert(err, IsNil)
	c.Check(gotUSDC.Asset.Equals(usdc), Equals, true)
	c.Check(gotUSDC.RuneDeposited.String(), Equals, usdcDeposit.RuneDeposited.String())
}

func (GenesisTestSuite) TestGenesisInactiveAsgardDeficitRoundTrip(c *C) {
	SetupConfigForTest()

	srcCtx, srcMgr := setupManagerForTest(c)
	deficitVault := GetRandomVault()
	deficitVault.Status = InactiveVault
	deficitVault.StatusSince = srcCtx.BlockHeight()
	deficitVault.Coins = common.Coins{}
	deficitVault.Deficit = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(12345)))
	c.Assert(srcMgr.Keeper().SetVault(srcCtx, deficitVault), IsNil)
	c.Assert(srcMgr.Keeper().RemoveFromAsgardIndex(srcCtx, deficitVault.PubKey), IsNil)
	initDeficitVault := GetRandomVault()
	initDeficitVault.Status = InitVault
	initDeficitVault.StatusSince = srcCtx.BlockHeight()
	initDeficitVault.Coins = common.Coins{}
	initDeficitVault.Deficit = common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(67890)))
	c.Assert(srcMgr.Keeper().SetVault(srcCtx, initDeficitVault), IsNil)
	c.Assert(srcMgr.Keeper().RemoveFromAsgardIndex(srcCtx, initDeficitVault.PubKey), IsNil)

	abandonedVault := GetRandomVault()
	abandonedVault.Status = InactiveVault
	abandonedVault.Coins = common.Coins{}
	abandonedVault.Deficit = common.Coins{}
	c.Assert(srcMgr.Keeper().SetVault(srcCtx, abandonedVault), IsNil)
	c.Assert(srcMgr.Keeper().RemoveFromAsgardIndex(srcCtx, abandonedVault.PubKey), IsNil)

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	findVault := func(vaults Vaults, pubKey common.PubKey) (Vault, bool) {
		for _, vault := range vaults {
			if vault.PubKey.Equals(pubKey) {
				return vault, true
			}
		}
		return Vault{}, false
	}

	exportedDeficitVault, found := findVault(exported.Vaults, deficitVault.PubKey)
	c.Assert(found, Equals, true)
	c.Check(exportedDeficitVault.GetDeficit(common.ETHAsset).Amount.Equal(cosmos.NewUint(12345)), Equals, true)
	exportedInitDeficitVault, found := findVault(exported.Vaults, initDeficitVault.PubKey)
	c.Assert(found, Equals, true)
	c.Check(exportedInitDeficitVault.GetDeficit(common.BTCAsset).Amount.Equal(cosmos.NewUint(67890)), Equals, true)
	_, found = findVault(exported.Vaults, abandonedVault.PubKey)
	c.Check(found, Equals, false)

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), exported)

	restored, err := dstMgr.Keeper().GetVault(dstCtx, deficitVault.PubKey)
	c.Assert(err, IsNil)
	c.Check(restored.Status, Equals, InactiveVault)
	c.Check(restored.GetDeficit(common.ETHAsset).Amount.Equal(cosmos.NewUint(12345)), Equals, true)
	restoredInit, err := dstMgr.Keeper().GetVault(dstCtx, initDeficitVault.PubKey)
	c.Assert(err, IsNil)
	c.Check(restoredInit.Status, Equals, InitVault)
	c.Check(restoredInit.GetDeficit(common.BTCAsset).Amount.Equal(cosmos.NewUint(67890)), Equals, true)

	reExported := ExportGenesis(dstCtx, dstMgr.Keeper())
	reExportedDeficitVault, found := findVault(reExported.Vaults, deficitVault.PubKey)
	c.Assert(found, Equals, true)
	c.Check(reExportedDeficitVault.GetDeficit(common.ETHAsset).Amount.Equal(cosmos.NewUint(12345)), Equals, true)
	reExportedInitDeficitVault, found := findVault(reExported.Vaults, initDeficitVault.PubKey)
	c.Assert(found, Equals, true)
	c.Check(reExportedInitDeficitVault.GetDeficit(common.BTCAsset).Amount.Equal(cosmos.NewUint(67890)), Equals, true)
}

// A retiring vault's pending migrate stays pending for the migrate lifetime,
// past the export's txout window. The export keeps the txout its
// PendingTxBlockHeights entry points at, so after import vault selection still
// reserves the migrate and its observation still finds the item to match (a
// migrate with no matching txout slashes the vault).
func (GenesisTestSuite) TestGenesisPendingMigrateTxOutRoundTrip(c *C) {
	SetupConfigForTest()

	srcCtx, srcMgr := setupManagerForTest(c)
	raw := srcMgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	c.Assert(raw > 10, Equals, true)
	now := raw*constants.StaleMigratePendingSigningPeriodMultiplier + 100
	srcCtx = srcCtx.WithBlockHeight(now)
	old := now - types.MaxTxOutSigningTransactionPeriod(raw) - 100 // past the export window, inside the lifetime
	older := old - 10
	recent := now - raw/2 // inside the export window
	eth := func(n uint64) common.Coin { return common.NewCoin(common.ETHAsset, cosmos.NewUint(n*common.One)) }

	retiring := NewVault(now-1, RetiringVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain}.Strings(), nil)
	retiring.AddFunds(common.NewCoins(eth(100)))
	// out of order, the same height twice (two migrates at one height), and a
	// recent one
	retiring.PendingTxBlockHeights = []int64{recent, old, older, old}
	c.Assert(srcMgr.Keeper().SetVault(srcCtx, retiring), IsNil)
	for _, height := range []int64{older, old, recent} {
		txOut := NewTxOut(height)
		txOut.TxArray = []TxOutItem{{
			Chain: common.ETHChain, ToAddress: GetRandomETHAddress(), VaultPubKey: retiring.PubKey,
			Coin: eth(20), Memo: NewMigrateMemo(height).String(), InHash: common.BlankTxID,
			GasRate: 1, MaxGas: common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))},
		}}
		c.Assert(srcMgr.Keeper().SetTxOut(srcCtx, txOut), IsNil)
	}
	reservedMigrates := func(ctx cosmos.Context, mgr *Mgrs) int {
		n := 0
		for _, out := range mgr.Keeper().GetPendingOutbounds(ctx, common.ETHAsset) {
			if out.VaultPubKey.Equals(retiring.PubKey) {
				n++
			}
		}
		return n
	}
	c.Assert(reservedMigrates(srcCtx, srcMgr), Equals, 3)

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	var heights []int64
	for _, out := range exported.TxOuts {
		heights = append(heights, out.Height)
	}
	c.Check(heights, DeepEquals, []int64{older, old, recent}) // once each, in order
	exported = validatedGenesisRoundTrip(c, exported)

	dstCtx, dstMgr := setupManagerForTest(c)
	dstCtx = dstCtx.WithBlockHeight(now)
	InitGenesis(dstCtx, dstMgr.Keeper(), exported)

	stored, err := dstMgr.Keeper().GetTxOut(dstCtx, old)
	c.Assert(err, IsNil)
	c.Assert(stored.TxArray, HasLen, 1)
	c.Check(stored.TxArray[0].Memo, Equals, NewMigrateMemo(old).String())
	c.Check(reservedMigrates(dstCtx, dstMgr), Equals, 3)

	// Solvency still nets all three migrates and their max gas, the old one
	// past the rolling window included, so a wallet that has already paid
	// them reads solvent.
	imported, err := dstMgr.Keeper().GetVault(dstCtx, retiring.PubKey)
	c.Assert(err, IsNil)
	adjusted, pending, err := excludePendingOutboundFromVault(dstCtx, dstMgr, imported, common.ETHChain)
	c.Assert(err, IsNil)
	paid := eth(40).Amount.SubUint64(3)
	c.Check(adjusted.GetCoin(common.ETHAsset).Amount.String(), Equals, paid.String())
	c.Check(pending[common.ETHAsset.String()].String(), Equals, eth(60).Amount.AddUint64(3).String())
	c.Check(insolvencyCheck(dstCtx, dstMgr, imported, common.NewCoins(common.NewCoin(common.ETHAsset, paid)), common.ETHChain), Equals, false)

	reExported := ExportGenesis(dstCtx, dstMgr.Keeper())
	c.Check(reExported.TxOuts, DeepEquals, exported.TxOuts)

	// The old migrate's observation matches the restored item, so the vault
	// is not slashed.
	item := stored.TxArray[0]
	from, err := retiring.PubKey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)
	observed := NewObservedTx(common.Tx{
		ID: GetRandomTxHash(), Chain: common.ETHChain, Coins: common.Coins{item.Coin},
		Memo: item.Memo, FromAddress: from, ToAddress: item.ToAddress, Gas: item.MaxGas,
	}, now, retiring.PubKey, now)
	_, err = NewMigrateHandler(dstMgr).Run(dstCtx, NewMsgMigrate(observed, old, GetRandomBech32Addr()))
	c.Assert(err, IsNil)
	stored, err = dstMgr.Keeper().GetTxOut(dstCtx, old)
	c.Assert(err, IsNil)
	c.Check(stored.TxArray[0].OutHash, Equals, observed.Tx.ID)
}

// XMR outbounds and EVM token or aggregator outbounds live three signing
// periods, so one older than a single period is still pending and the export
// keeps it. Under a Mimir override above the constant, LackSigning and the
// reservation use the override, so the export window follows it. The window
// is wall-clock time in reference blocks: at half the reference block time,
// three periods span six periods of blocks.
func (GenesisTestSuite) TestGenesisExportsExtendedLifetimeTxOut(c *C) {
	SetupConfigForTest()
	usdc, err := common.NewAsset("ETH.USDC-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48")
	c.Assert(err, IsNil)
	ethGas := common.Gas{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}
	kinds := []struct {
		name string
		item TxOutItem // without the vault, heights and hashes
	}{
		{name: "EVM token", item: TxOutItem{
			Chain: common.ETHChain, ToAddress: GetRandomETHAddress(),
			Coin: common.NewCoin(usdc, cosmos.NewUint(common.One)), MaxGas: ethGas,
		}},
		{name: "EVM aggregator", item: TxOutItem{
			Chain: common.ETHChain, ToAddress: GetRandomETHAddress(),
			Coin: common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One)), MaxGas: ethGas,
			Aggregator: GetRandomETHAddress().String(),
		}},
		{name: "XMR", item: TxOutItem{
			Chain: common.XMRChain, ToAddress: common.Address(common.XMRSeededDummyAddress('8', []byte("genesis-export"))),
			Coin:   common.NewCoin(common.XMRAsset, cosmos.NewUint(common.One)),
			MaxGas: common.Gas{common.NewCoin(common.XMRAsset, cosmos.NewUint(1000))},
		}},
	}
	refMs := constants.ThorchainBlockTime.Milliseconds()
	for _, kind := range kinds {
		for _, tc := range []struct {
			name      string
			mimir     int64 // SigningTransactionPeriod override as a multiple of the constant
			halfBlock bool  // blocks at half the reference block time since height 1
		}{
			{name: "no override"},
			{name: "override of twice the constant", mimir: 2},
			{name: "half block time", halfBlock: true},
		} {
			name := kind.name + ", " + tc.name
			ctx, mgr := setupManagerForTest(c)
			raw := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
			c.Assert(kind.item.SigningTransactionPeriod(raw), Equals, types.MaxTxOutSigningTransactionPeriod(raw), Commentf(name))
			period := raw
			if tc.mimir > 0 {
				period = raw * tc.mimir
				mgr.Keeper().SetMimir(ctx, constants.SigningTransactionPeriod.String(), period)
			}
			blocksPerRef := int64(1)
			if tc.halfBlock {
				blocksPerRef = 2
				mgr.Keeper().SetBlockTimeHistory(ctx, refMs/2, constants.BlockTimeHistory{{Height: 1, Ms: refMs / 2}})
			}
			lifetime := types.MaxTxOutSigningTransactionPeriod(period) * blocksPerRef // in blocks
			now := lifetime + 100
			ctx = ctx.WithBlockHeight(now)
			vault := GetRandomVault()
			c.Assert(mgr.Keeper().SetVault(ctx, vault), IsNil)
			// past one period and, with the override or the faster blocks, past
			// three raw periods of blocks; inside the lifetime
			height := now - lifetime + 1
			if tc.mimir == 0 && !tc.halfBlock {
				height = now - raw - 100
			}
			item := kind.item
			item.VaultPubKey = vault.PubKey
			item.Memo = "OUT:" + GetRandomTxHash().String()
			item.InHash = GetRandomTxHash()
			item.GasRate = 1
			txOut := NewTxOut(height)
			txOut.TxArray = []TxOutItem{item}
			c.Assert(mgr.Keeper().SetTxOut(ctx, txOut), IsNil)
			c.Assert(now-height > types.MaxTxOutSigningTransactionPeriod(raw), Equals, tc.mimir > 0 || tc.halfBlock, Commentf(name))
			c.Assert(mgr.Keeper().GetPendingOutbounds(ctx, item.Coin.Asset), HasLen, 1, Commentf(name)) // still reserved
			exported := ExportGenesis(ctx, mgr.Keeper())
			var heights []int64
			for _, out := range exported.TxOuts {
				heights = append(heights, out.Height)
			}
			c.Check(heights, DeepEquals, []int64{height}, Commentf(name))
			validatedGenesisRoundTrip(c, exported)
		}
	}
}

// genesisRetiringErrKeeper fails the retiring-vault read the export uses to
// find pending-migrate txouts.
type genesisRetiringErrKeeper struct {
	keeper.Keeper
}

func (k genesisRetiringErrKeeper) GetAsgardVaultsByStatus(ctx cosmos.Context, status VaultStatus) (Vaults, error) {
	if status == RetiringVault {
		return nil, errKaboom
	}
	return k.Keeper.GetAsgardVaultsByStatus(ctx, status)
}

// The vaults are exported from their own iterator, so an export that could not
// read the retiring vaults' pending-migrate heights would import markers that
// point at nothing; it fails instead.
func (GenesisTestSuite) TestGenesisExportFailsOnUnreadableRetiringVaults(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	c.Check(func() { ExportGenesis(ctx, genesisRetiringErrKeeper{mgr.Keeper()}) }, PanicMatches, ".*kaboom.*")
}

// genesisTxOutErrKeeper fails the txout read at one height.
type genesisTxOutErrKeeper struct {
	keeper.Keeper
	failHeight int64
}

func (k genesisTxOutErrKeeper) GetTxOut(ctx cosmos.Context, height int64) (*TxOut, error) {
	if height == k.failHeight {
		return nil, errKaboom
	}
	return k.Keeper.GetTxOut(ctx, height)
}

// A txout the export could not read would import as a pending-migrate marker,
// or a reservation, that points at nothing, so the export fails instead, at a
// marker height below the window as in the window.
func (GenesisTestSuite) TestGenesisExportFailsOnUnreadableTxOut(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	raw := mgr.GetConstants().GetInt64Value(constants.SigningTransactionPeriod)
	now := raw*constants.StaleMigratePendingSigningPeriodMultiplier + 100
	ctx = ctx.WithBlockHeight(now)
	marker := now - types.MaxTxOutSigningTransactionPeriod(raw) - 100 // below the window
	retiring := NewVault(now-1, RetiringVault, AsgardVault, GetRandomPubKey(), common.Chains{common.ETHChain}.Strings(), nil)
	retiring.PendingTxBlockHeights = []int64{marker}
	c.Assert(mgr.Keeper().SetVault(ctx, retiring), IsNil)
	for _, tc := range []struct {
		name       string
		failHeight int64
	}{
		{name: "marker height", failHeight: marker},
		{name: "window height", failHeight: now - 1},
	} {
		k := genesisTxOutErrKeeper{Keeper: mgr.Keeper(), failHeight: tc.failHeight}
		c.Check(func() { ExportGenesis(ctx, k) }, PanicMatches, ".*kaboom.*", Commentf(tc.name))
	}
	ExportGenesis(ctx, mgr.Keeper()) // and exports once the reads succeed
}

// validatedGenesisRoundTrip serializes an export, decodes it, and checks it
// passes ValidateGenesis, as an import would, returning the decoded state.
func validatedGenesisRoundTrip(c *C, exported GenesisState) GenesisState {
	bz, err := exported.Marshal()
	c.Assert(err, IsNil)
	var decoded GenesisState
	c.Assert(decoded.Unmarshal(bz), IsNil)
	c.Assert(ValidateGenesis(decoded), IsNil)
	return decoded
}

// TestGenesisStableReserveCreditRoundTrip seeds per-contributor stable reserve
// credits, exports them, and imports into a fresh keeper. Without genesis
// wiring the credits are lost on a state export/import and every prior
// contributor's STABLE- withdrawal would fail with "insufficient credit".
func (GenesisTestSuite) TestGenesisStableReserveCreditRoundTrip(c *C) {
	SetupConfigForTest()

	srcCtx, srcMgr := setupManagerForTest(c)
	ethAddr, err := common.NewAddress("0x3021c479f7f8c9f1d5c7d8523ba5e22c0bcb5430")
	c.Assert(err, IsNil)
	btcAddr, err := common.NewAddress("bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq")
	c.Assert(err, IsNil)
	// A case-sensitive base58check (TRON) address: uppercasing it — as the store
	// key does — corrupts the checksum, so it can only survive export/import if the
	// original case is preserved in the value.
	tronAddr, err := common.NewAddress("TWcDDx1Q6QEoBrJi9qehtZnD4vcXXuVLer")
	c.Assert(err, IsNil)

	c.Assert(srcMgr.Keeper().SetStableReserveCredit(srcCtx, common.ETHAsset, ethAddr, cosmos.NewUint(1234*common.One)), IsNil)
	c.Assert(srcMgr.Keeper().SetStableReserveCredit(srcCtx, common.BTCAsset, btcAddr, cosmos.NewUint(5678)), IsNil)
	c.Assert(srcMgr.Keeper().SetStableReserveCredit(srcCtx, common.TRXAsset, tronAddr, cosmos.NewUint(9012)), IsNil)

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	c.Assert(len(exported.StableReserveCredits), Equals, 3)

	// Exercise the binary proto round-trip explicitly so the marshal/unmarshal
	// path for the new field is covered, not just the in-memory export.
	bz, err := exported.Marshal()
	c.Assert(err, IsNil)
	var decoded GenesisState
	c.Assert(decoded.Unmarshal(bz), IsNil)
	c.Assert(len(decoded.StableReserveCredits), Equals, 3)

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), decoded)

	gotETH, err := dstMgr.Keeper().GetStableReserveCredit(dstCtx, common.ETHAsset, ethAddr)
	c.Assert(err, IsNil)
	c.Check(gotETH.String(), Equals, cosmos.NewUint(1234*common.One).String())

	gotBTC, err := dstMgr.Keeper().GetStableReserveCredit(dstCtx, common.BTCAsset, btcAddr)
	c.Assert(err, IsNil)
	c.Check(gotBTC.String(), Equals, cosmos.NewUint(5678).String())

	// The base58check address must survive with its original case intact so the
	// credit is still keyed to (and withdrawable by) the real contributor.
	c.Check(exportedAddress(exported, common.TRXAsset), Equals, "TWcDDx1Q6QEoBrJi9qehtZnD4vcXXuVLer")
	gotTRON, err := dstMgr.Keeper().GetStableReserveCredit(dstCtx, common.TRXAsset, tronAddr)
	c.Assert(err, IsNil)
	c.Check(gotTRON.String(), Equals, cosmos.NewUint(9012).String())
}

// exportedAddress returns the exported stable-reserve credit address for a given
// layer-1 asset, or "" if absent.
func exportedAddress(g GenesisState, asset common.Asset) string {
	for _, c := range g.StableReserveCredits {
		if a, err := common.NewAsset(c.Asset); err == nil && a.Equals(asset) {
			return c.Address
		}
	}
	return ""
}

// TestGenesisDynamicFeeRoundtrip seeds a DynamicFeeRecord, accumulator, and
// last-observed-epoch-blocks value into one keeper, exports the state,
// imports into a fresh keeper, and re-exports. It then asserts the two
// exports are equivalent. Without wiring in ExportGenesis / initGenesis
// the re-export would silently drop the dynamic-fee state — leaving the
// controller blind to its prior direction across chain restarts and
// losing in-flight pre-seal volume.
func (GenesisTestSuite) TestGenesisDynamicFeeRoundtrip(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()

	rec := types.DynamicFeeRecord{
		Thorname:        "bentley",
		PairAssetA:      "BTC.BTC",
		PairAssetB:      "THOR.RUNE",
		DynamicBps:      7,
		LastActiveEpoch: 42,
		History: []types.DynamicFeeEpochRecord{
			{Epoch: 41, VolumeTor: cosmos.NewUint(100), FeesTor: cosmos.NewUint(10), BpsAtClose: 6, SwapCount: 31, PoolVolumeTor: cosmos.NewUint(1000)},
			{Epoch: 42, VolumeTor: cosmos.NewUint(200), FeesTor: cosmos.NewUint(20), BpsAtClose: 7, SwapCount: 32, PoolVolumeTor: cosmos.NewUint(2000)},
		},
	}
	c.Assert(k.SetDynamicFeeRecord(ctx, rec), IsNil)

	acc := types.DynamicFeeAccumulator{
		Thorname:      "bentley",
		PairAssetA:    "BTC.BTC",
		PairAssetB:    "THOR.RUNE",
		VolumeTor:     cosmos.NewUint(333),
		FeesTor:       cosmos.NewUint(33),
		SwapCount:     33,
		PoolVolumeTor: cosmos.NewUint(3333),
	}
	c.Assert(k.SetDynamicFeeAccumulator(ctx, acc), IsNil)
	c.Assert(k.SetDynamicFeePoolAccumulator(ctx, types.DynamicFeePoolAccumulator{
		PairAssetA: "BTC.BTC",
		PairAssetB: "THOR.RUNE",
		VolumeTor:  cosmos.NewUint(9999),
	}), IsNil)
	k.SetLastObservedDynamicFeeEpochBlocks(ctx, 1337)

	exported := ExportGenesis(ctx, k)
	c.Check(len(exported.DynamicFeeRecords), Equals, 1)
	c.Check(len(exported.DynamicFeeAccumulators), Equals, 1)
	c.Check(len(exported.DynamicFeePoolAccumulators), Equals, 1)
	c.Check(exported.LastObservedDynamicFeeEpochBlocks, Equals, int64(1337))
	c.Check(exported.DynamicFeeRecords[0].DynamicBps, Equals, uint64(7))
	c.Check(len(exported.DynamicFeeRecords[0].History), Equals, 2)

	// Fresh keeper → initGenesis from exported → re-export → deep compare.
	ctx2, mgr2 := setupManagerForTest(c)
	k2 := mgr2.Keeper()
	InitGenesis(ctx2, k2, exported)

	reimported, err := k2.GetDynamicFeeRecord(ctx2, "bentley", "BTC.BTC", "THOR.RUNE")
	c.Assert(err, IsNil)
	c.Check(reimported.DynamicBps, Equals, uint64(7))
	c.Check(reimported.LastActiveEpoch, Equals, uint64(42))
	c.Check(len(reimported.History), Equals, 2)
	c.Check(reimported.History[1].BpsAtClose, Equals, uint64(7))
	c.Check(reimported.History[1].SwapCount, Equals, uint64(32))
	c.Check(reimported.History[1].PoolVolumeTor.Equal(cosmos.NewUint(2000)), Equals, true)

	reimportedAcc, err := k2.GetDynamicFeeAccumulator(ctx2, "bentley", "BTC.BTC", "THOR.RUNE")
	c.Assert(err, IsNil)
	c.Check(reimportedAcc.VolumeTor.Equal(cosmos.NewUint(333)), Equals, true)
	c.Check(reimportedAcc.FeesTor.Equal(cosmos.NewUint(33)), Equals, true)
	c.Check(reimportedAcc.SwapCount, Equals, uint64(33))
	c.Check(reimportedAcc.PoolVolumeTor.Equal(cosmos.NewUint(3333)), Equals, true)

	reimportedPoolAcc, err := k2.GetDynamicFeePoolAccumulator(ctx2, "BTC.BTC", "THOR.RUNE")
	c.Assert(err, IsNil)
	c.Check(reimportedPoolAcc.VolumeTor.Equal(cosmos.NewUint(9999)), Equals, true)

	observed, err := k2.GetLastObservedDynamicFeeEpochBlocks(ctx2)
	c.Assert(err, IsNil)
	c.Check(observed, Equals, int64(1337))

	reExported := ExportGenesis(ctx2, k2)
	c.Check(len(reExported.DynamicFeeRecords), Equals, 1)
	c.Check(len(reExported.DynamicFeeAccumulators), Equals, 1)
	c.Check(len(reExported.DynamicFeePoolAccumulators), Equals, 1)
	c.Check(reExported.LastObservedDynamicFeeEpochBlocks, Equals, int64(1337))
}

func (GenesisTestSuite) TestGenesisReferenceMemoWindowRoundTrip(c *C) {
	SetupConfigForTest()

	srcCtx, srcMgr := setupManagerForTest(c)
	srcCtx = srcCtx.WithBlockHeight(1000)
	ttl := srcMgr.Keeper().GetConfigInt64(srcCtx, constants.MemolessTxnTTL)

	for i := 1; i <= 3; i++ {
		srcMgr.Keeper().SetReferenceMemo(srcCtx, types.ReferenceMemo{
			Asset:     common.BTCAsset,
			Reference: fmt.Sprintf("0000%d", i),
			Memo:      "+:BTC.BTC",
			Height:    srcCtx.BlockHeight(),
		})
	}
	srcMgr.Keeper().SetReferenceMemo(srcCtx, types.ReferenceMemo{
		Asset:     common.ETHAsset,
		Reference: "00001",
		Memo:      "+:ETH.ETH",
		Height:    srcCtx.BlockHeight(),
	})

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())

	dstCtx, dstMgr := setupManagerForTest(c)
	dstCtx = dstCtx.WithBlockHeight(srcCtx.BlockHeight())
	InitGenesis(dstCtx, dstMgr.Keeper(), exported)

	// the window is not a genesis field, it is rebuilt from the imported memos so
	// the congestion price does not reset to "empty ring" across a fork
	c.Check(memolessLiveRefs(dstCtx, dstMgr.Keeper(), common.BTCAsset, ttl), Equals, int64(3))
	c.Check(memolessLiveRefs(dstCtx, dstMgr.Keeper(), common.ETHAsset, ttl), Equals, int64(1))

	// and it decays away as the imported memos expire
	c.Check(memolessLiveRefs(dstCtx.WithBlockHeight(dstCtx.BlockHeight()+ttl), dstMgr.Keeper(), common.BTCAsset, ttl), Equals, int64(0))
}

// TCY smart contract addresses are surfaced by ListTCYStakers as synthetic stakers whose
// amount is the contract's own TCY balance. That balance is exported by the bank module,
// so exporting it again as a staker record would double count it and, if the smart
// contract address list ever changed, import as real TCYStake module backed stake.
func (GenesisTestSuite) TestGenesisExportSkipsTCYSmartContractStakers(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()

	scAddr, _ := tcySmartContractStaker(c, ctx, k, cosmos.NewUint(1234))

	staker := GetRandomRUNEAddress()
	c.Assert(k.SetTCYStaker(ctx, types.NewTCYStaker(staker, cosmos.NewUint(500))), IsNil)

	// the synthetic staker is visible through the keeper
	stakers, err := k.ListTCYStakers(ctx)
	c.Assert(err, IsNil)
	foundSC := false
	for _, s := range stakers {
		if s.Address.Equals(scAddr) {
			foundSC = true
		}
	}
	c.Assert(foundSC, Equals, true)

	// ...but not through the genesis export
	exported := ExportGenesis(ctx, k)
	foundStaker := false
	for _, s := range exported.TcyStakers {
		c.Assert(tcysmartcontract.IsTCYSmartContractAddress(s.Address), Equals, false)
		if s.Address.Equals(staker) {
			foundStaker = true
			c.Assert(s.Amount.Equal(cosmos.NewUint(500)), Equals, true)
		}
	}
	c.Assert(foundStaker, Equals, true)
}

// TestGenesisSolVaultNonceRoundTrip: a vault's committed durable nonce survives
// export/import (case-sensitive base58 values intact), so the vault is not treated as
// legacy afterwards; invalid records fail genesis validation.
func (GenesisTestSuite) TestGenesisSolVaultNonceRoundTrip(c *C) {
	SetupConfigForTest()

	srcCtx, srcMgr := setupManagerForTest(c)
	vaultPK := GetRandomPubKey()
	record := SolVaultNonce{
		VaultPubKey:   vaultPK,
		NonceAccount:  "9rAtxuhtKn8qagc3UtZFyhLrw5zkh6etv43TibaXuSKo",
		Nonce:         "C8976AEb5Q4QFVZQQZ7rNY3u2j4n83PPHNagHeJLeCkH",
		Slot:          1000,
		UpdatedHeight: 42,
		SetByTx:       GetRandomTxHash(),
	}
	srcMgr.Keeper().SetSolVaultNonce(srcCtx, record)

	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	c.Assert(exported.SolVaultNonces, HasLen, 1)
	c.Assert(ValidateGenesis(exported), IsNil)
	bz, err := exported.Marshal()
	c.Assert(err, IsNil)
	var decoded GenesisState
	c.Assert(decoded.Unmarshal(bz), IsNil)

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), decoded)
	got, found, err := dstMgr.Keeper().GetSolVaultNonce(dstCtx, vaultPK)
	c.Assert(err, IsNil)
	c.Assert(found, Equals, true)
	c.Check(got.NonceAccount, Equals, record.NonceAccount)
	c.Check(got.Nonce, Equals, record.Nonce)
	c.Check(got.Slot, Equals, record.Slot)
	c.Check(got.UpdatedHeight, Equals, record.UpdatedHeight)
	c.Check(got.SetByTx.Equals(record.SetByTx), Equals, true)

	bad := decoded
	bad.SolVaultNonces = []SolVaultNonce{{VaultPubKey: vaultPK, NonceAccount: record.NonceAccount, Slot: 1}}
	c.Assert(ValidateGenesis(bad), NotNil)
}

func (GenesisTestSuite) TestExportSwapperCloutBase58(c *C) {
	ctx, mgr := setupManagerForTest(c)
	transparent, _, _, _ := zecTxOutAddresses()
	clout := NewSwapperClout(transparent)
	clout.Score = cosmos.NewUint(1000)
	c.Assert(mgr.Keeper().SetSwapperClout(ctx, clout), IsNil)

	// Store keys are uppercased, so the export must not rebuild base58 addresses from them.
	gs := ExportGenesis(ctx, mgr.Keeper())
	c.Assert(gs.SwapperClout, HasLen, 1)
	c.Check(gs.SwapperClout[0].Address, Equals, transparent)
	c.Check(gs.SwapperClout[0].Score.String(), Equals, "1000")
}

// The latched block time and its history survive an export/import, so the
// first BeginBlock after import does not re-latch BLOCKTIMEMS as a new change
// and convert stored deadlines again.
func (GenesisTestSuite) TestGenesisBlockTimeRoundTrip(c *C) {
	srcCtx, srcMgr := setupManagerForTest(c)
	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	c.Check(exported.BlockTimeMs, Equals, int64(0))
	c.Check(exported.BlockTimeHistory, HasLen, 0)

	srcMgr.Keeper().SetMimir(srcCtx, constants.BlockTimeMs.String(), 500)
	srcMgr.Keeper().UpdateBlockTime(srcCtx.WithBlockHeight(100))
	srcCtx = srcCtx.WithBlockHeight(200)
	exported = ExportGenesis(srcCtx, srcMgr.Keeper())
	c.Assert(exported.BlockTimeMs, Equals, int64(500))
	c.Assert(exported.BlockTimeHistory, DeepEquals, []types.BlockTimeSegment{{Height: 100, Ms: 500}})
	c.Assert(ValidateGenesis(exported), IsNil)
	bz, err := exported.Marshal()
	c.Assert(err, IsNil)
	var decoded GenesisState
	c.Assert(decoded.Unmarshal(bz), IsNil)

	dstCtx, dstMgr := setupManagerForTest(c)
	dstCtx = dstCtx.WithBlockHeight(201)
	InitGenesis(dstCtx, dstMgr.Keeper(), decoded)
	k := dstMgr.Keeper()
	c.Check(k.GetBlockTimeMs(dstCtx), Equals, int64(500))
	c.Check(k.GetBlockTimeHistory(dstCtx), DeepEquals, constants.BlockTimeHistory{{Height: 100, Ms: 500}})
	// the imported mimir re-latches to the same value: no new change
	k.SetMimir(dstCtx, constants.BlockTimeMs.String(), 500)
	k.UpdateBlockTime(dstCtx)
	c.Check(k.GetBlockTimeHistory(dstCtx), HasLen, 1)

	for _, bad := range []func(*GenesisState){
		func(g *GenesisState) { g.BlockTimeHistory = nil },
		func(g *GenesisState) { g.BlockTimeMs = 0 },
		func(g *GenesisState) { g.BlockTimeMs = 1000 },
		func(g *GenesisState) {
			g.BlockTimeHistory = []types.BlockTimeSegment{{Height: 100, Ms: 1000}, {Height: 100, Ms: 500}}
		},
		func(g *GenesisState) { g.BlockTimeHistory = []types.BlockTimeSegment{{Height: 100, Ms: 0}} },
	} {
		g := decoded
		bad(&g)
		c.Check(ValidateGenesis(g), NotNil)
	}
}

// Chain activation's keygen-drop record survives an export and import, so an older
// readiness proof stays vetoed on the imported chain. A chain with no record is left
// out of the export.
func (GenesisTestSuite) TestGenesisChainDroppedHeightRoundTrip(c *C) {
	srcCtx, srcMgr := setupManagerForTest(c)
	exported := ExportGenesis(srcCtx, srcMgr.Keeper())
	c.Check(exported.ChainDroppedHeights, HasLen, 0)

	srcMgr.Keeper().SetChainDroppedHeight(srcCtx, common.LTCChain, 200)
	srcMgr.Keeper().SetChainDroppedHeight(srcCtx, common.BCHChain, 300)
	exported = ExportGenesis(srcCtx, srcMgr.Keeper())
	c.Assert(exported.ChainDroppedHeights, HasLen, 2)
	c.Assert(ValidateGenesis(exported), IsNil)
	bz, err := exported.Marshal()
	c.Assert(err, IsNil)
	var decoded GenesisState
	c.Assert(decoded.Unmarshal(bz), IsNil)

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), decoded)
	k := dstMgr.Keeper()
	for chain, want := range map[common.Chain]int64{common.LTCChain: 200, common.BCHChain: 300, common.BTCChain: 0} {
		got, err := k.GetChainDroppedHeight(dstCtx, chain)
		c.Assert(err, IsNil)
		c.Check(got, Equals, want, Commentf("%s", chain))
	}
	c.Assert(ExportGenesis(dstCtx, k).ChainDroppedHeights, DeepEquals, exported.ChainDroppedHeights)

	for _, bad := range []LastChainHeight{{Chain: "LTC", Height: 0}, {Chain: "LTC", Height: -1}, {Chain: "", Height: 5}} {
		g := decoded
		g.ChainDroppedHeights = []LastChainHeight{bad}
		c.Check(ValidateGenesis(g), NotNil, Commentf("%+v", bad))
	}
	// the same chain twice, in either case, would let the older record overwrite the newer
	g := decoded
	g.ChainDroppedHeights = []LastChainHeight{{Chain: "LTC", Height: 300}, {Chain: "ltc", Height: 100}}
	c.Check(ValidateGenesis(g), NotNil)
}

// The readiness proofs (each chain's latest consensus fee voter and its pointer) and the
// keygen-drop record survive an export and import, so activation decides the same way
// on both sides: a chain with a proof stays ready, and a dropped chain stays vetoed.
func (GenesisTestSuite) TestGenesisActivationStateRoundTrip(c *C) {
	srcCtx, srcMgr, nodes := setupActivation(c, 4)
	src := srcMgr.Keeper()
	vault := newActivationVault(c, ActiveVault, nodes)
	c.Assert(src.SetVault(srcCtx, vault), IsNil)
	satisfyActivationGates(srcCtx, c, src, activationChain, nodes)
	satisfyActivationGates(srcCtx, c, src, common.BCHChain, nodes)
	src.SetChainDroppedHeight(srcCtx, common.BCHChain, 5)

	decide := func(ctx cosmos.Context, k keeper.Keeper, chain common.Chain) (bool, string) {
		active, err := k.GetAsgardVaultsByStatus(ctx, ActiveVault)
		c.Assert(err, IsNil)
		activeNodes, err := k.ListActiveValidators(ctx)
		c.Assert(err, IsNil)
		ok, _, reason := chainActivationReady(ctx, k, chain, active, activeNodes, nil)
		return ok, reason
	}
	ltcOK, _ := decide(srcCtx, src, activationChain)
	c.Assert(ltcOK, Equals, true)
	bchOK, bchReason := decide(srcCtx, src, common.BCHChain)
	c.Assert(bchOK, Equals, false)

	exported := ExportGenesis(srcCtx, src)
	c.Assert(exported.LatestNetworkFeeVoters, HasLen, 2)
	c.Assert(ValidateGenesis(exported), IsNil)
	bz, err := exported.Marshal()
	c.Assert(err, IsNil)
	var decoded GenesisState
	c.Assert(decoded.Unmarshal(bz), IsNil)

	dstCtx, dstMgr := setupManagerForTest(c)
	InitGenesis(dstCtx, dstMgr.Keeper(), decoded)
	dst := dstMgr.Keeper()
	for _, chain := range []common.Chain{activationChain, common.BCHChain} {
		want, found, err := src.GetLatestObservedNetworkFeeVoter(srcCtx, chain)
		c.Assert(err, IsNil)
		c.Assert(found, Equals, true)
		got, found, err := dst.GetLatestObservedNetworkFeeVoter(dstCtx, chain)
		c.Assert(err, IsNil)
		c.Assert(found, Equals, true)
		c.Check(got, DeepEquals, want)
	}
	ok, _ := decide(dstCtx, dst, activationChain)
	c.Check(ok, Equals, true)
	ok, reason := decide(dstCtx, dst, common.BCHChain)
	c.Check(ok, Equals, false)
	c.Check(reason, Equals, bchReason)
	c.Assert(ExportGenesis(dstCtx, dst).LatestNetworkFeeVoters, DeepEquals, exported.LatestNetworkFeeVoters)

	dup := decoded
	dup.LatestNetworkFeeVoters = append(slices.Clone(decoded.LatestNetworkFeeVoters), decoded.LatestNetworkFeeVoters[0])
	c.Check(ValidateGenesis(dup), NotNil)
	bad := decoded
	bad.LatestNetworkFeeVoters = slices.Clone(decoded.LatestNetworkFeeVoters)
	bad.LatestNetworkFeeVoters[0].ReportBlockHeight = 0
	c.Check(ValidateGenesis(bad), NotNil)
}

// Lowering TxOutDelayMax does not move outbounds already queued further
// ahead, so the export still covers its fixed span of the queue.
func (GenesisTestSuite) TestGenesisExportKeepsQueueAfterLoweringDelay(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	vault := GetRandomVault()
	vault.Status = ActiveVault
	c.Assert(k.SetVault(ctx, vault), IsNil)
	ahead := ctx.BlockHeight() + 800
	c.Assert(k.AppendTxOut(ctx, ahead, TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   GetRandomBTCAddress(),
		VaultPubKey: vault.PubKey,
		InHash:      GetRandomTxHash(),
		Coin:        common.NewCoin(common.BTCAsset, cosmos.NewUint(common.One)),
	}), IsNil)
	k.SetMimir(ctx, constants.TxOutDelayMax.String(), 0)
	k.SetMimir(ctx, constants.MaxTxOutOffset.String(), 720)
	c.Assert(maxTxOutWindow(ctx, k) < 800, Equals, true)

	exported := ExportGenesis(ctx, k)
	found := false
	for _, txOut := range exported.TxOuts {
		found = found || txOut.Height == ahead
	}
	c.Check(found, Equals, true)
}

// TestGenesisDynamicFeeWhitelistVersion: whitelist value 2 meant monitor-only
// enrollment before global mode. An export carrying a 2 is marked as using the
// current numbering and keeps it on import; an unmarked (legacy) export has
// every whitelist 2, effective or voted, moved to 3 as Migrate21to22 does,
// and no other mimir touched. An export without a 2 is not marked, so other
// exports are unchanged.
func (GenesisTestSuite) TestGenesisDynamicFeeWhitelistVersion(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	node := GetRandomBech32Addr()
	k.SetMimir(ctx, "DYNAMICFEE-WHITELIST-LIVE", 1)
	k.SetMimir(ctx, "HALTSIGNINGBTC", 2)
	c.Assert(k.SetNodeMimir(ctx, "DYNAMICFEE-WHITELIST-LIVE", 1, node), IsNil)
	c.Check(ExportGenesis(ctx, k).DynamicFeeWhitelistVersion, Equals, int64(0), Commentf("no 2: unmarked"))

	c.Assert(k.SetNodeMimir(ctx, "DYNAMICFEE-WHITELIST-GLOB", 2, node), IsNil)
	c.Check(ExportGenesis(ctx, k).DynamicFeeWhitelistVersion, Equals, int64(1), Commentf("a voted 2 marks the export"))
	k.SetMimir(ctx, "DYNAMICFEE-WHITELIST-GLOB", 2)
	exported := ExportGenesis(ctx, k)
	c.Check(exported.DynamicFeeWhitelistVersion, Equals, int64(1))

	check := func(legacy bool) {
		data := exported
		if legacy {
			data.DynamicFeeWhitelistVersion = 0
		}
		ctx2, mgr2 := setupManagerForTest(c)
		k2 := mgr2.Keeper()
		InitGenesis(ctx2, k2, data)
		glob := types.DynamicFeeStateGlobal
		if legacy {
			glob = types.DynamicFeeStatePerPairMonitor
		}
		for key, want := range map[string]int64{"DYNAMICFEE-WHITELIST-GLOB": glob, "DYNAMICFEE-WHITELIST-LIVE": 1, "HALTSIGNINGBTC": 2} {
			got, err := k2.GetMimir(ctx2, key)
			c.Assert(err, IsNil)
			c.Check(got, Equals, want, Commentf("legacy=%t %s", legacy, key))
		}
		votes, err := k2.GetNodeMimirs(ctx2, "DYNAMICFEE-WHITELIST-GLOB")
		c.Assert(err, IsNil)
		c.Assert(votes.Mimirs, HasLen, 1)
		c.Check(votes.Mimirs[0].Value, Equals, glob, Commentf("legacy=%t vote", legacy))
		c.Check(ExportGenesis(ctx2, k2).DynamicFeeWhitelistVersion, Equals, map[bool]int64{true: 0, false: 1}[legacy],
			Commentf("legacy=%t: a converted export has no 2 left", legacy))
	}
	check(false)
	check(true)
}

// TestGenesisDynamicFeeLegacyImportResetsSpans: an export holding dynamic-fee
// records or accumulators is marked current even when every enrollment is
// per-pair, and keeps its in-flight accumulator on import. A legacy (unmarked)
// export gets the rest of Migrate21to22, which InitChainer skips: its
// accumulators, whose fees predate pool-volume tracking, are dropped and every
// record's span starts at the import height.
func (GenesisTestSuite) TestGenesisDynamicFeeLegacyImportResetsSpans(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	k.SetMimir(ctx, "DYNAMICFEE-WHITELIST-BENTLEY", types.DynamicFeeStatePerPair)
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "bentley", PairAssetA: "BTC.BTC", PairAssetB: "THOR.RUNE",
		DynamicBps: 5, LastActiveEpoch: 1, SpanStartHeight: 7,
	}), IsNil)
	acc := types.NewDynamicFeeAccumulator("bentley", "BTC.BTC", "THOR.RUNE")
	acc.VolumeTor = cosmos.NewUint(500_000)
	acc.FeesTor = cosmos.NewUint(25_000)
	acc.SwapCount = 40
	c.Assert(k.SetDynamicFeeAccumulator(ctx, acc), IsNil)

	exported := ExportGenesis(ctx, k)
	c.Check(exported.DynamicFeeWhitelistVersion, Equals, int64(1), Commentf("dynamic-fee state marks a per-pair-only export"))
	c.Assert(exported.DynamicFeeAccumulators, HasLen, 1)

	countAccs := func(ctx cosmos.Context, k keeper.Keeper) int {
		n := 0
		iter := k.GetDynamicFeeAccumulatorIterator(ctx)
		defer iter.Close()
		for ; iter.Valid(); iter.Next() {
			n++
		}
		return n
	}
	for _, legacy := range []bool{false, true} {
		data := exported
		if legacy {
			data.DynamicFeeWhitelistVersion = 0
		}
		ctx2, mgr2 := setupManagerForTest(c)
		ctx2 = ctx2.WithBlockHeight(1000)
		k2 := mgr2.Keeper()
		InitGenesis(ctx2, k2, data)

		rec, err := k2.GetDynamicFeeRecord(ctx2, "bentley", "BTC.BTC", "THOR.RUNE")
		c.Assert(err, IsNil)
		c.Check(rec.DynamicBps, Equals, uint64(5), Commentf("legacy=%t", legacy))
		wantSpan, wantAccs := int64(7), 1
		if legacy {
			wantSpan, wantAccs = 1000, 0
		}
		c.Check(rec.SpanStartHeight, Equals, wantSpan, Commentf("legacy=%t", legacy))
		c.Check(countAccs(ctx2, k2), Equals, wantAccs, Commentf("legacy=%t", legacy))
	}
}

// moduleVersionKeeper reports a fixed x/thorchain consensus version, as the
// upgrade keeper records it in a state read at a historical height.
type moduleVersionKeeper struct {
	keeper.Keeper
	version uint64
}

func (k moduleVersionKeeper) GetModuleConsensusVersion(_ cosmos.Context, _ string) (uint64, error) {
	return k.version, nil
}

// TestGenesisDynamicFeeHistoricalExportStaysLegacy: an export of state from
// before Migrate21to22 (consensus version 21, e.g. a historical height read by
// this binary) holds the old whitelist numbering and unmigrated accumulators,
// so it is never marked current, whatever it holds. Import then moves its
// monitor enrollment (2) to 3 and drops the accumulators. State at the
// current version keeps the marker.
func (GenesisTestSuite) TestGenesisDynamicFeeHistoricalExportStaysLegacy(c *C) {
	SetupConfigForTest()
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	k.SetMimir(ctx, "DYNAMICFEE-WHITELIST-BENTLEY", 2)
	c.Assert(k.SetDynamicFeeRecord(ctx, types.DynamicFeeRecord{
		Thorname: "bentley", PairAssetA: "BTC.BTC", PairAssetB: "THOR.RUNE",
		DynamicBps: 5, LastActiveEpoch: 1,
	}), IsNil)
	acc := types.NewDynamicFeeAccumulator("bentley", "BTC.BTC", "THOR.RUNE")
	acc.FeesTor = cosmos.NewUint(25_000)
	acc.SwapCount = 4
	c.Assert(k.SetDynamicFeeAccumulator(ctx, acc), IsNil)

	c.Check(ExportGenesis(ctx, moduleVersionKeeper{k, 22}).DynamicFeeWhitelistVersion, Equals, int64(1))
	exported := ExportGenesis(ctx, moduleVersionKeeper{k, 21})
	c.Check(exported.DynamicFeeWhitelistVersion, Equals, int64(0), Commentf("pre-migration state is never marked current"))

	ctx2, mgr2 := setupManagerForTest(c)
	ctx2 = ctx2.WithBlockHeight(1000)
	k2 := mgr2.Keeper()
	InitGenesis(ctx2, k2, exported)
	got, err := k2.GetMimir(ctx2, "DYNAMICFEE-WHITELIST-BENTLEY")
	c.Assert(err, IsNil)
	c.Check(got, Equals, types.DynamicFeeStatePerPairMonitor, Commentf("monitor enrollment stays monitor"))
	iter := k2.GetDynamicFeeAccumulatorIterator(ctx2)
	c.Check(iter.Valid(), Equals, false, Commentf("unmigrated accumulators are dropped"))
	iter.Close()
	rec, err := k2.GetDynamicFeeRecord(ctx2, "bentley", "BTC.BTC", "THOR.RUNE")
	c.Assert(err, IsNil)
	c.Check(rec.SpanStartHeight, Equals, int64(1000))
}
