package gaia

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	errorsmod "cosmossdk.io/errors"
	"github.com/cometbft/cometbft/crypto"
	rpcclienthttp "github.com/cometbft/cometbft/rpc/client/http"
	cmtcoretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	ctypes "github.com/cosmos/cosmos-sdk/types"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	grpctypes "github.com/cosmos/cosmos-sdk/types/grpc"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	atypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	btypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	tssp "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/reporter"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	memo "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// CosmosSuccessCodes a transaction is considered successful if it returns 0
// or if tx is unauthorized or already in the mempool (another Bifrost already sent it)
var CosmosSuccessCodes = map[uint32]bool{
	errorsmod.SuccessABCICode:                 true,
	errortypes.ErrTxInMempoolCache.ABCICode(): true,
	errortypes.ErrWrongSequence.ABCICode():    true,
}

// cometMempoolClient is the subset of the CometBFT RPC client used to check the
// mempool during signer-cache verification; narrowed to an interface so tests can
// inject a fake. *rpcclienthttp.HTTP satisfies it.
type cometMempoolClient interface {
	UnconfirmedTxs(ctx context.Context, limit *int) (*cmtcoretypes.ResultUnconfirmedTxs, error)
}

// CosmosClient is a structure to sign and broadcast tx to Cosmos chain used by signer mostly
type CosmosClient struct {
	logger             zerolog.Logger
	cfg                config.BifrostChainConfiguration
	chainID            string
	txConfig           client.TxConfig
	txClient           txtypes.ServiceClient
	bankClient         btypes.QueryClient
	accountClient      atypes.QueryClient
	accts              *CosmosMetaDataStore
	tssKeyManager      *tss.KeySign
	localKeyManager    *keyManager
	thorchainBridge    thorclient.ThorchainBridge
	storage            *blockscanner.BlockScannerStorage
	blockScanner       *blockscanner.BlockScanner
	signerCacheManager *signercache.CacheManager
	cosmosScanner      *CosmosBlockScanner
	cometRPC           cometMempoolClient
	wg                 *sync.WaitGroup
	stopchan           chan struct{}
}

// Compile-time check that the Cosmos client still satisfies reporter.ChainClient.
var _ reporter.ChainClient = (*CosmosClient)(nil)

