package thorchain

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	sdklog "cosmossdk.io/log"
	"cosmossdk.io/store"
	storemetrics "cosmossdk.io/store/metrics"
	storetypes "cosmossdk.io/store/types"
	upgradekeeper "cosmossdk.io/x/upgrade/keeper"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	"github.com/btcsuite/btcutil/bech32"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	se "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/x/auth"
	authcodec "github.com/cosmos/cosmos-sdk/x/auth/codec"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/bank"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	thorlog "gitlab.com/thorchain/thornode/v3/log"

	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	kv1 "gitlab.com/thorchain/thornode/v3/x/thorchain/keeper/v1"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
)

var errKaboom = errors.New("kaboom")

func logger() thorlog.SdkLogWrapper {
	// disable log output unless -v was provided to the test command
	level := zerolog.Disabled
	if testing.Verbose() {
		level = zerolog.DebugLevel
	}
	newLogger := log.Logger.
		Level(level).
		Output(zerolog.ConsoleWriter{Out: os.Stdout}).
		With().
		CallerWithSkipFrameCount(3).Logger()
	return thorlog.SdkLogWrapper{
		Logger: &newLogger,
	}
}

type HandlerSuite struct{}

var _ = Suite(&HandlerSuite{})

func (s *HandlerSuite) SetUpSuite(*C) {
	SetupConfigForTest()
}

// testFatal is what the setup helpers need from a test: both *check.C and
// testing.TB satisfy it, so fuzz targets can share the gocheck fixtures.
type testFatal interface {
	Fatalf(format string, args ...interface{})
}

func FundModule(c testFatal, ctx cosmos.Context, k keeper.Keeper, name string, amt uint64) {
	coin := common.NewCoin(common.RuneNative, cosmos.NewUint(amt))
	if err := k.MintToModule(ctx, ModuleName, coin); err != nil {
		c.Fatalf("fund module %s: %s", name, err)
	}
	if err := k.SendFromModuleToModule(ctx, ModuleName, name, common.NewCoins(coin)); err != nil {
		c.Fatalf("fund module %s: %s", name, err)
	}
}

func FundAccount(c *C, ctx cosmos.Context, k keeper.Keeper, addr cosmos.AccAddress, amt uint64) {
	coin := common.NewCoin(common.RuneNative, cosmos.NewUint(amt))
	err := k.MintToModule(ctx, ModuleName, coin)
	c.Assert(err, IsNil)
	err = k.SendFromModuleToAccount(ctx, ModuleName, addr, common.NewCoins(coin))
	c.Assert(err, IsNil)
}

var keyThorchain = storetypes.NewKVStoreKey(StoreKey)

// sharedWasmVM is the wasmvm every setupManagerForTest keeper runs on: a new VM
// costs milliseconds of cgo cache setup per test. Its code cache is keyed by
// checksum and each keeper finds code through its own store, so tests sharing
// it still see only the code they stored. TestMain removes its directory.
var sharedWasmVM struct {
	dir string
	vm  wasmtypes.WasmEngine
}

// sharedWasmVMOption returns the wasm home dir and keeper option for
// setupManagerForTest: the first call lets NewKeeper build the VM with its
// default config and keeps it, later calls hand that VM to the keeper.
func sharedWasmVMOption(c testFatal) (string, wasmkeeper.Option) {
	if sharedWasmVM.vm != nil {
		return sharedWasmVM.dir, wasmkeeper.WithWasmEngine(sharedWasmVM.vm)
	}
	dir, err := os.MkdirTemp("", "thorchain-wasm-")
	if err != nil {
		c.Fatalf("wasm home dir: %s", err)
	}
	sharedWasmVM.dir = dir
	return dir, wasmkeeper.WithWasmEngineDecorator(func(vm wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		sharedWasmVM.vm = vm
		return vm
	})
}

func setupManagerForTest(c *C) (cosmos.Context, *Mgrs) {
	return setupManagerWith(c, c.MkDir, logger())
}

// setupManagerWith is setupManagerForTest for any test type. mkdir returns a
// directory that outlives the managers (the upgrade keeper keeps it).
func setupManagerWith(c testFatal, mkdir func() string, lg thorlog.SdkLogWrapper) (cosmos.Context, *Mgrs) {
	must := func(err error) {
		if err != nil {
			c.Fatalf("setup managers: %s", err)
		}
	}
	SetupConfigForTest()
	keyAcc := cosmos.NewKVStoreKey(authtypes.StoreKey)
	keyBank := cosmos.NewKVStoreKey(banktypes.StoreKey)
	keyUpgrade := cosmos.NewKVStoreKey(upgradetypes.StoreKey)
	keyWasm := cosmos.NewKVStoreKey(wasmtypes.StoreKey)

	db := dbm.NewMemDB()
	ms := store.NewCommitMultiStore(db, sdklog.NewNopLogger(), storemetrics.NewNoOpMetrics())
	ms.MountStoreWithDB(keyAcc, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyThorchain, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyBank, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyWasm, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyUpgrade, cosmos.StoreTypeIAVL, db)

	err := ms.LoadLatestVersion()
	must(err)

	ctx := cosmos.NewContext(ms, tmproto.Header{ChainID: "thorchain"}, false, lg)
	ctx = ctx.WithBlockHeight(18)
	ctx = ctx.WithBlockTime(time.Now())
	encodingConfig := testutil.MakeTestEncodingConfig(
		bank.AppModuleBasic{},
		auth.AppModuleBasic{},
	)

	ak := authkeeper.NewAccountKeeper(
		encodingConfig.Codec,
		runtime.NewKVStoreService(keyAcc),
		authtypes.ProtoBaseAccount,
		map[string][]string{
			types.ModuleName:             {authtypes.Minter, authtypes.Burner},
			types.AsgardName:             {},
			types.BondName:               {},
			types.ReserveName:            {},
			types.LendingName:            {},
			types.AffiliateCollectorName: {},
			types.TreasuryName:           {},
			types.RUNEPoolName:           {},
			types.TCYStakeName:           {},
			types.TCYClaimingName:        {},
			types.POLReserveName:         {},
			types.StableReserveName:      {},
		},
		authcodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		sdk.GetConfig().GetBech32AccountAddrPrefix(),
		authtypes.NewModuleAddress(ModuleName).String(),
	)

	bk := bankkeeper.NewBaseKeeper(
		encodingConfig.Codec,
		runtime.NewKVStoreService(keyBank),
		ak,
		nil,
		authtypes.NewModuleAddress(ModuleName).String(),
		sdklog.NewNopLogger(),
	)
	wasmDir, wasmOpt := sharedWasmVMOption(c)
	wk := wasmkeeper.NewKeeper(
		encodingConfig.Codec,
		runtime.NewKVStoreService(keyWasm),
		ak, bk,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, wasmDir,
		wasmtypes.DefaultNodeConfig(), wasmtypes.VMConfig{}, wasmkeeper.BuiltInCapabilities(),
		authtypes.NewModuleAddress(ModuleName).String(),
		wasmOpt,
	)

	err = wk.SetParams(ctx, wasmtypes.Params{
		CodeUploadAccess:             wasmtypes.AllowNobody,
		InstantiateDefaultPermission: wasmtypes.AccessTypeNobody,
	})
	must(err)

	must(bk.MintCoins(ctx, ModuleName, cosmos.Coins{
		cosmos.NewCoin(common.RuneAsset().Native(), cosmos.NewInt(200_000_000_00000000)),
	}))
	uk := upgradekeeper.NewKeeper(
		nil,
		runtime.NewKVStoreService(keyUpgrade),
		encodingConfig.Codec,
		mkdir(),
		nil,
		authtypes.NewModuleAddress(ModuleName).String(),
	)
	k := kv1.NewKeeper(encodingConfig.Codec, keyThorchain, bk, ak, uk)
	FundModule(c, ctx, k, ModuleName, 10_000*common.One)
	FundModule(c, ctx, k, AsgardName, 100_000_000*common.One)
	FundModule(c, ctx, k, ReserveName, 100_000_000*common.One)
	must(k.SaveNetworkFee(ctx, common.ETHChain, NetworkFee{
		Chain:              common.ETHChain,
		TransactionSize:    1,
		TransactionFeeRate: 375_000, // 375,000 gwei
	}))

	must(k.SaveNetworkFee(ctx, common.BTCChain, NetworkFee{
		Chain:              common.BTCChain,
		TransactionSize:    1,
		TransactionFeeRate: 6423600,
	}))

	must(k.SaveNetworkFee(ctx, common.DOGEChain, NetworkFee{
		Chain:              common.DOGEChain,
		TransactionSize:    1,
		TransactionFeeRate: 37500,
	}))

	os.Setenv("NET", "mocknet")
	mgr := NewManagers(k, encodingConfig.Codec, keyThorchain, bk, ak, uk, wk, nil)
	constants.SWVersion = GetCurrentVersion()

	_, hasVerStored := k.GetVersionWithCtx(ctx)
	if hasVerStored {
		c.Fatalf("version should not be stored until BeginBlock")
	}

	must(mgr.LoadManagerIfNecessary(ctx))
	mgr.gasMgr.BeginBlock()

	verStored, hasVerStored := k.GetVersionWithCtx(ctx)
	if !hasVerStored {
		c.Fatalf("version should be stored")
	}
	verComputed := k.GetLowestActiveVersion(ctx)
	if verStored.String() != verComputed.String() {
		c.Fatalf("stored version %s should match computed version %s", verStored, verComputed)
	}

	return ctx, mgr
}

