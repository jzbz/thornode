package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/gorilla/mux"

	autocliv1 "cosmossdk.io/api/cosmos/autocli/v1"
	reflectionv1 "cosmossdk.io/api/cosmos/reflection/v1"
	"cosmossdk.io/client/v2/autocli"
	"cosmossdk.io/core/appmodule"
	"cosmossdk.io/log"
	"cosmossdk.io/store/rootmulti"
	storetypes "cosmossdk.io/store/types"
	"cosmossdk.io/x/upgrade"
	upgradekeeper "cosmossdk.io/x/upgrade/keeper"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v2/types"
	abci "github.com/cometbft/cometbft/abci/types"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtlocal "github.com/cometbft/cometbft/rpc/client/local"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	nodeservice "github.com/cosmos/cosmos-sdk/client/grpc/node"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	runtimeservices "github.com/cosmos/cosmos-sdk/runtime/services"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/cosmos/cosmos-sdk/server/api"
	"github.com/cosmos/cosmos-sdk/server/config"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/cosmos/cosmos-sdk/version"
	"github.com/cosmos/cosmos-sdk/x/auth"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authcodec "github.com/cosmos/cosmos-sdk/x/auth/codec"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	"github.com/cosmos/cosmos-sdk/x/auth/migrations/legacytx"
	authsims "github.com/cosmos/cosmos-sdk/x/auth/simulation"
	"github.com/cosmos/cosmos-sdk/x/auth/tx"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	txmodule "github.com/cosmos/cosmos-sdk/x/auth/tx/config"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/bank"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/consensus"
	consensusparamkeeper "github.com/cosmos/cosmos-sdk/x/consensus/keeper"
	consensusparamtypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	"github.com/cosmos/cosmos-sdk/x/genutil"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	"github.com/cosmos/cosmos-sdk/x/mint"
	mintkeeper "github.com/cosmos/cosmos-sdk/x/mint/keeper"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/cosmos/cosmos-sdk/x/params"
	paramskeeper "github.com/cosmos/cosmos-sdk/x/params/keeper"
	paramstypes "github.com/cosmos/cosmos-sdk/x/params/types"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cast"

	"github.com/CosmWasm/wasmd/x/wasm"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"gitlab.com/thorchain/thornode/v3/app/blocktime"
	"gitlab.com/thorchain/thornode/v3/app/divergence"
	appparams "gitlab.com/thorchain/thornode/v3/app/params"
	thornodeconfig "gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	thorlog "gitlab.com/thorchain/thornode/v3/log"
	"gitlab.com/thorchain/thornode/v3/openapi"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
	thorchainkeeper "gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	thorchainkeeperabci "gitlab.com/thorchain/thornode/v3/x/thorchain/keeper/abci"
	thorchainkeeperv1 "gitlab.com/thorchain/thornode/v3/x/thorchain/keeper/v1"
	thorchaintypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"

	"gitlab.com/thorchain/thornode/v3/x/denom"
	denomkeeper "gitlab.com/thorchain/thornode/v3/x/denom/keeper"
	denomtypes "gitlab.com/thorchain/thornode/v3/x/denom/types"

	"gitlab.com/thorchain/thornode/v3/x/scheduler"
	schedulerkeeper "gitlab.com/thorchain/thornode/v3/x/scheduler/keeper"
	schedulertypes "gitlab.com/thorchain/thornode/v3/x/scheduler/types"

	evm "github.com/cosmos/evm/encoding/codec"
	"github.com/cosmos/evm/ethereum/eip712"
)

const (
	appName = "thornode"
	NodeDir = ".thornode"
)

// These constants are derived from the above variables.
// These are the ones we will want to use in the code, based on
// any overrides above
var (
	// DefaultNodeHome default home directories for appd
	DefaultNodeHome = os.ExpandEnv("$HOME/") + NodeDir
)

// module account permissions
var maccPerms = map[string][]string{
	authtypes.FeeCollectorName:       nil,
	minttypes.ModuleName:             {authtypes.Minter},
	stakingtypes.BondedPoolName:      {authtypes.Burner, authtypes.Staking},
	stakingtypes.NotBondedPoolName:   {authtypes.Burner, authtypes.Staking},
	thorchain.ModuleName:             {authtypes.Minter, authtypes.Burner},
	thorchain.AsgardName:             {},
	thorchain.BondName:               {},
	thorchain.ReserveName:            {},
	thorchain.LendingName:            {},
	thorchain.AffiliateCollectorName: {},
	thorchain.TreasuryName:           {},
	thorchain.RUNEPoolName:           {},
	wasmtypes.ModuleName:             {authtypes.Burner},
	denomtypes.ModuleName:            {authtypes.Minter, authtypes.Burner},
	schedulertypes.ModuleName:        {},
	thorchain.TCYClaimingName:        {},
	thorchain.TCYStakeName:           {},
	thorchain.POLReserveName:         {},
	thorchain.StableReserveName:      {},
}

var (
	_ runtime.AppI            = (*THORChainApp)(nil)
	_ servertypes.Application = (*THORChainApp)(nil)
)