// NewCosmosClient creates a new instance of a Cosmos-based chain client
func NewCosmosClient(
	thorKeys *thorclient.Keys,
	cfg config.BifrostChainConfiguration,
	server *tssp.TssServer,
	thorchainBridge thorclient.ThorchainBridge,
	m *metrics.Metrics,
	pubkeyMgr pubkeymanager.PubKeyValidator,
) (*CosmosClient, error) {
	logger := log.With().Str("module", cfg.ChainID.String()).Logger()

	tssKm, err := tss.NewKeySign(server, thorchainBridge)
	if err != nil {
		return nil, fmt.Errorf("fail to create tss signer: %w", err)
	}

	priv, err := thorKeys.GetPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("fail to get private key: %w", err)
	}

	temp, err := cryptocodec.ToCmtPubKeyInterface(priv.PubKey())
	if err != nil {
		return nil, fmt.Errorf("fail to get tm pub key: %w", err)
	}
	pk, err := common.NewPubKeyFromCrypto(temp)
	if err != nil {
		return nil, fmt.Errorf("fail to get pub key: %w", err)
	}
	if thorchainBridge == nil {
		return nil, errors.New("thorchain bridge is nil")
	}

	localKm := &keyManager{
		privKey: priv,
		addr:    ctypes.AccAddress(priv.PubKey().Address()),
		pubkey:  pk,
	}

	grpcConn, err := getGRPCConn(cfg.CosmosGRPCHost, cfg.CosmosGRPCTLS)
	if err != nil {
		return nil, fmt.Errorf("fail to create grpc connection,err: %w", err)
	}

	interfaceRegistry := codectypes.NewInterfaceRegistry()
	interfaceRegistry.RegisterImplementations((*ctypes.Msg)(nil), &btypes.MsgSend{})
	marshaler := codec.NewProtoCodec(interfaceRegistry)
	txConfig := authtx.NewTxConfig(marshaler, []signingtypes.SignMode{signingtypes.SignMode_SIGN_MODE_DIRECT})

	c := &CosmosClient{
		chainID:         cfg.CosmosChainID,
		logger:          logger,
		cfg:             cfg,
		txConfig:        txConfig,
		txClient:        txtypes.NewServiceClient(grpcConn),
		bankClient:      btypes.NewQueryClient(grpcConn),
		accountClient:   atypes.NewQueryClient(grpcConn),
		accts:           NewCosmosMetaDataStore(),
		tssKeyManager:   tssKm,
		localKeyManager: localKm,
		thorchainBridge: thorchainBridge,
		wg:              &sync.WaitGroup{},
		stopchan:        make(chan struct{}),
	}

	var path string // if not set later, will in memory storage
	if len(c.cfg.BlockScanner.DBPath) > 0 {
		path = fmt.Sprintf("%s/%s", c.cfg.BlockScanner.DBPath, c.cfg.BlockScanner.ChainID)
	}
	c.storage, err = blockscanner.NewBlockScannerStorage(path, c.cfg.ScannerLevelDB)
	if err != nil {
		return nil, fmt.Errorf("fail to create scan storage: %w", err)
	}

	c.cosmosScanner, err = NewCosmosBlockScanner(
		c.cfg.RPCHost,
		c.cfg.BlockScanner,
		c.storage,
		c.thorchainBridge,
		m,
		pubkeyMgr,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create cosmos scanner: %w", err)
	}

	// Reused by the SignTx verifyFn mempool fallback (mempoolLookup) so it doesn't
	// construct a CometBFT client per call.
	c.cometRPC, err = rpcclienthttp.New(c.cfg.RPCHost, "/websocket")
	if err != nil {
		return nil, fmt.Errorf("failed to create cometbft rpc client: %w", err)
	}

	c.blockScanner, err = blockscanner.NewBlockScanner(c.cfg.BlockScanner, c.storage, m, c.thorchainBridge, c.cosmosScanner)
	if err != nil {
		return nil, fmt.Errorf("failed to create block scanner: %w", err)
	}

	signerCacheManager, err := signercache.NewSignerCacheManager(c.storage.GetInternalDb())
	if err != nil {
		return nil, fmt.Errorf("fail to create signer cache manager")
	}
	c.signerCacheManager = signerCacheManager

	return c, nil
}

// Start Cosmos chain client
func (c *CosmosClient) Start(
	globalTxsQueue chan stypes.TxIn,
	globalErrataQueue chan stypes.ErrataBlock,
	globalNetworkFeeQueue chan common.NetworkFee,
	reporterDispatcher reporter.Dispatcher,
) {
	c.cosmosScanner.globalNetworkFeeQueue = globalNetworkFeeQueue
	c.tssKeyManager.Start()
	c.blockScanner.Start(globalTxsQueue, globalNetworkFeeQueue, reporterDispatcher)
}

// Stop Cosmos chain client
func (c *CosmosClient) Stop() {
	c.tssKeyManager.Stop()
	c.blockScanner.Stop()
	close(c.stopchan)
	c.wg.Wait()
}

// GetConfig return the configuration used by Cosmos chain client
func (c *CosmosClient) GetConfig() config.BifrostChainConfiguration {
	return c.cfg
}

func (c *CosmosClient) IsBlockScannerHealthy() bool {
	return c.blockScanner.IsHealthy()
}

func (c *CosmosClient) GetChain() common.Chain {
	return c.cfg.ChainID
}

func (c *CosmosClient) GetHeight() (int64, error) {
	return c.cosmosScanner.GetHeight()
}

// GetBlockScannerHeight returns blockscanner height
func (c *CosmosClient) GetBlockScannerHeight() (int64, error) {
	return c.blockScanner.PreviousHeight(), nil
}

// RollbackBlockScanner rolls back the block scanner to the last observed block
func (c *CosmosClient) RollbackBlockScanner() error {
	return c.blockScanner.RollbackToLastObserved()
}