func setupKeeperForTest(c *C) (cosmos.Context, keeper.Keeper) {
	SetupConfigForTest()
	keyAcc := cosmos.NewKVStoreKey(authtypes.StoreKey)
	keyBank := cosmos.NewKVStoreKey(banktypes.StoreKey)
	keyUpgrade := cosmos.NewKVStoreKey(upgradetypes.StoreKey)

	db := dbm.NewMemDB()
	ms := store.NewCommitMultiStore(db, sdklog.NewNopLogger(), storemetrics.NewNoOpMetrics())
	ms.MountStoreWithDB(keyAcc, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyThorchain, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyBank, cosmos.StoreTypeIAVL, db)
	ms.MountStoreWithDB(keyUpgrade, cosmos.StoreTypeIAVL, db)
	err := ms.LoadLatestVersion()
	c.Assert(err, IsNil)

	ctx := cosmos.NewContext(ms, tmproto.Header{ChainID: "thorchain"}, false, logger())
	ctx = ctx.WithBlockHeight(18)
	ctx = ctx.WithTxBytes([]byte("tx"))

	encodingConfig := testutil.MakeTestEncodingConfig(
		bank.AppModuleBasic{},
		auth.AppModuleBasic{},
	)

	ak := authkeeper.NewAccountKeeper(
		encodingConfig.Codec,
		runtime.NewKVStoreService(keyAcc),
		authtypes.ProtoBaseAccount,
		map[string][]string{
			types.ModuleName:             {authtypes.Minter, authtypes.Burner},
			types.AsgardName:             {},
			types.BondName:               {},
			types.ReserveName:            {},
			types.TreasuryName:           {},
			types.LendingName:            {},
			types.AffiliateCollectorName: {},
			types.TCYStakeName:           {},
			types.TCYClaimingName:        {},
			types.POLReserveName:         {},
			types.StableReserveName:      {},
		},
		authcodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		sdk.GetConfig().GetBech32AccountAddrPrefix(),
		authtypes.NewModuleAddress(ModuleName).String(),
	)

	bk := bankkeeper.NewBaseKeeper(
		encodingConfig.Codec,
		runtime.NewKVStoreService(keyBank),
		ak,
		nil,
		authtypes.NewModuleAddress(ModuleName).String(),
		sdklog.NewNopLogger(),
	)

	c.Assert(bk.MintCoins(ctx, ModuleName, cosmos.Coins{
		cosmos.NewCoin(common.RuneAsset().Native(), cosmos.NewInt(200_000_000_00000000)),
	}), IsNil)
	c.Assert(bk.BurnCoins(ctx, ModuleName, cosmos.Coins{
		cosmos.NewCoin(common.RuneAsset().Native(), cosmos.NewInt(200_000_000_00000000)),
	}), IsNil)
	uk := upgradekeeper.NewKeeper(
		nil,
		runtime.NewKVStoreService(keyUpgrade),
		encodingConfig.Codec,
		c.MkDir(),
		nil,
		authtypes.NewModuleAddress(ModuleName).String(),
	)
	k := kv1.NewKVStore(encodingConfig.Codec, keyThorchain, bk, ak, uk, GetCurrentVersion())
	FundModule(c, ctx, k, ModuleName, 1000000*common.One)
	FundModule(c, ctx, k, AsgardName, common.One)
	FundModule(c, ctx, k, ReserveName, 10000*common.One)
	err = k.SaveNetworkFee(ctx, common.ETHChain, NetworkFee{
		Chain:              common.ETHChain,
		TransactionSize:    1,
		TransactionFeeRate: 375_000, // 375,000 gwei
	})
	c.Assert(err, IsNil)
	err = k.SaveNetworkFee(ctx, common.BTCChain, NetworkFee{
		Chain:              common.BTCChain,
		TransactionSize:    1,
		TransactionFeeRate: 6423600,
	})
	c.Assert(err, IsNil)
	os.Setenv("NET", "mocknet")
	return ctx, &k
}

type handlerTestWrapper struct {
	ctx                  cosmos.Context
	keeper               keeper.Keeper
	mgr                  Manager
	activeNodeAccount    NodeAccount
	notActiveNodeAccount NodeAccount
}