// ChainApp extended ABCI application
type THORChainApp struct {
	*baseapp.BaseApp
	legacyAmino       *codec.LegacyAmino
	appCodec          codec.Codec
	txConfig          client.TxConfig
	interfaceRegistry types.InterfaceRegistry

	// keys to access the substores
	keys  map[string]*storetypes.KVStoreKey
	tkeys map[string]*storetypes.TransientStoreKey

	// keepers
	AccountKeeper         authkeeper.AccountKeeper
	BankKeeper            bankkeeper.BaseKeeper
	StakingKeeper         *stakingkeeper.Keeper
	MintKeeper            mintkeeper.Keeper
	UpgradeKeeper         *upgradekeeper.Keeper
	ParamsKeeper          paramskeeper.Keeper //nolint:staticcheck // deprecated TODO: SDK 0.53 cleanup
	ConsensusParamsKeeper consensusparamkeeper.Keeper

	ThorchainKeeper  thorchainkeeper.Keeper
	EnshrinedBifrost *ebifrost.EnshrinedBifrost

	DenomKeeper      denomkeeper.Keeper
	msgServiceRouter *MsgServiceRouter // router for redirecting Msg service messages
	WasmKeeper       wasmkeeper.Keeper
	SchedulerKeeper  schedulerkeeper.Keeper

	// the module manager
	ModuleManager      *module.Manager
	BasicModuleManager module.BasicManager

	// simulation manager
	sm *module.SimulationManager

	// module configurator
	configurator module.Configurator
	once         sync.Once

	// restQueryViaGRPC routes REST (grpc-gateway) queries through the in-process
	// gRPC server instead of the comet ABCI query path (app.toml api.query-via-grpc)
	restQueryViaGRPC bool

	// divergence is the node-local app-hash divergence recorder, nil unless
	// EnableDivergenceDiagnostics ran. All its methods are nil-safe.
	divergence *divergence.Diagnostics

	// queryCache serves repeated external queries for one height from memory
	// (nil = disabled); see query_cache.go and EnableQueryCache
	queryCache *queryCache
}

// mergedProtoRegistry builds the gogo/protov2 merged registry once per
// process. Proto files register only in package init, so every call would
// rebuild the same registry; app tests construct many apps.
var mergedProtoRegistry = sync.OnceValues(proto.MergedRegistry)