func (c *CosmosClient) GetLatestTxForVault(vault string) (string, string, error) {
	lastObserved, err := c.signerCacheManager.GetLatestRecordedTx(stypes.InboundCacheKey(vault, c.GetChain().String()))
	if err != nil {
		return "", "", err
	}
	lastBroadCasted, err := c.signerCacheManager.GetLatestRecordedTx(stypes.BroadcastCacheKey(vault, c.GetChain().String()))
	return lastObserved, lastBroadCasted, err
}

// getSignerCacheExpiry returns the configured signer-cache expiry (config signer_cache_expiry).
func (c *CosmosClient) getSignerCacheExpiry() time.Duration {
	return c.cfg.SignerCacheExpiry
}

// GetAddress return current signer address, it will be bech32 encoded address
func (c *CosmosClient) GetAddress(poolPubKey common.PubKey) string {
	addr, err := poolPubKey.GetAddress(c.GetChain())
	if err != nil {
		c.logger.Err(err).Str("pool_pub_key", poolPubKey.String()).Msg("fail to get pool address")
		return ""
	}
	return addr.String()
}

func (c *CosmosClient) GetAccount(pkey common.PubKey, height *big.Int) (common.Account, error) {
	addr, err := pkey.GetAddress(c.GetChain())
	if err != nil {
		return common.Account{}, fmt.Errorf("failed to convert address (%s) from bech32: %w", pkey, err)
	}
	return c.GetAccountByAddress(addr.String(), height)
}

// GetVaultAccount resolves the chain-specific vault pubkey and reads the
// vault's balances. Solvency compares coins only, so the auth account (sequence
// and account number) is not read.
func (c *CosmosClient) GetVaultAccount(vault ttypes.Vault, height *big.Int) (common.Account, error) {
	accountPubKey, err := vault.AlgoPubKey(c.GetChain())
	if err != nil {
		return common.Account{}, err
	}
	addr, err := accountPubKey.GetAddress(c.GetChain())
	if err != nil {
		return common.Account{}, fmt.Errorf("failed to convert address (%s) from bech32: %w", accountPubKey, err)
	}
	ctx, cancel := heightContext(height)
	defer cancel()
	coins, err := c.getBalances(ctx, addr.String())
	if err != nil {
		return common.Account{}, err
	}
	return common.Account{Coins: coins}, nil
}

func (c *CosmosClient) GetAccountByAddress(address string, height *big.Int) (common.Account, error) {
	ctx, cancel := heightContext(height)
	defer cancel()

	nativeCoins, err := c.getBalances(ctx, address)
	if err != nil {
		return common.Account{}, err
	}

	authReq := &atypes.QueryAccountRequest{
		Address: address,
	}

	acc, err := c.accountClient.Account(ctx, authReq)
	if err != nil {
		return common.Account{}, err
	}

	ba := new(atypes.BaseAccount)
	err = ba.Unmarshal(acc.GetAccount().Value)
	if err != nil {
		return common.Account{}, err
	}

	return common.Account{
		Sequence:      int64(ba.Sequence),
		AccountNumber: int64(ba.AccountNumber),
		Coins:         nativeCoins,
	}, nil
}

// heightContext returns a context for a query at height, or at the latest
// block when height is nil or not positive.
func heightContext(height *big.Int) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	if height != nil && height.Sign() > 0 {
		// Set the height (to be parsed in Cosmos SDK's Invoke) to query for the specific block height
		ctx = metadata.AppendToOutgoingContext(ctx, grpctypes.GRPCBlockHeightHeader, height.String())
	}
	return ctx, cancel
}

// getBalances returns the whitelisted coins address holds, read with the bank
// AllBalances query at the height set in ctx.
func (c *CosmosClient) getBalances(ctx context.Context, address string) (common.Coins, error) {
	bankReq := &btypes.QueryAllBalancesRequest{
		Address: address,
	}
	balances, err := c.bankClient.AllBalances(ctx, bankReq)
	if err != nil {
		return nil, err
	}

	nativeCoins := make([]common.Coin, 0)
	for _, balance := range balances.Balances {
		var coin common.Coin
		coin, err = c.cosmosScanner.fromCosmosToThorchain(balance)
		if err != nil {
			c.logger.Err(err).Interface("balances", balances.Balances).Msg("wasn't able to convert coins that passed whitelist")
			continue
		}
		nativeCoins = append(nativeCoins, coin)
	}
	return nativeCoins, nil
}