func getHandlerTestWrapper(c *C, height int64, withActiveNode, withActieDOGEPool bool) handlerTestWrapper {
	ctx, mgr := setupManagerForTest(c)
	ctx = ctx.WithBlockHeight(height)
	acc1 := GetRandomValidatorNode(NodeActive)
	acc1.Version = mgr.GetVersion().String()
	if withActiveNode {
		c.Assert(mgr.Keeper().SetNodeAccount(ctx, acc1), IsNil)
	}
	if withActieDOGEPool {
		p, err := mgr.Keeper().GetPool(ctx, common.DOGEAsset)
		c.Assert(err, IsNil)
		p.Asset = common.DOGEAsset
		p.Status = PoolAvailable
		p.BalanceRune = cosmos.NewUint(100 * common.One)
		p.BalanceAsset = cosmos.NewUint(100 * common.One)
		p.LPUnits = cosmos.NewUint(100 * common.One)
		c.Assert(mgr.Keeper().SetPool(ctx, p), IsNil)
	}

	FundModule(c, ctx, mgr.Keeper(), AsgardName, common.One)

	c.Assert(mgr.ValidatorMgr().BeginBlock(ctx, mgr, nil), IsNil)

	return handlerTestWrapper{
		ctx:                  ctx,
		keeper:               mgr.Keeper(),
		mgr:                  mgr,
		activeNodeAccount:    acc1,
		notActiveNodeAccount: GetRandomValidatorNode(NodeDisabled),
	}
}

func (HandlerSuite) TestHandleTxInWithdrawLiquidityMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)

	vault := GetRandomVault()
	vault.Coins = common.Coins{
		common.NewCoin(common.DOGEAsset, cosmos.NewUint(100*common.One)),
		common.NewCoin(common.RuneAsset(), cosmos.NewUint(100*common.One)),
	}
	c.Assert(w.keeper.SetVault(w.ctx, vault), IsNil)
	vaultAddr, err := vault.PubKey.GetAddress(common.ETHChain)

	pool := NewPool()
	pool.Asset = common.DOGEAsset
	pool.BalanceAsset = cosmos.NewUint(100 * common.One)
	pool.BalanceRune = cosmos.NewUint(100 * common.One)
	pool.LPUnits = cosmos.NewUint(100)
	c.Assert(w.keeper.SetPool(w.ctx, pool), IsNil)

	runeAddr := GetRandomRUNEAddress()
	lp := LiquidityProvider{
		Asset:        common.DOGEAsset,
		RuneAddress:  runeAddr,
		AssetAddress: GetRandomDOGEAddress(),
		PendingRune:  cosmos.ZeroUint(),
		Units:        cosmos.NewUint(100),
	}
	w.keeper.SetLiquidityProvider(w.ctx, lp)

	tx := common.Tx{
		ID:    GetRandomTxHash(),
		Chain: common.ETHChain,
		Coins: common.Coins{
			common.NewCoin(common.RuneAsset(), cosmos.NewUint(1*common.One)),
		},
		Memo:        "withdraw:DOGE.DOGE",
		FromAddress: lp.RuneAddress,
		ToAddress:   vaultAddr,
		Gas: common.Gas{
			common.NewCoin(common.DOGEAsset, cosmos.NewUint(10000)),
		},
	}

	msg := NewMsgWithdrawLiquidity(tx, lp.RuneAddress, cosmos.NewUint(uint64(MaxWithdrawBasisPoints)), common.DOGEAsset, common.EmptyAsset, w.activeNodeAccount.NodeAddress)
	c.Assert(err, IsNil)

	handler := NewInternalHandler(w.mgr)

	FundModule(c, w.ctx, w.keeper, AsgardName, 500*common.One)
	c.Assert(w.keeper.SaveNetworkFee(w.ctx, common.DOGEChain, NetworkFee{
		Chain:              common.DOGEChain,
		TransactionSize:    1,
		TransactionFeeRate: 10000,
	}), IsNil)

	_, err = handler(w.ctx, msg)
	c.Assert(err, IsNil)
	pool, err = w.keeper.GetPool(w.ctx, common.DOGEAsset)
	c.Assert(err, IsNil)
	c.Assert(pool.IsEmpty(), Equals, false)
	c.Check(pool.Status, Equals, PoolStaged)
	c.Check(pool.LPUnits.Uint64(), Equals, uint64(0), Commentf("%d", pool.LPUnits.Uint64()))
	c.Check(pool.BalanceRune.Uint64(), Equals, uint64(0), Commentf("%d", pool.BalanceRune.Uint64()))
	remainGas := uint64(15000)
	c.Check(pool.BalanceAsset.Uint64(), Equals, remainGas, Commentf("%d", pool.BalanceAsset.Uint64())) // leave a little behind for gas
}

func (HandlerSuite) TestRefund(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)

	pool := Pool{
		Asset:        common.DOGEAsset,
		BalanceRune:  cosmos.NewUint(100 * common.One),
		BalanceAsset: cosmos.NewUint(100 * common.One),
	}
	c.Assert(w.keeper.SetPool(w.ctx, pool), IsNil)

	vault := GetRandomVault()
	vault.Coins = common.Coins{
		common.NewCoin(common.DOGEAsset, cosmos.NewUint(100*common.One)),
	}
	c.Assert(w.keeper.SetVault(w.ctx, vault), IsNil)
	c.Assert(w.keeper.SaveNetworkFee(w.ctx, common.DOGEChain, NetworkFee{
		Chain:              common.DOGEChain,
		TransactionSize:    1,
		TransactionFeeRate: 10000,
	}), IsNil)

	txin := NewObservedTx(
		common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.DOGEChain,
			Coins: common.Coins{
				common.NewCoin(common.DOGEAsset, cosmos.NewUint(100*common.One)),
			},
			Memo:        "withdraw:DOGE.DOGE",
			FromAddress: GetRandomDOGEAddress(),
			ToAddress:   GetRandomDOGEAddress(),
			Gas: common.Gas{
				common.NewCoin(common.DOGEAsset, cosmos.NewUint(10000)),
			},
		},
		1024,
		vault.PubKey, 1024,
	)
	txOutStore := w.mgr.TxOutStore()
	getRefundItems := func() ([]TxOutItem, error) {
		for height := w.ctx.BlockHeight(); height <= w.ctx.BlockHeight()+10; height++ {
			items, err := txOutStore.GetOutboundItems(w.ctx.WithBlockHeight(height))
			if err != nil {
				return nil, err
			}
			if len(items) > 0 {
				return items, nil
			}
		}
		return nil, nil
	}
	c.Assert(refundTx(w.ctx, txin, w.mgr, 0, "refund", ""), IsNil)
	items, err := getRefundItems()
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 1)

	// check THORNode DONT create a refund transaction when THORNode don't have a pool for
	// the asset sent.
	lokiAsset, _ := common.NewAsset("DOGE.LOKI")
	txin.Tx.Coins = common.Coins{
		common.NewCoin(lokiAsset, cosmos.NewUint(100*common.One)),
	}

	c.Assert(refundTx(w.ctx, txin, w.mgr, 0, "refund", ""), IsNil)
	items, err = getRefundItems()
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 1)

	pool, err = w.keeper.GetPool(w.ctx, lokiAsset)
	c.Assert(err, IsNil)
	// pool should be zero since we drop coins we don't recognize on the floor
	c.Assert(pool.BalanceAsset.Equal(cosmos.ZeroUint()), Equals, true, Commentf("%d", pool.BalanceAsset.Uint64()))

	// doing it a second time should keep it at zero
	c.Assert(refundTx(w.ctx, txin, w.mgr, 0, "refund", ""), IsNil)
	items, err = getRefundItems()
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 1)
	pool, err = w.keeper.GetPool(w.ctx, lokiAsset)
	c.Assert(err, IsNil)
	c.Assert(pool.BalanceAsset.Equal(cosmos.ZeroUint()), Equals, true)
}