// NewChainApp returns a reference to an initialized ChainApp.
func NewChainApp(
	logger log.Logger,
	db dbm.DB,
	traceStore io.Writer,
	loadLatest bool,
	appOpts servertypes.AppOptions,
	wasmOpts []wasmkeeper.Option,
	baseAppOptions ...func(*baseapp.BaseApp),
) *THORChainApp {
	ebifrostConfig, err := ebifrost.ReadEBifrostConfig(appOpts)
	if err != nil {
		panic(fmt.Sprintf("error while reading ebifrost config: %s", err))
	}

	wasmtypes.MaxWasmSize = WasmMaxSize
	ec := appparams.MakeEncodingConfig()
	interfaceRegistry := ec.InterfaceRegistry
	// This is needed for the EIP712 txs because currently is using
	// the deprecated method legacytx.StdSignBytes
	legacytx.RegressionTestingAminoCodec = ec.Amino
	eip712.SetEncodingConfig(ec.Amino, interfaceRegistry, 1)
	evm.RegisterLegacyAminoCodec(ec.Amino)
	evm.RegisterInterfaces(interfaceRegistry)

	// Below we could construct and set an application specific mempool and
	// ABCI 1.0 PrepareProposal and ProcessProposal handlers. These defaults are
	// already set in the SDK's BaseApp, this shows an example of how to override
	// them.
	//
	// Example:
	//
	// bApp := baseapp.NewBaseApp(...)
	// nonceMempool := mempool.NewSenderNonceMempool()
	// abciPropHandler := NewDefaultProposalHandler(nonceMempool, bApp)
	//
	// bApp.SetMempool(nonceMempool)
	// bApp.SetPrepareProposal(abciPropHandler.PrepareProposalHandler())
	// bApp.SetProcessProposal(abciPropHandler.ProcessProposalHandler())
	//
	// Alternatively, you can construct BaseApp options, append those to
	// baseAppOptions and pass them to NewBaseApp.
	//
	// Example:
	//
	// prepareOpt = func(app *baseapp.BaseApp) {
	// 	abciPropHandler := baseapp.NewDefaultProposalHandler(nonceMempool, app)
	// 	app.SetPrepareProposal(abciPropHandler.PrepareProposalHandler())
	// }
	// baseAppOptions = append(baseAppOptions, prepareOpt)

	// create and set dummy vote extension handler
	// voteExtOp := func(bApp *baseapp.BaseApp) {
	//	voteExtHandler := NewVoteExtensionHandler()
	//	voteExtHandler.SetHandlers(bApp)
	// }
	// baseAppOptions = append(baseAppOptions, voteExtOp)

	bApp := baseapp.NewBaseApp(appName, logger, db, ec.TxConfig.TxDecoder(), baseAppOptions...)
	bApp.SetCommitMultiStoreTracer(traceStore)
	bApp.SetVersion(version.Version)

	bApp.SetTxEncoder(ec.TxConfig.TxEncoder())

	keys := storetypes.NewKVStoreKeys(
		authtypes.StoreKey,
		banktypes.StoreKey,
		stakingtypes.StoreKey,
		minttypes.StoreKey,
		paramstypes.StoreKey,
		consensusparamtypes.StoreKey,
		upgradetypes.StoreKey,
		// non sdk store keys
		thorchaintypes.StoreKey,
		wasmtypes.StoreKey,
		denomtypes.StoreKey,
		schedulertypes.StoreKey,
	)

	tkeys := storetypes.NewTransientStoreKeys(paramstypes.TStoreKey)

	// register streaming services
	if err = bApp.RegisterStreamingServices(appOpts, keys); err != nil {
		panic(err)
	}

	app := &THORChainApp{
		BaseApp:           bApp,
		legacyAmino:       ec.Amino,
		appCodec:          ec.Codec,
		txConfig:          ec.TxConfig,
		interfaceRegistry: interfaceRegistry,
		keys:              keys,
		tkeys:             tkeys,
		msgServiceRouter:  NewMsgServiceRouter(bApp.MsgServiceRouter()),
	}
	app.SetInterfaceRegistry(interfaceRegistry)

	app.ParamsKeeper = initParamsKeeper(
		app.appCodec,
		app.legacyAmino,
		keys[paramstypes.StoreKey],
		tkeys[paramstypes.TStoreKey],
	)

	// set the BaseApp's parameter store
	app.ConsensusParamsKeeper = consensusparamkeeper.NewKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[consensusparamtypes.StoreKey]),
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
		runtime.EventService{},
	)
	bApp.SetParamStore(app.ConsensusParamsKeeper.ParamsStore)

	// add keepers

	app.AccountKeeper = authkeeper.NewAccountKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[authtypes.StoreKey]),
		authtypes.ProtoBaseAccount,
		maccPerms,
		authcodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		sdk.GetConfig().GetBech32AccountAddrPrefix(),
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
	)
	app.BankKeeper = bankkeeper.NewBaseKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[banktypes.StoreKey]),
		app.AccountKeeper,
		BlockedAddresses(),
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
		thorlog.WithWindowCapture(logger), // bank logs via this, not ctx.Logger()
	)

	txSigningOptions, err := tx.NewDefaultSigningOptions()
	if err != nil {
		panic(err)
	}
	thorchaintypes.DefineCustomGetSigners(txSigningOptions)
	txConfig, err := appparams.TxConfig(app.appCodec, txmodule.NewBankKeeperCoinMetadataQueryFn(app.BankKeeper))
	if err != nil {
		panic(err)
	}
	app.txConfig = txConfig

	app.StakingKeeper = stakingkeeper.NewKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[stakingtypes.StoreKey]),
		app.AccountKeeper,
		app.BankKeeper,
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
		authcodec.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()),
		authcodec.NewBech32Codec(sdk.GetConfig().GetBech32ConsensusAddrPrefix()),
	)
	app.MintKeeper = mintkeeper.NewKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[minttypes.StoreKey]),
		app.StakingKeeper,
		app.AccountKeeper,
		app.BankKeeper,
		authtypes.FeeCollectorName,
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
	)

	// get skipUpgradeHeights from the app options
	skipUpgradeHeights := map[int64]bool{}
	for _, h := range cast.ToIntSlice(appOpts.Get(server.FlagUnsafeSkipUpgrades)) {
		skipUpgradeHeights[int64(h)] = true
	}
	homePath := cast.ToString(appOpts.Get(flags.FlagHome))
	// set the governance module account as the authority for conducting upgrades
	app.UpgradeKeeper = upgradekeeper.NewKeeper(
		skipUpgradeHeights,
		runtime.NewKVStoreService(keys[upgradetypes.StoreKey]),
		app.appCodec,
		homePath,
		app.BaseApp,
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
	)

	app.ThorchainKeeper = thorchainkeeperv1.NewKeeper(
		app.appCodec, keys[thorchaintypes.StoreKey], app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper,
	)

	wasmDir := filepath.Join(homePath, "data") // "wasm" subdirectory created here
	nodeConfig, err := wasm.ReadNodeConfig(appOpts)
	if err != nil {
		panic(fmt.Sprintf("error while reading wasm config: %s", err))
	}

	grpcQuerier := wasmkeeper.AcceptListGrpcQuerier(
		wasmAcceptedQueries,
		app.BaseApp.GRPCQueryRouter(),
		app.appCodec,
	)
	wrappedGrpcQuerier := func(ctx sdk.Context, request *wasmvmtypes.GrpcQuery) (proto.Message, error) {
		ctx = ctx.WithValue(constants.CtxWASMQuery, true)
		return grpcQuerier(ctx, request)
	}

	wasmOpts = append(
		wasmOpts,
		wasmkeeper.WithQueryPlugins(
			&wasmkeeper.QueryPlugins{
				Grpc:   wrappedGrpcQuerier,
				Custom: app.cosmosKVQuery,
			},
		),
		wasmkeeper.WithGasRegister(WasmGasRegister),
	)

	// The last arguments can contain custom message handlers, and custom query handlers,
	// if we want to allow any custom callbacks
	app.WasmKeeper = wasmkeeper.NewKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[wasmtypes.StoreKey]),
		app.AccountKeeper,
		NewWasmBankKeeper(app.BankKeeper),
		app.StakingKeeper,
		nil, nil, nil, nil, nil, nil,
		app.MsgServiceRouter(),
		app.BaseApp.GRPCQueryRouter(),
		wasmDir,
		nodeConfig,
		wasmtypes.VMConfig{},
		wasmkeeper.BuiltInCapabilities(),
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
		wasmOpts...,
	)

	app.DenomKeeper = denomkeeper.NewKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[denomtypes.StoreKey]),
		app.AccountKeeper,
		app.BankKeeper.WithMintCoinsRestriction(denomtypes.NewDenomMintCoinsRestriction()),
		// x/denom Msgs are only valid when dispatched by an approved CosmWasm
		// contract, which the Msg server verifies with the wasm keeper.
		&app.WasmKeeper,
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
	)

	// --- Module Options ---
	telemetryEnabled := cast.ToBool(appOpts.Get("telemetry.enabled"))
	telemetryConfig := thornodeconfig.GetThornode().Telemetry
	testApp := cast.ToBool(appOpts.Get(TestApp))

	tracer, err := thorchain.NewTracer(thorchain.TraceConfig{
		TraceManagers:  telemetryConfig.TraceManagers,
		TraceHandlers:  telemetryConfig.TraceHandlers,
		TraceContracts: telemetryConfig.TraceContracts,
		TracePayloads:  telemetryConfig.TracePayloads,
	}, telemetryEnabled, prometheus.DefaultRegisterer)
	if err != nil {
		logger.Error("failed to initialize execution tracer; tracing disabled", "error", err)
		tracer = &thorchain.Tracer{}
	}

	tracingWasmKeeper := schedulerkeeper.NewTracingWasmKeeper(
		wasmkeeper.NewDefaultPermissionKeeper(&app.WasmKeeper),
		tracer,
	)
	app.SchedulerKeeper = schedulerkeeper.NewKeeper(
		app.appCodec,
		runtime.NewKVStoreService(keys[schedulertypes.StoreKey]),
		tracingWasmKeeper,
		app.ThorchainKeeper,
		authtypes.NewModuleAddress(thorchain.ModuleName).String(),
	)

	// default true when the key is absent (e.g. preserved pre-upgrade app.toml);
	// routing degrades to ABCI on its own if the gRPC server is not running
	app.restQueryViaGRPC = true
	if v := appOpts.Get("api.query-via-grpc"); v != nil {
		app.restQueryViaGRPC = cast.ToBool(v)
	}

	mgrs := thorchain.NewManagers(app.ThorchainKeeper, app.appCodec, keys[thorchaintypes.StoreKey], app.BankKeeper, app.AccountKeeper, app.UpgradeKeeper, app.WasmKeeper, tracer)
	app.msgServiceRouter.AddCustomRoute("cosmos.bank.v1beta1.Msg", thorchain.NewBankSendHandler(thorchain.NewSendHandler(mgrs)))

	thorchainModule := thorchain.NewAppModule(mgrs, telemetryEnabled, testApp)

	app.EnshrinedBifrost = ebifrost.NewEnshrinedBifrost(app.appCodec, logger, ebifrostConfig)
	app.EnshrinedBifrost.SetBlockTimeMs(app.ThorchainKeeper.GetBlockTimeMs)

	defaultProposalHandler := baseapp.NewDefaultProposalHandler(bApp.Mempool(), bApp)
	eBifrostProposalHandler := thorchainkeeperabci.NewProposalHandler(
		&app.ThorchainKeeper,
		app.EnshrinedBifrost,
		interfaceRegistry,
		defaultProposalHandler.PrepareProposalHandler(),
		defaultProposalHandler.ProcessProposalHandler(),
	)

	bApp.SetPrepareProposal(wrapPrepareProposal(eBifrostProposalHandler.PrepareProposal))
	bApp.SetProcessProposal(eBifrostProposalHandler.ProcessProposal)
	setPrepareCheckStater(bApp, app.prepareCheckState)

	// NOTE: Any module instantiated in the module manager that is later modified
	// must be passed by reference here.
	authModule := auth.NewAppModule(app.appCodec, app.AccountKeeper, authsims.RandomGenesisAccounts, app.GetSubspace(authtypes.ModuleName))
	bankModule := bank.NewAppModule(app.appCodec, app.BankKeeper, app.AccountKeeper, app.GetSubspace(banktypes.ModuleName))
	consensusModule := consensus.NewAppModule(app.appCodec, app.ConsensusParamsKeeper)
	genutilModule := genutil.NewAppModule(app.AccountKeeper, app.StakingKeeper, app, txConfig)
	paramsModule := params.NewAppModule(app.ParamsKeeper) //nolint:staticcheck // deprecated TODO: SDK 0.53 cleanup
	upgradeModule := upgrade.NewAppModule(app.UpgradeKeeper, app.AccountKeeper.AddressCodec())
	wasmModule := wasm.NewAppModule(
		app.appCodec,
		&app.WasmKeeper,
		app.StakingKeeper,
		app.AccountKeeper,
		app.BankKeeper,
		app.MsgServiceRouter().MsgServiceRouter,
		app.GetSubspace(wasmtypes.ModuleName),
	)
	customWasmModule := NewCustomWasmModule(&wasmModule)
	denomModule := denom.NewAppModule(app.appCodec, app.DenomKeeper, app.AccountKeeper, app.BankKeeper)
	schedulerModule := scheduler.NewAppModule(app.appCodec, app.SchedulerKeeper)

	app.ModuleManager = module.NewManager(
		genutilModule,
		authModule,
		bankModule,
		upgradeModule,
		paramsModule,
		consensusModule,
		// non sdk modules
		thorchainModule,
		customWasmModule,
		denomModule,
		schedulerModule,
	)

	// BasicModuleManager defines the module BasicManager is in charge of setting up basic,
	// non-dependant module elements, such as codec registration and genesis verification.
	// By default it is composed of all the module from the module manager.
	// Additionally, app module basics can be overwritten by passing them as argument.
	app.BasicModuleManager = module.NewBasicManager(
		genutil.NewAppModuleBasic(genutiltypes.DefaultMessageValidator),
		authModule,
		bankModule,
		upgradeModule,
		paramsModule,
		consensusModule,
		mint.NewAppModule(app.appCodec, app.MintKeeper, app.AccountKeeper, nil, app.GetSubspace(minttypes.ModuleName)),
		// non sdk modules
		thorchainModule,
		wasmModule,
		denomModule,
		schedulerModule,
	)
	app.BasicModuleManager.RegisterLegacyAminoCodec(app.legacyAmino)
	app.BasicModuleManager.RegisterInterfaces(interfaceRegistry)

	// NOTE: upgrade module is required to be prioritized
	app.ModuleManager.SetOrderPreBlockers(
		upgradetypes.ModuleName,
		authtypes.ModuleName,
	)
	// NOTE: staking module is required if HistoricalEntries param > 0
	app.ModuleManager.SetOrderBeginBlockers(
		genutiltypes.ModuleName,

		// additional non simd modules
		thorchaintypes.ModuleName,
		wasmtypes.ModuleName,
	)

	app.ModuleManager.SetOrderEndBlockers(
		genutiltypes.ModuleName,

		// additional non simd modules
		schedulertypes.ModuleName,
		thorchaintypes.ModuleName,
		wasmtypes.ModuleName,
	)

	// NOTE: The genutils module must occur after staking so that pools are
	// properly initialized with tokens from genesis accounts.
	// NOTE: The genutils module must also occur after auth so that it can access the params from auth.
	// NOTE: Capability module must occur first so that it can initialize any capabilities
	// so that other modules that want to create or claim capabilities afterwards in InitChain
	// can do so safely.
	// NOTE: wasm module should be at the end as it can call other module functionality direct or via message dispatching during
	// genesis phase. For example bank transfer, auth account check, staking, ...
	genesisModuleOrder := []string{
		// simd modules
		authtypes.ModuleName,
		banktypes.ModuleName,
		genutiltypes.ModuleName,
		paramstypes.ModuleName,
		upgradetypes.ModuleName,
		consensusparamtypes.ModuleName,
		thorchaintypes.ModuleName,
		wasmtypes.ModuleName,
		denomtypes.ModuleName,
		schedulertypes.ModuleName,
	}
	app.ModuleManager.SetOrderInitGenesis(genesisModuleOrder...)
	app.ModuleManager.SetOrderExportGenesis(genesisModuleOrder...)

	// Uncomment if you want to set a custom migration order here.
	// app.ModuleManager.SetOrderMigrations(custom order)

	app.configurator = module.NewConfigurator(app.appCodec, app.msgServiceRouter, app.GRPCQueryRouter())
	err = app.ModuleManager.RegisterServices(app.configurator)
	if err != nil {
		panic(err)
	}

	// RegisterUpgradeHandlers is used for registering any on-chain upgrades.
	// Make sure it's called after `app.ModuleManager` and `app.configurator` are set.
	app.RegisterUpgradeHandlers()

	autocliv1.RegisterQueryServer(app.GRPCQueryRouter(), runtimeservices.NewAutoCLIQueryService(app.ModuleManager.Modules))

	reflectionSvc, err := runtimeservices.NewReflectionService()
	if err != nil {
		panic(err)
	}
	reflectionv1.RegisterReflectionServiceServer(app.GRPCQueryRouter(), reflectionSvc)

	// add test gRPC service for testing gRPC queries in isolation
	// testdata_pulsar.RegisterQueryServer(app.GRPCQueryRouter(), testdata_pulsar.QueryImpl{})

	// create the simulation manager and define the order of the modules for deterministic simulations
	//
	// NOTE: this is not required apps that don't use the simulator for fuzz testing
	// transactions
	overrideModules := map[string]module.AppModuleSimulation{
		authtypes.ModuleName: auth.NewAppModule(app.appCodec, app.AccountKeeper, authsims.RandomGenesisAccounts, app.GetSubspace(authtypes.ModuleName)),
	}
	app.sm = module.NewSimulationManagerFromAppModules(app.ModuleManager.Modules, overrideModules)

	app.sm.RegisterStoreDecoders()

	// initialize stores
	app.MountKVStores(keys)
	app.MountTransientStores(tkeys)

	// initialize BaseApp
	app.SetInitChainer(app.InitChainer)
	// node-local block log capture for /thorchain/logs: these three plus the
	// ante handler are the finalize-mode entry points, so every module's
	// ctx.Logger() lines reach the store
	app.SetPreBlocker(func(ctx sdk.Context, req *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
		thorlog.BeginBlock(ctx.BlockHeight())
		return app.PreBlocker(thorlog.CaptureContext(ctx), req)
	})
	app.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
		return app.BeginBlocker(thorlog.CaptureContext(ctx))
	})
	app.SetEndBlocker(func(ctx sdk.Context) (sdk.EndBlock, error) {
		defer thorlog.EndBlock(ctx.BlockHeight())
		return app.EndBlocker(thorlog.CaptureContext(ctx))
	})
	// Commit runs on CometBFT's consensus goroutine just before it reads
	// timeout_commit for the next height, so the BLOCKTIMEMS commit wait is
	// set here. It only reads state, and only on a node whose consensus
	// config is attached (cmd/thornode). While the mimir is set it steers to
	// the latched block time, which the durations are scaled to, not the raw
	// mimir, which the latch may still be rate limiting toward.
	app.SetPrecommiter(func(ctx sdk.Context) {
		if !blocktime.Attached() {
			return
		}
		targetMs, mimirErr := app.ThorchainKeeper.GetMimir(ctx, constants.BlockTimeMs.String())
		if mimirErr != nil {
			targetMs = -1
		}
		if targetMs > 0 {
			targetMs = app.ThorchainKeeper.GetBlockTimeMs(ctx)
		}
		blocktime.OnCommit(ctx.Logger(), targetMs, ctx.BlockHeader().Time)
	})

	anteHandler, err := NewAnteHandler(
		HandlerOptions{
			HandlerOptions: ante.HandlerOptions{
				AccountKeeper:   app.AccountKeeper,
				BankKeeper:      app.BankKeeper,
				SignModeHandler: txConfig.SignModeHandler(),
				SigGasConsumer:  SigGasConsumer,
			},
			THORChainKeeper:       app.ThorchainKeeper,
			NodeConfig:            &nodeConfig,
			WasmKeeper:            &app.WasmKeeper,
			TXCounterStoreService: runtime.NewKVStoreService(keys[wasmtypes.StoreKey]),
		},
	)
	if err != nil {
		panic(fmt.Errorf("failed to create AnteHandler: %s", err))
	}
	app.SetAnteHandler(anteHandler)

	if manager := app.BaseApp.SnapshotManager(); manager != nil {
		err = manager.RegisterExtensions(
			wasmkeeper.NewWasmSnapshotter(app.BaseApp.CommitMultiStore(), &app.WasmKeeper),
		)
		if err != nil {
			panic(fmt.Errorf("failed to register snapshot extension: %s", err))
		}
	}

	// In v0.46, the SDK introduces _postHandlers_. PostHandlers are like
	// antehandlers, but are run _after_ the `runMsgs` execution. They are also
	// defined as a chain, and have the same signature as antehandlers.
	//
	// In baseapp, postHandlers are run in the same store branch as `runMsgs`,
	// meaning that both `runMsgs` and `postHandler` state will be committed if
	// both are successful, and both will be reverted if any of the two fails.
	//
	// The SDK exposes a default postHandlers chain
	//
	// Please note that changing any of the anteHandler or postHandler chain is
	// likely to be a state-machine breaking change, which needs a coordinated
	// upgrade.
	app.setPostHandler()

	// At startup, after all modules have been registered, check that all proto
	// annotations are correct.
	protoFiles, err := mergedProtoRegistry()
	if err != nil {
		panic(err)
	}
	err = msgservice.ValidateProtoAnnotations(protoFiles)
	if err != nil {
		// Once we switch to using protoreflect-based antehandlers, we might
		// want to panic here instead of logging a warning.
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
	}

	if loadLatest {
		if err = app.LoadLatestVersion(); err != nil {
			panic(fmt.Errorf("error loading last version: %w", err))
		}

		ctx := app.BaseApp.NewUncachedContext(true, tmproto.Header{})
		_ = ctx

		// Initialize pinned codes in wasmvm as they are not persisted there
		if err := app.WasmKeeper.InitializePinnedCodes(ctx); err != nil {
			panic(fmt.Sprintf("failed initialize pinned codes %s", err))
		}
	}

	return app
}