func (c *CosmosClient) processOutboundTx(tx stypes.TxOutItem, thorchainHeight int64) (*btypes.MsgSend, error) {
	fromAddr, err := tx.VaultPubKey.GetAddress(c.GetChain())
	if err != nil {
		return nil, fmt.Errorf("failed to convert address (%s) to bech32: %w", tx.VaultPubKey.String(), err)
	}

	var coins ctypes.Coins
	for _, coin := range tx.Coins {
		// convert to cosmos coin
		var cosmosCoin ctypes.Coin
		cosmosCoin, err = c.cosmosScanner.fromThorchainToCosmos(coin)
		if err != nil {
			c.logger.Warn().Err(err).Interface("tx", tx).Msg("unable to convert coin fromThorchainToCosmos")
			continue
		}

		coins = append(coins, cosmosCoin)
	}

	return &btypes.MsgSend{
		FromAddress: fromAddr.String(),
		ToAddress:   tx.ToAddress.String(),
		Amount:      coins.Sort(),
	}, nil
}

// mempoolLookup reports whether sig (a broadcast tx hash) is currently in the
// CometBFT mempool. It returns LookupFound if present, LookupNotFound only when
// the full mempool was fetched and sig is absent, and LookupAmbiguous (fail
// closed) on any RPC error or when the mempool is larger than we could fetch — so
// a still-pending broadcast is never mistaken for "absent" and re-signed.
//
// CometBFT clamps the page size server-side to maxPerPage = 100 (validatePerPage),
// so whenever res.Total > 100 this returns LookupAmbiguous: on a busy Cosmos Hub
// mempool GAIA therefore has no mempool-based auto-recovery, the same fail-closed
// posture as XRP. A reliable absence signal for Cosmos is the account sequence —
// once the vault's on-chain sequence advances past the cached tx's signed
// sequence, that tx can never land, definitively absent regardless of mempool
// size. That requires the signer cache to record the signed sequence and is left
// as a follow-up.
func (c *CosmosClient) mempoolLookup(ctx context.Context, sig string) signercache.LookupResult {
	if c.cometRPC == nil {
		return signercache.LookupAmbiguous
	}
	limit := 100 // CometBFT caps per-page at maxPerPage=100; a larger value is silently clamped
	res, err := c.cometRPC.UnconfirmedTxs(ctx, &limit)
	if err != nil {
		return signercache.LookupAmbiguous
	}
	for _, tx := range res.Txs {
		if strings.EqualFold(fmt.Sprintf("%X", tx.Hash()), sig) {
			return signercache.LookupFound
		}
	}
	if res.Total > len(res.Txs) {
		// Mempool larger than we could fetch — cannot confirm absence, fail closed.
		return signercache.LookupAmbiguous
	}
	return signercache.LookupNotFound
}

// verifyBroadcast is the signer-cache verifyFn: it reports whether the recorded
// broadcast sig is on chain. txClient.GetTx returns only COMMITTED (in-block) txs,
// so a tx still pending in the mempool returns codes.NotFound; before treating that
// as "absent" and clearing the cache — which would re-sign at a new sequence while
// the original at the old sequence still settles, a double-spend — it consults the
// CometBFT mempool via mempoolLookup. A non-NotFound RPC error is ambiguous.
func (c *CosmosClient) verifyBroadcast(sig string) signercache.LookupResult {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()
	_, txErr := c.txClient.GetTx(ctx, &txtypes.GetTxRequest{Hash: sig})
	switch {
	case txErr == nil:
		return signercache.LookupFound
	case status.Code(txErr) == codes.NotFound:
		return c.mempoolLookup(ctx, sig)
	default:
		return signercache.LookupAmbiguous
	}
}