func (HandlerSuite) TestGetMsgSwapFromMemo(c *C) {
	ctx, mgr := setupManagerForTest(c)
	m, err := ParseMemo(GetCurrentVersion(), "swap:DOGE.DOGE")
	swapMemo, ok := m.(SwapMemo)
	c.Assert(ok, Equals, true)
	c.Assert(err, IsNil)

	txin := common.NewObservedTx(
		common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.ETHChain,
			Coins: common.Coins{
				common.NewCoin(
					common.RuneAsset(),
					cosmos.NewUint(100*common.One),
				),
			},
			Memo:        m.String(),
			FromAddress: GetRandomDOGEAddress(),
			ToAddress:   GetRandomDOGEAddress(),
			Gas: common.Gas{
				common.NewCoin(common.DOGEAsset, cosmos.NewUint(10000)),
			},
		},
		1024,
		common.EmptyPubKey, 1024,
	)

	resultMsg1, err := getMsgSwapFromMemo(ctx, mgr.Keeper(), swapMemo, txin, GetRandomBech32Addr())
	c.Assert(resultMsg1, NotNil)
	c.Assert(err, IsNil)
}

// thorPayabilityTestAddresses returns three THOR addresses with one payload that
// all pass IsChain: one for the current network, the same with a bech32m
// checksum, and one with another network's prefix.
func thorPayabilityTestAddresses(c *C) (payable, bech32mAddr, otherNetwork common.Address) {
	SetupConfigForTest()
	words, err := bech32.ConvertBits([]byte("thor payability test"), 8, 5, true)
	c.Assert(err, IsNil)
	prefix, otherPrefix := common.THORChain.AddressPrefix(common.CurrentChainNetwork), "thor"
	if prefix == otherPrefix {
		otherPrefix = "tthor"
	}
	encode := func(enc func(string, []byte) (string, error), hrp string) common.Address {
		addr, err := enc(hrp, words)
		c.Assert(err, IsNil)
		c.Assert(common.Address(addr).IsChain(common.THORChain), Equals, true)
		return common.Address(addr)
	}
	return encode(bech32.Encode, prefix), encode(bech32.EncodeM, prefix), encode(bech32.Encode, otherPrefix)
}

// A swap memo naming a destination that passes IsChain but that the chain's
// signer cannot pay is rejected when the inbound becomes a swap, so the inbound
// is refunded instead of leaving an outbound that can never be signed or, for a
// THOR destination, a native payout that fails after the swap has executed.
func (HandlerSuite) TestGetMsgSwapFromMemoUnpayableDestination(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	thorPayable, thorBech32m, thorOtherNetwork := thorPayabilityTestAddresses(c)
	for _, tc := range []struct {
		dest    string
		target  string
		payable bool
	}{
		{"bc1qrsqsdv43tvudk96d84prp78qlpdfu5w7ung3jx", "BTC.BTC", true},
		{"bc1pfy63nact82mfmts5jv87p2uayxqs29gf8070td7kzhwzx6zc9ruq9u7xy7", "BTC.BTC", true},
		// The mainnet inbound 0E1F3143…376F used this one.
		{"bc1rsqsdv43tvudk96d84prp78qlpdfu5w7z2fz83", "BTC.BTC", false},
		{"BC1SW50QA3JX3S", "BTC.BTC", false},
		{"ltc1zqyyq79says4nyw2qga892hrrdfchslux3k2fhg4fkzmma3wv60dqhu8g00", "LTC.LTC", false},
		{"cosmos1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5lzv7xu", "GAIA.ATOM", true},
		// The same payload with a bech32m checksum, which the Cosmos SDK rejects.
		{"cosmos1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc527ujr7", "GAIA.ATOM", false},
		{"48QYKSRG1HTQTY87cYuV7jAMnZpC8fp7r7uM7kDUpB4YdKkT1SUDhuxhXR9SnQ9acgRyWiTc8m9VZRJFKYf38xD6CQSWzW2", "XMR.XMR", true},
		// The same keys as an integrated address, which the XMR signer refuses.
		{"4J7DLFEkcYyQTY87cYuV7jAMnZpC8fp7r7uM7kDUpB4YdKkT1SUDhuxhXR9SnQ9acgRyWiTc8m9VZRJFKYf38xD6HxEkertAtpw15CBNpE", "XMR.XMR", false},
		// A synth is paid to a THOR address. The same payload with a bech32m
		// checksum, or with another network's prefix, fails in nativeTxOut.
		{thorPayable.String(), "BTC/BTC", true},
		{thorBech32m.String(), "BTC/BTC", false},
		{thorOtherNetwork.String(), "BTC/BTC", false},
	} {
		dest := common.Address(tc.dest)
		target, err := common.NewAsset(tc.target)
		c.Assert(err, IsNil)
		c.Assert(dest.IsChain(target.GetChain()), Equals, true, Commentf(tc.dest))

		tx := GetRandomTx()
		tx.Chain = common.THORChain
		tx.FromAddress = GetRandomTHORAddress()
		tx.Coins = common.Coins{common.NewCoin(common.RuneNative, cosmos.NewUint(3*common.One))}
		tx.Memo = fmt.Sprintf("=:%s:%s", tc.target, tc.dest)
		obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())

		msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
		if !tc.payable {
			c.Check(err, ErrorMatches, ".*cannot be paid.*", Commentf(tc.dest))
			c.Check(msg, IsNil, Commentf(tc.dest))
			continue
		}
		c.Assert(err, IsNil, Commentf(tc.dest))
		swap, ok := msg.(*MsgSwap)
		c.Assert(ok, Equals, true, Commentf(tc.dest))
		c.Check(swap.Destination.Equals(dest), Equals, true, Commentf(tc.dest))
	}
}

// addLiquidityFromMemo runs a deposit with memo through processOneTxIn. It comes from
// a random address on chain, which must be THORChain or BTCChain.
func addLiquidityFromMemo(c *C, w handlerTestWrapper, chain common.Chain, asset common.Asset, memo string) (*MsgAddLiquidity, error) {
	tx := GetRandomTx()
	tx.Chain = chain
	tx.FromAddress = GetRandomBTCAddress()
	if chain.IsTHORChain() {
		tx.FromAddress = GetRandomTHORAddress()
	}
	tx.Coins = common.Coins{common.NewCoin(asset, cosmos.NewUint(3*common.One))}
	tx.Memo = memo
	obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())
	msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
	if err != nil {
		c.Check(msg, IsNil, Commentf(memo))
		return nil, err
	}
	add, ok := msg.(*MsgAddLiquidity)
	c.Assert(ok, Equals, true, Commentf(memo))
	return add, nil
}