func (app *THORChainApp) FinalizeBlock(req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	// node-local only: marks block execution for the Simulate/query overlap counters
	app.divergence.Tracker().BeginBlock()

	// when skipping sdk 47 for sdk 50, the upgrade handler is called too late in BaseApp
	// this is a hack to ensure that the migration is executed when needed and not panics
	app.once.Do(func() {
		ctx := app.NewUncachedContext(false, tmproto.Header{})
		if _, err := app.ConsensusParamsKeeper.Params(ctx, &consensusparamtypes.QueryParamsRequest{}); err != nil {
			// prevents panic: consensus key is nil: collections: not found: key 'no_key' of type github.com/cosmos/gogoproto/tendermint.types.ConsensusParams
			// sdk 47:
			// Migrate Tendermint consensus parameters from x/params module to a dedicated x/consensus module.
			// see https://github.com/cosmos/cosmos-sdk/blob/v0.47.0/simapp/upgrades.go#L66
			baseAppLegacySS := app.GetSubspace(baseapp.Paramspace).WithKeyTable(paramstypes.ConsensusParamsKeyTable())
			err = baseapp.MigrateParams(sdk.UnwrapSDKContext(ctx), baseAppLegacySS, app.ConsensusParamsKeeper.ParamsStore)
			if err != nil {
				panic(err)
			}
		}
	})

	return app.BaseApp.FinalizeBlock(req)
}