// SignTx sign the the given TxArrayItem
func (c *CosmosClient) SignTx(tx stypes.TxOutItem, thorchainHeight int64) (signedTx, checkpoint []byte, _ *stypes.TxInItem, err error) {
	defer func() {
		if err != nil {
			var keysignError tss.KeysignError
			if errors.As(err, &keysignError) {
				if len(keysignError.Blame.BlameNodes) == 0 {
					c.logger.Err(err).Msg("TSS doesn't know which node to blame")
					return
				}

				// key sign error forward the keysign blame to thorchain
				var txID common.TxID
				txID, err = c.thorchainBridge.PostKeysignFailure(keysignError.Blame, thorchainHeight, tx.Memo, tx.Coins, tx.VaultPubKey)
				if err != nil {
					c.logger.Err(err).Msg("fail to post keysign failure to THORChain")
					return
				}
				c.logger.Info().Str("tx_id", txID.String()).Msgf("post keysign failure to thorchain")
			}
			c.logger.Err(err).Msg("failed to sign tx")
			return
		}
	}()

	mimirKey := fmt.Sprintf(constants.MimirTemplateSkipSignerCache, c.cfg.ChainID)
	gateFn := func() bool {
		skipCache, mimirErr := c.thorchainBridge.GetMimir(mimirKey)
		return mimirErr == nil && skipCache > 0
	}
	check, cacheErr := c.signerCacheManager.SignTxCacheCheck(tx.CacheHash(), gateFn, c.verifyBroadcast)
	if check.Phase != signercache.PhaseNoEntry {
		ev := c.logger.Info()
		if check.Noteworthy() {
			ev = c.logger.Warn()
		}
		ev.Stringer("phase", check.Phase).
			Str("sig", check.Sig).
			Interface("tx", tx).
			Msg(check.Phase.String())
	}
	if cacheErr != nil {
		return nil, nil, nil, fmt.Errorf("check signer cache: %w", cacheErr)
	}
	if check.SkipSign {
		return nil, nil, nil, nil
	}

	msg, err := c.processOutboundTx(tx, thorchainHeight)
	if err != nil {
		c.logger.Err(err).Msg("failed to process outbound tx")
		return nil, nil, nil, err
	}

	currentHeight, err := c.cosmosScanner.GetHeight()
	if err != nil {
		c.logger.Err(err).Msg("fail to get current block height")
		return nil, nil, nil, err
	}

	// the metadata is stored as the transaction checkpoint, if it is set deserialize it
	// so we only retry with the same account number and sequence to avoid double spend
	meta := CosmosMetadata{}
	if tx.Checkpoint != nil {
		if err = json.Unmarshal(tx.Checkpoint, &meta); err != nil {
			c.logger.Err(err).Msg("fail to unmarshal checkpoint")
			return nil, nil, nil, err
		}
	} else {
		// Check if we have CosmosMetadata for the current block height before
		// fetching it from the GRPC server
		meta = c.accts.Get(tx.VaultPubKey)
		if currentHeight > meta.BlockHeight {
			var acc common.Account
			acc, err = c.GetAccount(tx.VaultPubKey, big.NewInt(0))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("fail to get account info: %w", err)
			}
			// Only update local sequence # if it is less than what is on chain
			// When local sequence # is larger than on chain , that could be there are transactions in mempool not commit yet
			if meta.SeqNumber <= acc.Sequence {
				meta = CosmosMetadata{
					AccountNumber: acc.AccountNumber,
					SeqNumber:     acc.Sequence,
					BlockHeight:   currentHeight,
				}
			}

			// Check whether the vault has enough funds for the intended outbound.
			// If a vault attempts a GAIA outbound with insufficient funds,
			// the failed tx still consumes gas on-chain.
			neededCoins := tx.Coins.Add(tx.MaxGas...)
			for _, neededCoin := range neededCoins {
				vaultCoin := acc.Coins.GetCoin(neededCoin.Asset)
				if vaultCoin.Amount.LT(neededCoin.Amount) {
					return nil, nil, nil, fmt.Errorf("insufficient vault balance (%s): %s < %s", vaultCoin.Asset.String(), vaultCoin.Amount.String(), neededCoin.Amount.String())
				}
			}

			// Only cache metadata after the balance check passes to ensure
			// retries within the same block re-run the check.
			c.accts.Set(tx.VaultPubKey, meta)
		}
	}

	// serialize the checkpoint for later
	checkpointBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fail to marshal checkpoint: %w", err)
	}

	// Cosmos txs pay an explicit fee coin; use MaxGas as that fee and
	// convert its 1e8 THORChain amount back to the native Cosmos denom.
	gasCoins := tx.MaxGas.ToCoins()
	if len(gasCoins) != 1 {
		err = errors.New("exactly one gas coin must be provided")
		c.logger.Err(err).Interface("fee", gasCoins).Msg(err.Error())
		return nil, nil, nil, err
	}

	if !gasCoins[0].Asset.Equals(c.GetChain().GetGasAsset()) {
		err = errors.New("gas coin asset must match chain gas asset")
		c.logger.Err(err).Interface("coin", gasCoins[0]).Msg(err.Error())
		return nil, nil, nil, err
	}
	cCoin, err := c.cosmosScanner.fromThorchainToCosmos(gasCoins[0])
	if err != nil {
		err = errors.New("gas coin is not defined in cosmos_assets.go, unable to pay fee")
		c.logger.Err(err).Msg(err.Error())
		return nil, nil, nil, err
	}
	fee := ctypes.Coins{cCoin}

	txBuilder, err := buildUnsigned(
		c.txConfig,
		msg,
		tx.VaultPubKey,
		tx.Memo,
		fee,
		uint64(meta.AccountNumber),
		uint64(meta.SeqNumber),
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("unable to build unsigned tx: %w", err)
	}

	txBytes, err := c.signMsg(
		txBuilder,
		tx.VaultPubKey,
		uint64(meta.AccountNumber),
		uint64(meta.SeqNumber),
		thorchainHeight,
	)
	if err != nil {
		if errors.Is(err, tss.ErrNotSelectedForKeysign) {
			return nil, nil, nil, nil
		}
		return nil, checkpointBytes, nil, fmt.Errorf("failed to sign message: %w", err)
	}

	hash := sha256.Sum256(txBytes)

	txIn := stypes.NewTxInItem(
		currentHeight,
		hex.EncodeToString(hash[:]),
		tx.Memo,
		c.GetAddress(tx.VaultPubKey),
		tx.ToAddress.String(),
		tx.Coins,
		append(common.Gas{}, gasCoins...),
		tx.VaultPubKey,
		"",
		"",
		nil,
	)

	return txBytes, nil, txIn, nil
}