// A RUNE-side add-liquidity memo naming a paired BTC address that the UTXO
// signer cannot pay is rejected when the deposit becomes a MsgAddLiquidity, so
// no LP position is staged against an address withdrawals can never pay.
func (HandlerSuite) TestGetMsgAddLiquidityFromMemoUnpayableAssetAddress(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	payable, unpayable, _ := btcPayabilityTestAddresses()
	for _, tc := range []struct {
		addr    common.Address
		payable bool
	}{
		{payable, true},
		{unpayable, false},
	} {
		add, err := addLiquidityFromMemo(c, w, common.THORChain, common.RuneNative, fmt.Sprintf("+:BTC.BTC:%s", tc.addr))
		if !tc.payable {
			c.Check(err, ErrorMatches, ".*cannot be paid.*", Commentf("%s", tc.addr))
			continue
		}
		c.Assert(err, IsNil, Commentf("%s", tc.addr))
		c.Check(add.AssetAddress.Equals(tc.addr), Equals, true, Commentf("%s", tc.addr))
	}
}

// A paid affiliate's address in an add-liquidity memo becomes an address of the
// affiliate's LP position: its RUNE address if it is a THOR address, otherwise
// its asset address. One the position's withdrawals cannot pay (unpayable, on
// another chain, or on another network) is rejected, for both a RUNE-side and
// an asset-side add. An affiliate with zero basis points gets no position, so
// its address is not checked.
func (HandlerSuite) TestGetMsgAddLiquidityFromMemoUnpayableAffiliateAddress(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	payable, unpayable, otherNetwork := btcPayabilityTestAddresses()
	_, thorBech32m, thorOtherNetwork := thorPayabilityTestAddresses(c)
	for _, runeSide := range []bool{true, false} {
		for _, tc := range []struct {
			addr    common.Address
			bps     string
			payable bool
		}{
			{payable, "100", true},
			{unpayable, "100", false},
			{unpayable, "0", true},
			{GetRandomETHAddress(), "100", false},
			{GetRandomETHAddress(), "0", true},
			// Stagenet and chainnet treat every BTC network as current.
			{otherNetwork, "100", otherNetwork.IsCurrentNetwork(common.BTCChain)},
			{GetRandomTHORAddress(), "100", true},
			{thorOtherNetwork, "100", false},
			{thorBech32m, "100", false},
		} {
			comment := Commentf("%s at %s bps, rune side %v", tc.addr, tc.bps, runeSide)
			chain, asset, paired := common.BTCChain, common.BTCAsset, GetRandomTHORAddress()
			if runeSide {
				chain, asset, paired = common.THORChain, common.RuneNative, payable
			}
			add, err := addLiquidityFromMemo(c, w, chain, asset, fmt.Sprintf("+:BTC.BTC:%s:%s:%s", paired, tc.addr, tc.bps))
			if !tc.payable {
				c.Check(err, ErrorMatches, ".*affiliate address.*cannot be paid.*", comment)
				continue
			}
			c.Assert(err, IsNil, comment)
			c.Check(add.AffiliateAddress.Equals(tc.addr), Equals, true, comment)
		}
	}
}

// The paired THOR address of an asset-side add becomes the RUNE address of the
// LP position. One that does not decode is rejected, so the inbound is refunded.
func (HandlerSuite) TestGetMsgAddLiquidityFromMemoUnpayableRuneAddress(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	payable, bech32mAddr, otherNetwork := thorPayabilityTestAddresses(c)
	for _, tc := range []struct {
		addr    string
		payable bool
	}{
		{payable.String(), true},
		{bech32mAddr.String(), false},
		{otherNetwork.String(), false},
		{"", true},
	} {
		add, err := addLiquidityFromMemo(c, w, common.BTCChain, common.BTCAsset, "+:BTC.BTC:"+tc.addr)
		if !tc.payable {
			c.Check(err, ErrorMatches, ".*rune address.*cannot be paid.*", Commentf(tc.addr))
			continue
		}
		c.Assert(err, IsNil, Commentf(tc.addr))
		c.Check(add.RuneAddress.String(), Equals, tc.addr, Commentf(tc.addr))
	}
}

// Both addresses of a secured-asset position are THOR addresses, so the paired
// one is checked on THORChain and not on the asset's own chain.
func (HandlerSuite) TestGetMsgAddLiquidityFromMemoUnpayableSecuredAssetAddress(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	payable, bech32mAddr, _ := thorPayabilityTestAddresses(c)
	for _, asset := range []common.Asset{common.BTCAsset.GetSecuredAsset(), common.RuneAsset()} {
		for _, addr := range []common.Address{payable, bech32mAddr} {
			comment := Commentf("%s of %s", addr, asset)
			add, err := addLiquidityFromMemo(c, w, common.THORChain, asset, fmt.Sprintf("+:BTC-BTC:%s", addr))
			if addr == bech32mAddr {
				c.Check(err, ErrorMatches, ".*asset address.*cannot be paid on THOR.*", comment)
				continue
			}
			c.Assert(err, IsNil, comment)
			c.Check(add.AssetAddress.Equals(addr), Equals, true, comment)
		}
	}
}

// An XMR add has no known sender. Without a payable refund address in the memo,
// an unpayable affiliate is dropped, since rejecting the add would cost the
// depositor everything. An unpayable address in the memo is not kept on the
// position either. With a payable one, the add is rejected and refunded as on
// any other chain.
func (HandlerSuite) TestGetMsgAddLiquidityFromMemoXMRUnpayableAffiliate(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	xmrAddr, err := GetRandomEd25519PubKey().GetAddress(common.XMRChain)
	c.Assert(err, IsNil)
	thorAddr, thorBech32m, _ := thorPayabilityTestAddresses(c)
	ethAddr := GetRandomETHAddress().String()
	withUnpayable := thorAddr.String() + "/" + unpayableXMRRefundAddresses[0].String()
	withPayable := thorAddr.String() + "/" + xmrAddr.String()
	// a THORName with no THOR alias resolves to an empty affiliate address
	const noAlias = "noalias"
	w.keeper.SetTHORName(w.ctx, NewTHORName(noAlias, w.ctx.BlockHeight()+1000, []THORNameAlias{{Chain: common.ETHChain, Address: GetRandomETHAddress()}}))
	for _, tc := range []struct {
		addrs     string
		aff       string
		expected  common.Address
		assetAddr common.Address
		err       string
	}{
		{addrs: thorAddr.String(), aff: ethAddr},
		{addrs: thorAddr.String(), aff: noAlias},
		{addrs: withUnpayable, aff: ethAddr},
		{addrs: withUnpayable, aff: thorAddr.String(), expected: thorAddr},
		{addrs: thorAddr.String(), aff: thorAddr.String(), expected: thorAddr},
		{addrs: withPayable, aff: thorAddr.String(), expected: thorAddr, assetAddr: xmrAddr},
		{addrs: withPayable, aff: ethAddr, err: ".*affiliate address.*cannot be paid on XMR"},
		{addrs: withPayable, aff: noAlias, err: ".*affiliate address is empty while affiliate basis points is non-zero.*"},
		{addrs: thorBech32m.String(), aff: ethAddr, err: ".*rune address.*cannot be paid on THOR"},
	} {
		comment := Commentf("%s with affiliate %s", tc.addrs, tc.aff)
		tx := GetRandomTx()
		tx.Chain = common.XMRChain
		tx.FromAddress, err = common.NewAddress(common.XMRUnknownSenderAddress(tx.ID.String(), xmrAddr.String()))
		c.Assert(err, IsNil)
		tx.Coins = common.Coins{common.NewCoin(common.XMRAsset, cosmos.NewUint(common.One))}
		tx.Memo = fmt.Sprintf("+:XMR.XMR:%s:%s:100", tc.addrs, tc.aff)
		obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())

		msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
		if tc.err != "" {
			c.Check(err, ErrorMatches, tc.err, comment)
			continue
		}
		c.Assert(err, IsNil, comment)
		add, ok := msg.(*MsgAddLiquidity)
		c.Assert(ok, Equals, true, comment)
		c.Check(add.RuneAddress.Equals(thorAddr), Equals, true, comment)
		c.Check(add.AffiliateAddress.Equals(tc.expected), Equals, true, comment)
		c.Check(add.AffiliateBasisPoints.IsZero(), Equals, tc.expected.IsEmpty(), comment)
		c.Check(add.AssetAddress.Equals(tc.assetAddr), Equals, true, comment)
	}
}