// Commit commits the block and then ends the divergence overlap window opened in
// FinalizeBlock. It changes nothing about the commit itself.
func (app *THORChainApp) Commit() (*abci.ResponseCommit, error) {
	defer app.divergence.Tracker().EndBlock()
	return app.BaseApp.Commit()
}

// EnableDivergenceDiagnostics starts the node-local app-hash divergence
// recorder (app/divergence) when app.toml [divergence] enabled is true (the
// default). It registers a streaming listener on every KV store, which sits
// below the gas meter and runs after Commit, so it changes neither state nor
// gas_used. The start command's app creator calls it (never the export path),
// before the node executes any block.
func (app *THORChainApp) EnableDivergenceDiagnostics(homePath string, appOpts servertypes.AppOptions) error {
	cfg, err := divergence.ReadConfig(appOpts)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return nil
	}
	d, err := divergence.New(divergence.Options{
		Config:      cfg,
		HomeDir:     homePath,
		Logger:      app.Logger().With("module", "divergence"),
		Commits:     app.commitInfoSource(),
		LastHeight:  app.LastBlockHeight,
		Fingerprint: divergence.Fingerprint(appOpts),
	})
	if err != nil {
		return err
	}

	keys := make([]storetypes.StoreKey, 0, len(app.keys))
	for _, k := range app.keys {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name() < keys[j].Name() })
	app.CommitMultiStore().AddListeners(keys)

	sm := app.StreamingManager()
	sm.ABCIListeners = append(sm.ABCIListeners, d.Recorder())
	app.SetStreamingManager(sm)

	app.divergence = d
	divergence.SetActive(d)
	return nil
}