// signMsg takes an unsigned msg in a txBuilder and signs it using either private key or TSS.
func (c *CosmosClient) signMsg(
	txBuilder client.TxBuilder,
	pubkey common.PubKey,
	account uint64,
	sequence uint64,
	thorchainHeight int64,
) ([]byte, error) {
	cpk, err := cosmos.GetPubKeyFromBech32(cosmos.Bech32PubKeyTypeAccPub, pubkey.String())
	if err != nil {
		return nil, fmt.Errorf("unable to GetPubKeyFromBech32 from cosmos: %w", err)
	}

	modeHandler := c.txConfig.SignModeHandler()
	signingData := authsigning.SignerData{
		ChainID:       c.chainID,
		AccountNumber: account,
		Sequence:      sequence,
	}

	signBytes, err := authsigning.GetSignBytesAdapter(
		context.Background(), modeHandler, signingtypes.SignMode_SIGN_MODE_DIRECT, signingData, txBuilder.GetTx(),
	)
	if err != nil {
		return nil, fmt.Errorf("fail GetSignBytesAdapter(): %w", err)
	}

	sigData := &signingtypes.SingleSignatureData{
		SignMode: signingtypes.SignMode_SIGN_MODE_DIRECT,
	}
	sig := signingtypes.SignatureV2{
		PubKey:   cpk,
		Data:     sigData,
		Sequence: sequence,
	}

	if c.localKeyManager.Pubkey().Equals(pubkey) {
		sigData.Signature, err = c.localKeyManager.Sign(signBytes)
		if err != nil {
			return nil, fmt.Errorf("unable to sign using localKeyManager: %w", err)
		}
	} else {
		hashedMsg := crypto.Sha256(signBytes)
		sigData.Signature, _, err = c.tssKeyManager.RemoteSign(hashedMsg, common.SigningAlgoSecp256k1, pubkey.String(), thorchainHeight)
		if err != nil {
			return nil, err
		}
		if sigData.Signature == nil {
			return nil, tss.ErrNotSelectedForKeysign
		}
	}

	// Ensure the signature is valid
	if !cpk.VerifySignature(signBytes, sigData.Signature) {
		return nil, fmt.Errorf("unable to verify signature with secpPubKey")
	}

	err = txBuilder.SetSignatures(sig)
	if err != nil {
		return nil, fmt.Errorf("unable to final SetSignatures on txBuilder: %w", err)
	}

	txBytes, err := c.txConfig.TxEncoder()(txBuilder.GetTx())
	if err != nil {
		return nil, fmt.Errorf("unable to encode tx: %w", err)
	}

	return txBytes, nil
}