// A savers position has only an asset address, so a paid affiliate needs an
// address on the asset's chain. A THOR address would fail when the deposit
// settles, after a streamed deposit has already committed its sub-swaps.
func (HandlerSuite) TestGetMsgAddLiquidityFromMemoSaversAffiliateAddress(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	payable, _, _ := btcPayabilityTestAddresses()
	for _, tc := range []struct {
		addr     common.Address
		bps      string
		accepted bool
	}{
		{payable, "100", true},
		{GetRandomTHORAddress(), "100", false},
		{GetRandomTHORAddress(), "0", true},
	} {
		comment := Commentf("%s at %s bps", tc.addr, tc.bps)
		add, err := addLiquidityFromMemo(c, w, common.BTCChain, common.BTCAsset, fmt.Sprintf("+:BTC/BTC::%s:%s", tc.addr, tc.bps))
		if !tc.accepted {
			c.Check(err, ErrorMatches, ".*affiliate address.*cannot be paid on BTC.*", comment)
			continue
		}
		c.Assert(err, IsNil, comment)
		c.Check(add.AffiliateAddress.Equals(tc.addr), Equals, true, comment)
	}
}

func (HandlerSuite) TestGetMsgWithdrawFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	tx := GetRandomTx()
	tx.Memo = "withdraw:BTC.BTC:10000"
	if common.RuneAsset().Equals(common.RuneNative) {
		tx.FromAddress = GetRandomTHORAddress()
	}
	obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())
	msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(msg, NotNil)
	_, isWithdraw := msg.(*MsgWithdrawLiquidity)
	c.Assert(isWithdraw, Equals, true)
}

func (HandlerSuite) TestGetMsgMigrationFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	tx := GetRandomTx()
	tx.Memo = "migrate:10"
	obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())
	msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(msg, NotNil)
	_, isMigrate := msg.(*MsgMigrate)
	c.Assert(isMigrate, Equals, true)
}

func (HandlerSuite) TestGetMsgBondFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	tx := GetRandomTx()
	tx.Coins = common.Coins{
		common.NewCoin(common.RuneAsset(), cosmos.NewUint(100*common.One)),
	}
	tx.Memo = "bond:" + GetRandomBech32Addr().String()
	obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())
	msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(msg, NotNil)
	_, isBond := msg.(*MsgBond)
	c.Assert(isBond, Equals, true)
}

func (HandlerSuite) TestGetMsgUnBondFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	tx := GetRandomTx()
	tx.Coins = common.Coins{
		common.NewCoin(common.RuneAsset(), cosmos.NewUint(100*common.One)),
	}
	tx.Memo = "unbond:" + GetRandomTHORAddress().String() + ":1000"
	obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())
	msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
	c.Assert(err, IsNil)
	c.Assert(msg, NotNil)
	_, isUnBond := msg.(*MsgUnBond)
	c.Assert(isUnBond, Equals, true)
}

func (HandlerSuite) TestGetMsgReBondFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	tx := GetRandomTx()
	tx.Coins = common.Coins{
		common.NewCoin(common.RuneAsset(), cosmos.NewUint(100*common.One)),
	}
	for _, template := range []string{
		"rebond:%s:%s:123456789",
		"rebond:%s:%s:0",
		"rebond:%s:%s",
	} {
		tx.Memo = fmt.Sprintf(
			template,
			GetRandomTHORAddress().String(),
			GetRandomTHORAddress().String(),
		)
		obTx := NewObservedTx(tx, w.ctx.BlockHeight(), GetRandomPubKey(), w.ctx.BlockHeight())
		msg, err := processOneTxIn(w.ctx, w.keeper, obTx, w.activeNodeAccount.NodeAddress)
		c.Assert(err, IsNil)
		c.Assert(msg, NotNil)
		_, isReBond := msg.(*MsgReBond)
		c.Assert(isReBond, Equals, true)
	}
}