// commitInfoSource returns the root store when it can read commit info.
func (app *THORChainApp) commitInfoSource() divergence.CommitInfoSource {
	if rs, ok := app.CommitMultiStore().(*rootmulti.Store); ok {
		return rs
	}
	return nil
}

// prepareCheckState runs at the end of Commit, once the store version, its
// commit info and the check state are all settled for the committed block
// (ctx is the new check state, carrying that block's header).
func (app *THORChainApp) prepareCheckState(ctx sdk.Context) {
	if app.queryCache != nil {
		app.queryCache.committed(ctx.BlockHeight(), ctx.BlockTime())
	}
}

func (app *THORChainApp) setPostHandler() {
	app.SetPostHandler(sdk.ChainPostDecorators(ebifrost.NewEnshrineBifrostPostDecorator(app.EnshrinedBifrost)))
}

// Name returns the name of the App
func (app *THORChainApp) Name() string { return app.BaseApp.Name() }

// PreBlocker application updates every pre block
func (app *THORChainApp) PreBlocker(ctx sdk.Context, req *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
	return app.ModuleManager.PreBlock(ctx)
}

func (a *THORChainApp) Configurator() module.Configurator {
	return a.configurator
}

// InitChainer application update at chain initialization
func (app *THORChainApp) InitChainer(ctx sdk.Context, req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	var genesisState GenesisState
	if err := json.Unmarshal(req.AppStateBytes, &genesisState); err != nil {
		panic(err)
	}
	err := app.UpgradeKeeper.SetModuleVersionMap(ctx, app.ModuleManager.GetVersionMap())
	if err != nil {
		panic(err)
	}
	response, err := app.ModuleManager.InitGenesis(ctx, app.appCodec, genesisState)
	return response, err
}