// BroadcastTx is to broadcast the tx to cosmos chain
func (c *CosmosClient) BroadcastTx(tx stypes.TxOutItem, txBytes []byte) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	req := &txtypes.BroadcastTxRequest{
		TxBytes: txBytes,
		Mode:    txtypes.BroadcastMode_BROADCAST_MODE_SYNC,
	}

	broadcastRes, err := c.txClient.BroadcastTx(ctx, req)
	if err != nil {
		c.logger.Err(err).Msg("unable to broadcast tx")
		return "", err
	}

	c.logger.Info().Interface("broadcastRes", broadcastRes).Msg("BroadcastTx success")
	if success := CosmosSuccessCodes[broadcastRes.TxResponse.Code]; !success {
		c.logger.Error().Interface("response", broadcastRes).Msg("unsuccessful error code in transaction broadcast")
		return "", errors.New("broadcast msg failed")
	}

	c.accts.SeqInc(tx.VaultPubKey)
	// Only add the transaction to signer cache when it is sure the transaction has been broadcast successfully.
	// So for other scenario , like transaction already in mempool , invalid account sequence # , the transaction can be rescheduled , and retried
	if broadcastRes.TxResponse.Code == errorsmod.SuccessABCICode {
		expiry := time.Now().Add(c.getSignerCacheExpiry()).UnixMilli()
		if err = c.signerCacheManager.SetSignedWithExpiry(tx.CacheHash(), tx.CacheVault(c.GetChain()), broadcastRes.TxResponse.TxHash, expiry); err != nil {
			c.logger.Err(err).Msg("fail to set signer cache")
		}
	}
	return broadcastRes.TxResponse.TxHash, nil
}

// ConfirmationCountReady cosmos chain has almost instant finality, so doesn't need to wait for confirmation
func (c *CosmosClient) ConfirmationCountReady(txIn stypes.TxIn) bool {
	return true
}

// GetConfirmationCount determine how many confirmations are required
// NOTE: Cosmos chains are instant finality, so confirmations are not needed.
// If the transaction was successful, we know it is included in a block and thus immutable.
func (c *CosmosClient) GetConfirmationCount(txIn stypes.TxIn) int64 {
	return 0
}

// GetGasEstimateForSolvency returns the current gas fee estimate used by solvency checks.
func (c *CosmosClient) GetGasEstimateForSolvency() cosmos.Uint {
	return c.cfg.ChainID.NativeGasToThorchain(c.cosmosScanner.getLastFee())
}

// OnObservedTxIn update the signer cache (in case we haven't already)
func (c *CosmosClient) OnObservedTxIn(txIn stypes.TxInItem, blockHeight int64) {
	if err := c.OnObservedTxInDurable(txIn, blockHeight); err != nil {
		c.logger.Err(err).Msg("fail to update signer cache")
	}
}

// OnObservedTxInDurable lets Observer retain the observation if persistence fails.
func (c *CosmosClient) OnObservedTxInDurable(txIn stypes.TxInItem, blockHeight int64) error {
	m, err := memo.ParseMemo(common.LatestVersion, txIn.Memo)
	if err != nil {
		// Debug log only as ParseMemo error is expected for THORName inbounds.
		c.logger.Debug().Err(err).Msgf("fail to parse memo: %s", txIn.Memo)
		return nil
	}
	if !m.IsOutbound() || m.GetTxID().IsEmpty() {
		return nil
	}
	return c.signerCacheManager.RecordPermanentIfCompatible(txIn.CacheHash(c.GetChain(), m.GetTxID().String()), txIn.CacheVault(c.GetChain()), txIn.Tx)
}