func (HandlerSuite) TestGetMsgLiquidityFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	// provide DOGE, however THORNode send T-CAN as coin , which is incorrect, should result in an error
	m, err := ParseMemo(GetCurrentVersion(), fmt.Sprintf("add:DOGE.DOGE:%s", GetRandomRUNEAddress()))
	c.Assert(err, IsNil)
	lpMemo, ok := m.(AddLiquidityMemo)
	c.Assert(ok, Equals, true)
	tcanAsset, err := common.NewAsset("DOGE.TCAN-014")
	c.Assert(err, IsNil)
	runeAsset := common.RuneAsset()
	c.Assert(err, IsNil)

	txin := common.NewObservedTx(
		common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.ETHChain,
			Coins: common.Coins{
				common.NewCoin(tcanAsset,
					cosmos.NewUint(100*common.One)),
				common.NewCoin(runeAsset,
					cosmos.NewUint(100*common.One)),
			},
			Memo:        m.String(),
			FromAddress: GetRandomDOGEAddress(),
			ToAddress:   GetRandomDOGEAddress(),
			Gas: common.Gas{
				common.NewCoin(common.DOGEAsset, cosmos.NewUint(10000)),
			},
		},
		1024,
		common.EmptyPubKey, 1024,
	)

	msg, err := getMsgAddLiquidityFromMemo(w.ctx, lpMemo, txin, GetRandomBech32Addr())
	c.Assert(msg, NotNil)
	c.Assert(err, IsNil)

	// Asymentic liquidity provision should works fine, only RUNE
	txin.Tx.Coins = common.Coins{
		common.NewCoin(runeAsset,
			cosmos.NewUint(100*common.One)),
	}

	// provide only rune should be fine
	msg1, err1 := getMsgAddLiquidityFromMemo(w.ctx, lpMemo, txin, GetRandomBech32Addr())
	c.Assert(msg1, NotNil)
	c.Assert(err1, IsNil)

	dogeAsset, err := common.NewAsset("DOGE.DOGE")
	c.Assert(err, IsNil)
	txin.Tx.Coins = common.Coins{
		common.NewCoin(dogeAsset,
			cosmos.NewUint(100*common.One)),
	}

	// provide only token(DOGE) should be fine
	msg2, err2 := getMsgAddLiquidityFromMemo(w.ctx, lpMemo, txin, GetRandomBech32Addr())
	c.Assert(msg2, NotNil)
	c.Assert(err2, IsNil)

	lokiAsset, _ := common.NewAsset("DOGE.LOKI")
	// Make sure the RUNE Address and Asset Address set correctly
	txin.Tx.Coins = common.Coins{
		common.NewCoin(runeAsset,
			cosmos.NewUint(100*common.One)),
		common.NewCoin(lokiAsset,
			cosmos.NewUint(100*common.One)),
	}

	runeAddr := GetRandomRUNEAddress()
	lokiAddLiquidityMemo, err := ParseMemo(GetCurrentVersion(), fmt.Sprintf("add:DOGE.LOKI:%s", runeAddr))
	c.Assert(err, IsNil)
	msg4, err4 := getMsgAddLiquidityFromMemo(w.ctx, lokiAddLiquidityMemo.(AddLiquidityMemo), txin, GetRandomBech32Addr())
	c.Assert(err4, IsNil)
	c.Assert(msg4, NotNil)
	msgAddLiquidity, ok := msg4.(*MsgAddLiquidity)
	c.Assert(ok, Equals, true)
	c.Assert(msgAddLiquidity, NotNil)
	c.Assert(msgAddLiquidity.RuneAddress, Equals, runeAddr)
	c.Assert(msgAddLiquidity.AssetAddress, Equals, txin.Tx.FromAddress)

	// Monero asset-side observations do not know the sender, so the
	// constructed liquidity message should leave AssetAddress empty and rely on
	// the RUNE-side memo address for staged LP reconciliation.
	xmrAddr, err := GetRandomEd25519PubKey().GetAddress(common.XMRChain)
	c.Assert(err, IsNil)
	xmrUnknown, err := common.NewAddress(common.XMRUnknownSenderAddress(GetRandomTxHash().String(), xmrAddr.String()))
	c.Assert(err, IsNil)
	xmrMemo, err := ParseMemo(GetCurrentVersion(), fmt.Sprintf("add:XMR.XMR:%s", GetRandomRUNEAddress()))
	c.Assert(err, IsNil)
	xmrTxIn := common.NewObservedTx(
		common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.XMRChain,
			Coins:       common.Coins{common.NewCoin(common.XMRAsset, cosmos.NewUint(100*common.One))},
			Memo:        xmrMemo.String(),
			FromAddress: xmrUnknown,
			ToAddress:   xmrAddr,
			Gas:         common.Gas{common.NewCoin(common.XMRAsset, cosmos.NewUint(1))},
		},
		1024,
		common.EmptyPubKey, 1024,
	)
	xmrMsg, err := getMsgAddLiquidityFromMemo(w.ctx, xmrMemo.(AddLiquidityMemo), xmrTxIn, GetRandomBech32Addr())
	c.Assert(err, IsNil)
	c.Assert(xmrMsg, NotNil)
	xmrAddLiquidity, ok := xmrMsg.(*MsgAddLiquidity)
	c.Assert(ok, Equals, true)
	c.Assert(xmrAddLiquidity.AssetAddress, Equals, common.NoAddress)
}

func (HandlerSuite) TestMsgLeaveFromMemo(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	addr := types.GetRandomBech32Addr()
	txin := common.NewObservedTx(
		common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.ETHChain,
			Coins:       common.Coins{common.NewCoin(common.RuneAsset(), cosmos.NewUint(1))},
			Memo:        fmt.Sprintf("LEAVE:%s", addr.String()),
			FromAddress: GetRandomDOGEAddress(),
			ToAddress:   GetRandomDOGEAddress(),
			Gas: common.Gas{
				common.NewCoin(common.DOGEAsset, cosmos.NewUint(10000)),
			},
		},
		1024,
		common.EmptyPubKey, 1024,
	)

	msg, err := processOneTxIn(w.ctx, w.keeper, txin, addr)
	c.Assert(err, IsNil)
	msgV, ok := msg.(sdk.HasValidateBasic)
	c.Assert(ok, Equals, true)
	c.Check(msgV.ValidateBasic(), IsNil)
}

func (s *HandlerSuite) TestReserveContributor(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)
	addr := types.GetRandomBech32Addr()
	txin := common.NewObservedTx(
		common.Tx{
			ID:          GetRandomTxHash(),
			Chain:       common.ETHChain,
			Coins:       common.Coins{common.NewCoin(common.RuneAsset(), cosmos.NewUint(1))},
			Memo:        "reserve",
			FromAddress: GetRandomDOGEAddress(),
			ToAddress:   GetRandomDOGEAddress(),
			Gas: common.Gas{
				common.NewCoin(common.DOGEAsset, cosmos.NewUint(10000)),
			},
		},
		1024,
		GetRandomPubKey(), 1024,
	)

	msg, err := processOneTxIn(w.ctx, w.keeper, txin, addr)
	c.Assert(err, IsNil)
	msgV, ok := msg.(sdk.HasValidateBasic)
	c.Assert(ok, Equals, true)
	c.Check(msgV.ValidateBasic(), IsNil)
	_, isReserve := msg.(*MsgReserveContributor)
	c.Assert(isReserve, Equals, true)
}

func (s *HandlerSuite) TestMsgServer(c *C) {
	ctx, mgr := setupManagerForTest(c)
	newMsgServer := NewMsgServerImpl(mgr)
	ctx = ctx.WithBlockHeight(1024)
	msg := NewMsgNetworkFee(1024, common.ETHChain, 1, 10000, GetRandomBech32Addr())
	result, err := newMsgServer.NetworkFee(ctx, msg)
	c.Check(err, NotNil)
	c.Check(errors.Is(err, se.ErrUnauthorized), Equals, true)
	c.Check(result, IsNil)
	na := GetRandomValidatorNode(NodeActive)
	c.Assert(mgr.Keeper().SetNodeAccount(ctx, na), IsNil)
	FundModule(c, ctx, mgr.Keeper(), BondName, 10*common.One)
	result, err = newMsgServer.SetVersion(ctx, NewMsgSetVersion("0.1.0", na.NodeAddress))
	c.Assert(err, IsNil)
	c.Assert(result, NotNil)
}