// LoadHeight loads a particular height
func (app *THORChainApp) LoadHeight(height int64) error {
	return app.LoadVersion(height)
}

// LegacyAmino returns legacy amino codec.
//
// NOTE: This is solely to be used for testing purposes as it may be desirable
// for modules to register their own custom testing types.
func (app *THORChainApp) LegacyAmino() *codec.LegacyAmino {
	return app.legacyAmino
}

// AppCodec returns app codec.
//
// NOTE: This is solely to be used for testing purposes as it may be desirable
// for modules to register their own custom testing types.
func (app *THORChainApp) AppCodec() codec.Codec {
	return app.appCodec
}

// InterfaceRegistry returns ChainApp's InterfaceRegistry
func (app *THORChainApp) InterfaceRegistry() types.InterfaceRegistry {
	return app.interfaceRegistry
}

// TxConfig returns ChainApp's TxConfig
func (app *THORChainApp) TxConfig() client.TxConfig {
	return app.txConfig
}

// AutoCliOpts returns the autocli options for the app.
func (app *THORChainApp) AutoCliOpts() autocli.AppOptions {
	modules := make(map[string]appmodule.AppModule, 0)
	for _, m := range app.ModuleManager.Modules {
		if moduleWithName, ok := m.(module.HasName); ok {
			moduleName := moduleWithName.Name()
			if appModule, ok2 := moduleWithName.(appmodule.AppModule); ok2 {
				modules[moduleName] = appModule
			}
		}
	}

	return autocli.AppOptions{
		Modules:               modules,
		ModuleOptions:         runtimeservices.ExtractAutoCLIOptions(app.ModuleManager.Modules),
		AddressCodec:          authcodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		ValidatorAddressCodec: authcodec.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()),
		ConsensusAddressCodec: authcodec.NewBech32Codec(sdk.GetConfig().GetBech32ConsensusAddrPrefix()),
	}
}

// DefaultGenesis returns a default genesis from the registered AppModuleBasic's.
func (a *THORChainApp) DefaultGenesis() map[string]json.RawMessage {
	return a.BasicModuleManager.DefaultGenesis(a.appCodec)
}

// GetKey returns the KVStoreKey for the provided store key.
//
// NOTE: This is solely to be used for testing purposes.
func (app *THORChainApp) GetKey(storeKey string) *storetypes.KVStoreKey {
	return app.keys[storeKey]
}

// GetStoreKeys returns all the stored store keys.
func (app *THORChainApp) GetStoreKeys() []storetypes.StoreKey {
	keys := make([]storetypes.StoreKey, 0, len(app.keys))
	for _, key := range app.keys {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].Name() < keys[j].Name()
	})
	return keys
}

// GetTKey returns the TransientStoreKey for the provided store key.
//
// NOTE: This is solely to be used for testing purposes.
func (app *THORChainApp) GetTKey(storeKey string) *storetypes.TransientStoreKey {
	return app.tkeys[storeKey]
}

// GetSubspace returns a param subspace for a given module name.
//
// NOTE: This is solely to be used for testing purposes.
func (app *THORChainApp) GetSubspace(moduleName string) paramstypes.Subspace {
	subspace, _ := app.ParamsKeeper.GetSubspace(moduleName)
	return subspace
}

// SimulationManager implements the SimulationApp interface
func (app *THORChainApp) SimulationManager() *module.SimulationManager {
	return app.sm
}

// RegisterAPIRoutes registers all application module routes with the provided
// API server.
func (app *THORChainApp) RegisterAPIRoutes(apiSvr *api.Server, apiConfig config.APIConfig) {
	if !app.restQueryViaGRPC {
		// Strip the gRPC client so client.Context.Invoke falls back to the comet
		// ABCI query path for every route registered below (legacy behavior).
		apiSvr.ClientCtx = apiSvr.ClientCtx.WithGRPCClient(nil)
	}
	// nil client (flag off, or gRPC server disabled) means legacy ABCI routing
	app.Logger().Info("REST gateway query routing", "via_grpc", apiSvr.ClientCtx.GRPCClient != nil)
	clientCtx := apiSvr.ClientCtx

	// Must call this before registering any GRPC gateway routes
	thorchain.CustomGRPCGatewayRouter(apiSvr)

	// Register new tx routes from grpc-gateway.
	authtx.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register new CometBFT queries routes from grpc-gateway.
	cmtservice.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register node gRPC service for grpc-gateway.
	nodeservice.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register grpc-gateway routes for all modules.
	app.BasicModuleManager.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register plain-text supply/cmc route (must be before catch-all gRPC gateway).
	thorchain.RegisterSupplyCMCRoute(apiSvr.Router, clientCtx)

	// Register the node-local block log route (must be before catch-all gRPC
	// gateway). Plain HTTP by design: see RegisterLogsRoute.
	thorchain.RegisterLogsRoute(apiSvr.Router)

	// Register the node-local divergence debug routes (commit_info, writeset);
	// plain JSON, before the catch-all gRPC gateway.
	divergence.RegisterRoutes(apiSvr.Router, app.commitInfoSource(), app.divergence)

	// register thorchain-specific swagger API from root so that other applications can override easily
	if err := RegisterSwaggerAPI(apiSvr.Router, apiConfig.Swagger); err != nil {
		panic(err)
	}

	// register built in cosmos swagger API
	if err := server.RegisterSwaggerAPI(apiSvr.ClientCtx, apiSvr.Router, apiConfig.Swagger); err != nil {
		panic(err)
	}
}