func (s *HandlerSuite) TestFuzzyMatching(c *C) {
	ctx, mgr := setupManagerForTest(c)
	k := mgr.Keeper()
	p1 := NewPool()
	p1.Asset = common.DOGEAsset
	p1.BalanceRune = cosmos.NewUint(10 * common.One)
	c.Assert(k.SetPool(ctx, p1), IsNil)

	// real USDT
	p2 := NewPool()
	p2.Asset, _ = common.NewAsset("ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	p2.BalanceRune = cosmos.NewUint(80 * common.One)
	c.Assert(k.SetPool(ctx, p2), IsNil)

	// fake USDT, attempt to clone end of contract address
	p3 := NewPool()
	p3.Asset, _ = common.NewAsset("ETH.USDT-0XD084B83C305DAFD76AE3E1B4E1F1FE213D831EC7")
	p3.BalanceRune = cosmos.NewUint(20 * common.One)
	c.Assert(k.SetPool(ctx, p3), IsNil)

	// fake USDT, bad contract address
	p4 := NewPool()
	p4.Asset, _ = common.NewAsset("ETH.USDT-0XD084B83C305DAFD76AE3E1B4E1F1FE2ECCCB3988")
	p4.BalanceRune = cosmos.NewUint(20 * common.One)
	c.Assert(k.SetPool(ctx, p4), IsNil)

	// fake USDT, on different chain
	p5 := NewPool()
	p5.Asset, _ = common.NewAsset("BSC.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	p5.BalanceRune = cosmos.NewUint(30 * common.One)
	c.Assert(k.SetPool(ctx, p5), IsNil)

	// fake USDT, right contract address, wrong ticker
	p6 := NewPool()
	p6.Asset, _ = common.NewAsset("ETH.UST-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	p6.BalanceRune = cosmos.NewUint(90 * common.One)
	c.Assert(k.SetPool(ctx, p6), IsNil)

	result := fuzzyAssetMatch(ctx, k, p1.Asset)
	c.Check(result.Equals(p1.Asset), Equals, true)
	result = fuzzyAssetMatch(ctx, k, p6.Asset)
	c.Check(result.Equals(p6.Asset), Equals, true)

	check, _ := common.NewAsset("ETH.USDT")
	result = fuzzyAssetMatch(ctx, k, check)
	c.Check(result.Equals(p2.Asset), Equals, true)
	check, _ = common.NewAsset("ETH.USDT-")
	result = fuzzyAssetMatch(ctx, k, check)
	c.Check(result.Equals(p2.Asset), Equals, true)
	check, _ = common.NewAsset("ETH.USDT-1EC7")
	result = fuzzyAssetMatch(ctx, k, check)
	c.Check(result.Equals(p2.Asset), Equals, true)

	check, _ = common.NewAsset("ETH/USDT-1EC7")
	result = fuzzyAssetMatch(ctx, k, check)
	c.Check(result.Synth, Equals, true)
	c.Check(result.Equals(p2.Asset.GetSyntheticAsset()), Equals, true)

	check, _ = common.NewAsset("ETH~USDT")
	result = fuzzyAssetMatch(ctx, k, check)
	c.Check(result.Synth, Equals, false)
	c.Check(result.Trade, Equals, true)
	c.Check(result.Equals(p2.Asset.GetTradeAsset()), Equals, true)
}

func (s *HandlerSuite) TestMemoFetchAddress(c *C) {
	ctx, k := setupKeeperForTest(c)

	thorAddr := GetRandomTHORAddress()
	name := NewTHORName("hello", 50, []THORNameAlias{{Chain: common.THORChain, Address: thorAddr}})
	k.SetTHORName(ctx, name)

	dogeAddr := GetRandomDOGEAddress()
	addr, err := FetchAddress(ctx, k, dogeAddr.String(), common.ETHChain)
	c.Assert(err, IsNil)
	c.Check(addr.Equals(dogeAddr), Equals, true)

	addr, err = FetchAddress(ctx, k, "hello", common.THORChain)
	c.Assert(err, IsNil)
	c.Check(addr.Equals(thorAddr), Equals, true)

	addr, err = FetchAddress(ctx, k, "hello.thor", common.THORChain)
	c.Assert(err, IsNil)
	c.Check(addr.Equals(thorAddr), Equals, true)
}

func (s *HandlerSuite) TestExternalAssetMatch(c *C) {
	c.Check(externalAssetMatch(common.ETHChain, "7a0"), Equals, "0xd601c6A3a36721320573885A8d8420746dA3d7A0")
	c.Check(externalAssetMatch(common.ETHChain, "foobar"), Equals, "foobar")
	c.Check(externalAssetMatch(common.ETHChain, "3"), Equals, "3")
	c.Check(externalAssetMatch(common.ETHChain, ""), Equals, "")
	c.Check(externalAssetMatch(common.BTCChain, "foo"), Equals, "foo")
}

func (HandlerSuite) TestGetMsgAddLiquidityFromMemoXMRAssetAddress(c *C) {
	w := getHandlerTestWrapper(c, 1, true, false)

	thorAddr := GetRandomTHORAddress()
	xmrAddr, err := GetRandomEd25519PubKey().GetAddress(common.XMRChain)
	c.Assert(err, IsNil)
	unknownSender, err := common.NewAddress(common.XMRUnknownSenderAddress(GetRandomTxHash().String(), xmrAddr.String()))
	c.Assert(err, IsNil)

	m, err := ParseMemo(GetCurrentVersion(), fmt.Sprintf("+:XMR.XMR:%s/%s", thorAddr, xmrAddr))
	c.Assert(err, IsNil)
	lpMemo, ok := m.(AddLiquidityMemo)
	c.Assert(ok, Equals, true)

	txin := common.NewObservedTx(
		common.Tx{
			ID:    GetRandomTxHash(),
			Chain: common.XMRChain,
			Coins: common.Coins{
				common.NewCoin(common.XMRAsset, cosmos.NewUint(100*common.One)),
			},
			Memo:        lpMemo.String(),
			FromAddress: unknownSender,
			ToAddress:   GetRandomTHORAddress(),
			Gas: common.Gas{
				common.NewCoin(common.XMRAsset, cosmos.NewUint(10000)),
			},
		},
		1024,
		common.EmptyPubKey, 1024,
	)

	// memo-registered asset address becomes the LP asset address in place of
	// the unrecoverable XMR sender
	msg, err := getMsgAddLiquidityFromMemo(w.ctx, lpMemo, txin, GetRandomBech32Addr())
	c.Assert(err, IsNil)
	addMsg, ok := msg.(*MsgAddLiquidity)
	c.Assert(ok, Equals, true)
	c.Check(addMsg.AssetAddress.String(), Equals, xmrAddr.String())
	c.Check(addMsg.RuneAddress.String(), Equals, thorAddr.String())

	// without a memo asset address the unknown marker still resolves to absent
	m, err = ParseMemo(GetCurrentVersion(), fmt.Sprintf("+:XMR.XMR:%s", thorAddr))
	c.Assert(err, IsNil)
	lpMemo, ok = m.(AddLiquidityMemo)
	c.Assert(ok, Equals, true)
	msg, err = getMsgAddLiquidityFromMemo(w.ctx, lpMemo, txin, GetRandomBech32Addr())
	c.Assert(err, IsNil)
	addMsg, ok = msg.(*MsgAddLiquidity)
	c.Assert(ok, Equals, true)
	c.Check(addMsg.AssetAddress.IsEmpty(), Equals, true)
}