// RegisterSwaggerAPI provides a common function which registers swagger route with API Server
func RegisterSwaggerAPI(rtr *mux.Router, swaggerEnabled bool) error {
	// Health Check Endpoint
	rtr.HandleFunc(
		fmt.Sprintf("/%s/ping", thorchain.ModuleName),
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"ping":"pong"}`)
		},
	).Methods(http.MethodGet, http.MethodOptions)

	if !swaggerEnabled {
		return nil
	}

	// api doc handlers
	rtr.HandleFunc(fmt.Sprintf("/%s/doc/openapi.yaml", thorchain.ModuleName), openapi.HandleSpecYAML)
	rtr.HandleFunc(fmt.Sprintf("/%s/doc/openapi.json", thorchain.ModuleName), openapi.HandleSpecJSON)
	rtr.HandleFunc(fmt.Sprintf("/%s/doc", thorchain.ModuleName), openapi.HandleSwaggerUI)
	rtr.HandleFunc(fmt.Sprintf("/%s/doc/", thorchain.ModuleName), openapi.HandleSwaggerUI)

	return nil
}

// RegisterTxService implements the Application.RegisterTxService method.
func (app *THORChainApp) RegisterTxService(clientCtx client.Context) {
	simulate := app.divergence.Tracker().WrapSimulate(app.BaseApp.Simulate)
	authtx.RegisterTxService(app.BaseApp.GRPCQueryRouter(), clientCtx, simulate, app.interfaceRegistry)
}

// RegisterTendermintService implements the Application.RegisterTendermintService method.
func (app *THORChainApp) RegisterTendermintService(clientCtx client.Context) {
	// With CometBFT in-process the SDK hands us a client that calls the node
	// directly; serve /thorchain/block through it instead of a JSON-RPC round
	// trip to the node's own RPC server.
	if lc, ok := clientCtx.Client.(*cmtlocal.Local); ok {
		thorchain.SetLocalTendermintClient(lc)
	}

	cmtApp := server.NewCometABCIWrapper(app)
	cmtservice.RegisterTendermintService(
		clientCtx,
		app.BaseApp.GRPCQueryRouter(),
		app.interfaceRegistry,
		cmtApp.Query,
	)
}

func (app *THORChainApp) RegisterNodeService(clientCtx client.Context, cfg config.Config) {
	nodeservice.RegisterNodeService(clientCtx, app.GRPCQueryRouter(), cfg)

	if err := app.EnshrinedBifrost.Start(); err != nil && !errors.Is(err, ebifrost.ErrAlreadyStarted) {
		panic(fmt.Errorf("failed to start bifrost service: %w", err))
	}
}

func (app *THORChainApp) Close() error {
	app.EnshrinedBifrost.Stop()
	app.divergence.Close()

	return app.BaseApp.Close()
}

// GetMaccPerms returns a copy of the module account permissions
//
// NOTE: This is solely to be used for testing purposes.
func GetMaccPerms() map[string][]string {
	dupMaccPerms := make(map[string][]string)
	for k, v := range maccPerms {
		dupMaccPerms[k] = v
	}

	return dupMaccPerms
}

// BlockedAddresses returns all the app's blocked account addresses.
func BlockedAddresses() map[string]bool {
	modAccAddrs := make(map[string]bool)
	for acc := range GetMaccPerms() {
		modAccAddrs[authtypes.NewModuleAddress(acc).String()] = true
	}

	// Allow lending and treasury to receive funds
	delete(modAccAddrs, authtypes.NewModuleAddress(thorchaintypes.LendingName).String())
	delete(modAccAddrs, authtypes.NewModuleAddress(thorchaintypes.TreasuryName).String())
	// Allow the Stable Reserve to receive funds: STABLE+ deposits mint secured
	// assets directly to this module account, and the POL income split and depeg
	// rescue/deployment cycle credit it RUNE and secured inventory.
	delete(modAccAddrs, authtypes.NewModuleAddress(thorchaintypes.StableReserveName).String())

	return modAccAddrs
}

// MsgServiceRouter returns the MsgServiceRouter.
func (app *THORChainApp) MsgServiceRouter() *MsgServiceRouter {
	return app.msgServiceRouter
}

// SetInterfaceRegistry sets the InterfaceRegistry.
func (app *THORChainApp) SetInterfaceRegistry(registry types.InterfaceRegistry) {
	app.interfaceRegistry = registry
	app.msgServiceRouter.SetInterfaceRegistry(registry)
	app.BaseApp.SetInterfaceRegistry(registry)
}

func initParamsKeeper(appCodec codec.BinaryCodec, legacyAmino *codec.LegacyAmino, key, tkey storetypes.StoreKey) paramskeeper.Keeper { //nolint:staticcheck // deprecated TODO: SDK 0.53 cleanup
	paramsKeeper := paramskeeper.NewKeeper(appCodec, legacyAmino, key, tkey) //nolint:staticcheck // deprecated TODO: SDK 0.53 cleanup

	// required for testing finalized block migration
	paramsKeeper.Subspace(baseapp.Paramspace)

	paramsKeeper.Subspace(authtypes.ModuleName)
	paramsKeeper.Subspace(banktypes.ModuleName)
	paramsKeeper.Subspace(stakingtypes.ModuleName)
	paramsKeeper.Subspace(minttypes.ModuleName)
	paramsKeeper.Subspace(wasmtypes.ModuleName)

	return paramsKeeper
}
