package tron

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"time"

	"gitlab.com/thorchain/thornode/v3/common/cosmos"

	_ "embed"

	"cosmossdk.io/math"
	"github.com/ethereum/go-ethereum/accounts/abi"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/hashicorp/go-multierror"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	tcmetrics "gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/tron/api"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/tron/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/reporter"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	tctss "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/tokenlist"
	tcconfig "gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const (
	// TimestampValidity is the expiration duration for an outbound transaction. We use
	// the thornode block time of the outbound height as the timestamp to preserve
	// determinism, so the 20 minute expiration means the built transaction will be valid
	// to broadcast for the first 20 minutes of the 30 minute signing period.
	TimestampValidity = 20 * time.Minute

	ConfirmationBlocks int64 = 1

	tronSignCheckpointVersion = 1
	maxTronCheckpointSize     = 256 * 1024
)

// tronSignCheckpoint pins the exact unsigned transaction after all
// deterministic TRON fields have been applied. A terminal TSS failure may
// expose a usable signature to another participant, so retries must never
// reconstruct or mutate the transaction being signed.
type tronSignCheckpoint struct {
	Version     int             `json:"version"`
	TxOutDigest string          `json:"tx_out_digest"`
	UnsignedTx  api.Transaction `json:"unsigned_tx"`
	Checksum    string          `json:"checksum"`
}

func tronJSONDigest(value any) (string, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func validateUnsignedTronTransaction(tx api.Transaction) error {
	if len(tx.Signature) != 0 || tx.Err != "" || len(tx.Ret) != 0 {
		return fmt.Errorf("TRON checkpoint transaction is not unsigned")
	}
	return validateTronTransactionData(tx)
}

// Verify the same signing preimage on checkpoint load and saved-payload replay.
func validateTronTransactionData(tx api.Transaction) error {
	if strings.TrimSpace(tx.TxId) == "" || strings.TrimSpace(tx.RawDataHex) == "" {
		return fmt.Errorf("TRON transaction is incomplete")
	}
	rawData, err := hex.DecodeString(tx.RawDataHex)
	if err != nil {
		return fmt.Errorf("fail to decode TRON raw_data_hex: %w", err)
	}
	wantTxID := sha256.Sum256(rawData)
	if !strings.EqualFold(tx.TxId, hex.EncodeToString(wantTxID[:])) {
		return fmt.Errorf("TRON txid does not match raw_data_hex")
	}

	// Rehash only a copy. Equality proves the structured deterministic fields
	// used by Rehash still describe the exact persisted signing preimage.
	validated := tx
	if err := validated.Rehash(); err != nil {
		return fmt.Errorf("fail to validate TRON transaction: %w", err)
	}
	if !strings.EqualFold(validated.TxId, tx.TxId) ||
		!strings.EqualFold(validated.RawDataHex, tx.RawDataHex) {
		return fmt.Errorf("TRON transaction fields do not match raw_data_hex")
	}
	return nil
}

func encodeTronSignCheckpoint(tx api.Transaction, txOutItem types.TxOutItem) ([]byte, error) {
	if err := validateUnsignedTronTransaction(tx); err != nil {
		return nil, err
	}
	txOutDigest, err := tronJSONDigest(txOutItem)
	if err != nil {
		return nil, fmt.Errorf("fail to bind TRON checkpoint to txout: %w", err)
	}
	checksum, err := tronJSONDigest(tx)
	if err != nil {
		return nil, fmt.Errorf("fail to checksum TRON checkpoint transaction: %w", err)
	}
	checkpoint := tronSignCheckpoint{
		Version:     tronSignCheckpointVersion,
		TxOutDigest: txOutDigest,
		UnsignedTx:  tx,
		Checksum:    checksum,
	}
	b, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, fmt.Errorf("fail to encode TRON sign checkpoint: %w", err)
	}
	if len(b) > maxTronCheckpointSize {
		return nil, fmt.Errorf("TRON sign checkpoint exceeds %d bytes", maxTronCheckpointSize)
	}
	return b, nil
}

func decodeTronSignCheckpoint(b []byte, txOutItem types.TxOutItem) (api.Transaction, error) {
	if len(b) == 0 || len(b) > maxTronCheckpointSize {
		return api.Transaction{}, fmt.Errorf("invalid TRON sign checkpoint size: %d", len(b))
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	var checkpoint tronSignCheckpoint
	if err := decoder.Decode(&checkpoint); err != nil {
		return api.Transaction{}, fmt.Errorf("fail to decode TRON sign checkpoint: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return api.Transaction{}, fmt.Errorf("TRON sign checkpoint contains trailing data")
	}
	if checkpoint.Version != tronSignCheckpointVersion {
		return api.Transaction{}, fmt.Errorf("unsupported TRON sign checkpoint version: %d", checkpoint.Version)
	}
	txOutDigest, err := tronJSONDigest(txOutItem)
	if err != nil {
		return api.Transaction{}, fmt.Errorf("fail to validate TRON checkpoint txout: %w", err)
	}
	if checkpoint.TxOutDigest != txOutDigest {
		return api.Transaction{}, fmt.Errorf("TRON sign checkpoint does not match txout")
	}
	if validateErr := validateUnsignedTronTransaction(checkpoint.UnsignedTx); validateErr != nil {
		return api.Transaction{}, validateErr
	}
	checksum, err := tronJSONDigest(checkpoint.UnsignedTx)
	if err != nil {
		return api.Transaction{}, fmt.Errorf("fail to validate TRON checkpoint checksum: %w", err)
	}
	if checkpoint.Checksum != checksum {
		return api.Transaction{}, fmt.Errorf("TRON sign checkpoint checksum mismatch")
	}
	return checkpoint.UnsignedTx, nil
}

//go:embed abi/trc20.json
var trc20ContractABI []byte

type TronClient struct {
	logger             zerolog.Logger
	config             tcconfig.BifrostChainConfiguration
	chainId            string
	blockScanner       *blockscanner.BlockScanner
	storage            *blockscanner.BlockScannerStorage
	signerCacheManager *signercache.CacheManager
	outboundLocksMu    sync.Mutex
	outboundLocks      map[string]*tronOutboundLock
	tssKeyManager      *tss.KeySign
	localKeyManager    *KeyManager
	tronScanner        *TronBlockScanner
	api                *api.TronApi
	solidityAPI        *api.TronApi
	rpc                *rpc.TronRpc
	abi                abi.ABI

	whitelist map[string]tokenlist.ERC20Token
	bridge    thorclient.ThorchainBridge
	wg        *sync.WaitGroup
	stopchan  chan struct{}
}

// Compile-time check that the TRON client still satisfies reporter.ChainClient.
var _ reporter.ChainClient = (*TronClient)(nil)

// NewTronClient creates a new instance of a Tron chain client
func NewTronClient(
	thorKeys *thorclient.Keys,
	config tcconfig.BifrostChainConfiguration,
	server *tctss.TssServer,
	bridge thorclient.ThorchainBridge,
	metrics *tcmetrics.Metrics,
	pubkeyMgr pubkeymanager.PubKeyValidator,
	poolMgr thorclient.PoolManager,
) (*TronClient, error) {
	var err error

	logger := log.With().Str("module", config.ChainID.String()).Logger()

	if pubkeyMgr == nil {
		return nil, errors.New("pubkey manager is nil")
	}

	tokens := tokenlist.GetEVMTokenList(config.ChainID).Tokens

	whitelist := map[string]tokenlist.ERC20Token{}
	for _, token := range tokens {
		for _, address := range config.BlockScanner.WhitelistTokens {
			if strings.EqualFold(address, token.Address) {
				whitelist[address] = token
			}
		}
	}

	client := TronClient{
		logger:    logger,
		chainId:   config.ChainID.String(),
		config:    config,
		bridge:    bridge,
		wg:        &sync.WaitGroup{},
		stopchan:  make(chan struct{}),
		whitelist: whitelist,
		api:       api.NewTronApi(config.APIHost, config.BlockScanner.HTTPRequestTimeout),
		rpc:       rpc.NewTronRpc(config.RPCHost, config.BlockScanner.HTTPRequestTimeout),
	}

	if config.SolidityAPIHost != "" {
		client.solidityAPI = api.NewTronSolidityApi(config.SolidityAPIHost, config.BlockScanner.HTTPRequestTimeout)
	}

	client.tssKeyManager, err = tss.NewKeySign(server, bridge)
	if err != nil {
		logger.Err(err).Msg("failed to create tss signer")
		return nil, err
	}

	client.localKeyManager, err = NewLocalKeyManager(thorKeys)
	if err != nil {
		logger.Err(err).Msg("failed to create local key manager")
		return nil, err
	}

	var path string // if not set later, will in memory storage
	if len(client.config.BlockScanner.DBPath) > 0 {
		path = fmt.Sprintf(
			"%s/%s", config.BlockScanner.DBPath, config.BlockScanner.ChainID,
		)
	}

	client.storage, err = blockscanner.NewBlockScannerStorage(
		path,
		client.config.ScannerLevelDB,
	)
	if err != nil {
		logger.Err(err).Msg("failed to create scan storage")
		return nil, err
	}

	client.tronScanner, err = NewTronBlockScanner(
		config,
		client.bridge,
		pubkeyMgr,
	)
	if err != nil {
		logger.Err(err).Msg("failed to create tron block scanner")
		return nil, err
	}

	client.blockScanner, err = blockscanner.NewBlockScanner(
		client.config.BlockScanner,
		client.storage,
		metrics,
		client.bridge,
		client.tronScanner,
	)
	if err != nil {
		logger.Err(err).Msg("failed to create block scanner")
		return nil, err
	}

	client.signerCacheManager, err = signercache.NewSignerCacheManager(
		client.storage.GetInternalDb(),
	)
	if err != nil {
		logger.Err(err).Msg("failed to create signer cache manager")
		return nil, err
	}

	client.abi, err = abi.JSON(bytes.NewReader(trc20ContractABI))
	if err != nil {
		logger.Err(err).Msg("failed to parse ABI")
		return nil, err
	}

	return &client, nil
}

// Start Tron chain client
func (c *TronClient) Start(
	globalTxsQueue chan types.TxIn,
	_ chan types.ErrataBlock,
	globalNetworkFeeQueue chan common.NetworkFee,
	reporterDispatcher reporter.Dispatcher,
) {
	c.tronScanner.globalNetworkFeeQueue = globalNetworkFeeQueue
	c.blockScanner.Start(globalTxsQueue, globalNetworkFeeQueue, reporterDispatcher)
	c.tssKeyManager.Start()
}

// Stop Tron chain client
func (c *TronClient) Stop() {
	c.tssKeyManager.Stop()
	c.blockScanner.Stop()
	close(c.stopchan)
	c.wg.Wait()
}

func (c *TronClient) IsBlockScannerHealthy() bool {
	return c.blockScanner.IsHealthy()
}

// GetChain returns the chain.
func (c *TronClient) GetChain() common.Chain {
	return c.config.ChainID
}

// GetConfig returns the chain client configuration
func (c *TronClient) GetConfig() tcconfig.BifrostChainConfiguration {
	return c.config
}

// GetHeight returns the current height of the chain.
func (c *TronClient) GetHeight() (int64, error) {
	return c.tronScanner.GetHeight()
}

// GetAddress returns the address for the given public key.
func (c *TronClient) GetAddress(pubKey common.PubKey) string {
	address, err := pubKey.GetAddress(c.GetChain())
	if err != nil {
		c.logger.Err(err).Msg("failed to get pool address")
		return ""
	}

	return address.String()
}

// GetAccount returns the account for the given public key.
func (c *TronClient) GetAccount(
	pubKey common.PubKey,
	height *big.Int,
) (common.Account, error) {
	address, err := pubKey.GetAddress(c.GetChain())
	if err != nil {
		c.logger.Err(err).
			Str("pubkey", pubKey.String()).
			Msg("failed to get pool address")
		return common.Account{}, err
	}
	return c.GetAccountByAddress(address.String(), height)
}

// GetVaultAccount resolves the chain-specific vault pubkey before querying balances.
func (c *TronClient) GetVaultAccount(vault ttypes.Vault, height *big.Int) (common.Account, error) {
	accountPubKey, err := vault.AlgoPubKey(c.GetChain())
	if err != nil {
		return common.Account{}, err
	}
	return c.GetAccount(accountPubKey, height)
}

// GetAccountByAddress returns the account for the given address.
func (c *TronClient) GetAccountByAddress(
	address string,
	_ *big.Int,
) (common.Account, error) {
	balance, err := c.api.GetBalance(address)
	if err != nil {
		c.logger.Err(err).Msg("failed to get account")
		return common.Account{}, err
	}

	coins := common.Coins{{
		Asset:    common.TRXAsset,
		Amount:   math.NewUint(balance).Mul(math.NewUint(100)), // 1e6 -> 1e8
		Decimals: 6,
	}}

	account := common.Account{
		Coins: coins,
	}

	if len(c.whitelist) == 0 {
		return account, nil
	}

	for contract, token := range c.whitelist {
		balance, err := c.getTokenBalance(address, contract)
		if err != nil {
			c.logger.Err(err).Msg("failed to get token balance")
			return account, err
		}

		balance, err = common.ConvertDecimals(
			balance, token.Decimals, common.THORChainDecimals,
		)
		if err != nil {
			c.logger.Err(err).Msg("failed to convert token balance")
			return account, err
		}

		coin := common.NewCoin(
			token.Asset(c.config.ChainID),
			math.NewUintFromBigInt(balance),
		)
		coin.Decimals = int64(token.Decimals)

		account.Coins = account.Coins.Add(coin)
	}

	return account, nil
}

// GetBlockScannerHeight returns block scanner height for chain
func (c *TronClient) GetBlockScannerHeight() (int64, error) {
	return c.blockScanner.PreviousHeight(), nil
}

// RollbackBlockScanner rolls back the block scanner to the last observed block
func (c *TronClient) RollbackBlockScanner() error {
	return c.blockScanner.RollbackToLastObserved()
}

// GetLatestTxForVault returns last observed and broadcasted tx for a particular vault and chain
func (c *TronClient) GetLatestTxForVault(vault string) (string, string, error) {
	lastObserved, err := c.signerCacheManager.GetLatestRecordedTx(
		types.InboundCacheKey(vault, c.GetChain().String()),
	)
	if err != nil {
		return "", "", err
	}
	lastBroadcasted, err := c.signerCacheManager.GetLatestRecordedTx(
		types.BroadcastCacheKey(vault, c.GetChain().String()),
	)
	return lastObserved, lastBroadcasted, err
}

// GetConfirmationCount returns the confirmation count for the given tx.
func (c *TronClient) GetConfirmationCount(_ types.TxIn) int64 {
	// https://developers.tron.network/docs/tron-protocol-transaction#transaction-lifecycle
	// We are scanning 19 blocks behind the actual tip, so returning 0 here
	return 0
}

func (c *TronClient) ConfirmationCountReady(_ types.TxIn) bool {
	return true
}

// OnObservedTxIn is called when a new observed tx is received.
func (c *TronClient) OnObservedTxIn(_ types.TxInItem, _ int64) {}

// getSignerCacheExpiry returns the configured signer-cache expiry (config signer_cache_expiry).
func (c *TronClient) getSignerCacheExpiry() time.Duration {
	return c.config.SignerCacheExpiry
}

// SignTx returns the signed transaction.
func (c *TronClient) SignTx(
	txOutItem types.TxOutItem,
	thorchainHeight int64,
) ([]byte, []byte, *types.TxInItem, error) {
	// Recovery remains expiry- and mimir-gated. An existing transaction may
	// only be replaced once its execution is definitively failed and solidified.
	mimirKey := fmt.Sprintf(constants.MimirTemplateSkipSignerCache, c.config.ChainID)
	gateFn := func() bool {
		skipCache, err := c.bridge.GetMimir(mimirKey)
		return err == nil && skipCache > 0
	}
	check, cacheErr := c.signerCacheManager.SignTxCacheCheck(txOutItem.CacheHash(), gateFn, c.verifyCachedTransaction)
	if check.Phase != signercache.PhaseNoEntry {
		ev := c.logger.Info()
		if check.Noteworthy() {
			ev = c.logger.Warn()
		}
		ev.Stringer("phase", check.Phase).
			Str("sig", check.Sig).
			Interface("tx", txOutItem).
			Msg(check.Phase.String())
	}
	if cacheErr != nil {
		return nil, nil, nil, fmt.Errorf("check signer cache: %w", cacheErr)
	}
	if check.SkipSign {
		return nil, nil, nil, nil
	}

	if len(txOutItem.Coins) != 1 {
		err := fmt.Errorf("multiple or no coins found")
		c.logger.Err(err).Msg("")
		return nil, nil, nil, err
	}

	coin := txOutItem.Coins[0]
	if coin.IsEmpty() {
		err := fmt.Errorf("coin is empty")
		c.logger.Err(err).Msg("")
		return nil, nil, nil, err
	}

	var err error
	var tronTx api.Transaction
	memo := txOutItem.GetMemo()

	fromAddress := c.GetAddress(txOutItem.VaultPubKey)
	if len(txOutItem.Checkpoint) != 0 {
		tronTx, err = decodeTronSignCheckpoint(txOutItem.Checkpoint, txOutItem)
		if err != nil {
			c.logger.Err(err).Msg("failed to restore unsigned TRON transaction")
			return nil, nil, nil, err
		}
		if err = validateTronRecoveryAttempt(tronTx, check); err != nil {
			return nil, nil, nil, err
		}
		c.logger.Info().Str("txid", tronTx.TxId).Msg("using checkpointed unsigned TRON transaction")
		return c.signTronTransaction(txOutItem, thorchainHeight, tronTx, txOutItem.Checkpoint, check, c.sign)
	}

	refBlocks := c.tronScanner.refBlockSnapshot()
	if len(refBlocks) == 0 {
		err = fmt.Errorf("no ref blocks found")
		c.logger.Err(err).Msg("")
		return nil, nil, nil, err
	}

	if coin.Asset == common.TRXAsset {
		// do trx transfer
		tronTx, err = c.api.CreateTransaction(
			fromAddress,
			txOutItem.ToAddress.String(),
			coin.Amount.Quo(math.NewUint(100)).Uint64(), // 1e8 -> 1e6
			memo,
		)
		if err != nil {
			c.logger.Err(err).Msg("failed to create tx")
			return nil, nil, nil, err
		}
	} else {
		found := false
		var contract string
		var token tokenlist.ERC20Token

		for contract, token = range c.whitelist {
			symbol := strings.ToUpper(token.Symbol + "-" + contract)
			if coin.Asset.Symbol.String() == symbol {
				found = true
				break
			}
		}

		if !found {
			notFoundErr := fmt.Errorf("token not whitelisted")
			c.logger.Err(notFoundErr).Msg("")
			return nil, nil, nil, notFoundErr
		}

		amount := coin.Amount.BigInt()
		amount, err = common.ConvertDecimals(
			amount, common.THORChainDecimals, token.Decimals,
		)
		if err != nil {
			c.logger.Err(err).Msg("failed to convert token balance")
			return nil, nil, nil, err
		}

		nativeFeeLimit := c.config.ChainID.ThorchainToNativeGas(txOutItem.MaxGas[0].Amount)
		tronTx, err = c.createTrc20Transaction(
			fromAddress,
			txOutItem.ToAddress.String(),
			contract,
			*amount,
			*nativeFeeLimit.BigInt(),
		)
		if err != nil {
			c.logger.Err(err).Msg("failed to create trc20 tx")
			return nil, nil, nil, err
		}
	}

	// Get the THORChain block timestamp for determinism - all nodes query the same
	// THORChain height and receive the same timestamp, preventing the race condition
	// where nodes at different scan heights would have different refBlocks lists.
	// Using time.Now() or scanner state would cause different transaction hashes
	// and prevent TSS signing consensus.
	thorTimestamp, err := c.bridge.GetBlockTimestamp(txOutItem.Height)
	if err != nil {
		c.logger.Err(err).Msg("failed to get THORChain block timestamp")
		return nil, nil, nil, err
	}

	// Look 2 minutes back to reduce race around the latest scanned ref block
	refTimestamp := thorTimestamp.Add(-2 * time.Minute)

	// Convert to milliseconds for TRON
	timestamp := thorTimestamp.UnixMilli()
	refTimestampMs := refTimestamp.UnixMilli()

	// Find the reference block closest to (but before) the THORChain timestamp
	// This ensures the ref block is deterministic while still being valid for TRON
	index := len(refBlocks) - 1
	for i := index; i >= 0; i-- {
		refBlock := refBlocks[i]
		if refBlock.Timestamp <= refTimestampMs {
			index = i
			break
		}
	}

	refBlock := refBlocks[index]

	refBlockHash := refBlock.Id[16:32]
	refBlockBytes := fmt.Sprintf("%016x", refBlock.Height)[12:16]

	tronTx.RawData.RefBlockBytes = refBlockBytes
	tronTx.RawData.RefBlockHash = refBlockHash
	tronTx.RawData.Timestamp = timestamp
	tronTx.RawData.Expiration = timestamp + TimestampValidity.Milliseconds()
	tronTx.RawData.Data = hex.EncodeToString([]byte(memo))

	err = tronTx.Rehash()
	if err != nil {
		c.logger.Err(err).Msg("failed to rehash transaction")
		return nil, nil, nil, err
	}

	if err = validateTronRecoveryAttempt(tronTx, check); err != nil {
		return nil, nil, nil, err
	}
	if check.Phase == signercache.PhaseVerifiedFailed && tronTx.RawData.Expiration <= time.Now().UnixMilli() {
		return nil, nil, nil, fmt.Errorf("TRON replacement transaction is already expired")
	}
	checkpoint, err := encodeTronSignCheckpoint(tronTx, txOutItem)
	if err != nil {
		c.logger.Err(err).Msg("failed to checkpoint unsigned TRON transaction")
		return nil, nil, nil, err
	}
	return c.signTronTransaction(txOutItem, thorchainHeight, tronTx, checkpoint, check, c.sign)
}

func (c *TronClient) signTronTransaction(
	txOutItem types.TxOutItem,
	thorchainHeight int64,
	tronTx api.Transaction,
	checkpoint []byte,
	check signercache.CacheCheck,
	sign func([]byte, types.TxOutItem, int64) ([]byte, error),
) ([]byte, []byte, *types.TxInItem, error) {
	hash, err := hex.DecodeString(tronTx.TxId)
	if err != nil {
		c.logger.Err(err).Msg("failed to decode tx hash")
		return nil, checkpoint, nil, err
	}

	signature, err := sign(hash, txOutItem, thorchainHeight)
	if err != nil {
		if errors.Is(err, tss.ErrNotSelectedForKeysign) {
			return nil, nil, nil, nil
		}
		c.logger.Err(err).Msg("failed to sign tx")
		return nil, checkpoint, nil, err
	}

	tronTx.Signature = append(tronTx.Signature, hex.EncodeToString(signature))
	txBytes, err := json.Marshal(tronTx)
	if err != nil {
		c.logger.Err(err).Msg("failed to marshal tx")
		return nil, checkpoint, nil, err
	}

	currentHeight, err := c.tronScanner.GetHeight()
	if err != nil {
		c.logger.Err(err).Msg("failed to get latest block")
		return nil, checkpoint, nil, err
	}

	gasCoin := c.config.ChainID.NativeGasToThorCoin(cosmos.NewUint(uint64(txOutItem.GasRate)))
	txIn := types.NewTxInItem(
		currentHeight,
		tronTx.TxId,
		txOutItem.GetMemo(),
		c.GetAddress(txOutItem.VaultPubKey),
		txOutItem.ToAddress.String(),
		txOutItem.Coins,
		[]common.Coin{gasCoin},
		txOutItem.VaultPubKey,
		"",
		"",
		nil,
	)

	c.swapReplacementProof(txOutItem.CacheHash(), check.BindReplacement(tronTx.TxId))
	return txBytes, nil, txIn, nil
}

// SignedTxID checks the ID of the signed payload before the signer saves it.
func (c *TronClient) SignedTxID(txBytes []byte) (string, error) {
	var tx api.Transaction
	if err := json.Unmarshal(txBytes, &tx); err != nil {
		return "", fmt.Errorf("decode signed TRON transaction: %w", err)
	}
	if len(tx.Signature) == 0 || tx.Signature[0] == "" {
		return "", fmt.Errorf("missing TRON transaction signature")
	}
	if err := validateTronTransactionData(tx); err != nil {
		return "", err
	}
	return tx.TxId, nil
}

// RetryAcceptedTxCache persists the accepted payment, without another submit
// or reuse of a proof from a previous signing attempt.
func (c *TronClient) RetryAcceptedTxCache(item types.TxOutItem, signed []byte, acceptedID string) error {
	id, err := c.SignedTxID(signed)
	if err != nil {
		return err
	}
	if !strings.EqualFold(id, acceptedID) {
		return errors.New("accepted TRON transaction ID does not match signed bytes")
	}
	return c.recordAcceptedBroadcast(item, id, nil)
}

// BroadcastTx sends the transaction to the TRON chain.
func (c *TronClient) BroadcastTx(
	txOutItem types.TxOutItem,
	txBytes []byte,
) (string, error) {
	proof := c.swapReplacementProof(txOutItem.CacheHash(), nil)
	id, err := c.SignedTxID(txBytes)
	if err != nil {
		return "", err
	}
	response, err := c.api.BroadcastTransaction(txBytes)
	if err != nil {
		c.logger.Err(err).Msg("failed to broadcast tx")
		return "", err
	}

	// treat dup transaction as success - the transaction was already accepted
	if !response.Result && response.Code == "DUP_TRANSACTION_ERROR" {
		// A saved signed payload bypasses SignTx on retry. A failed included
		// transaction is also a duplicate, but it must not renew the cache or
		// publish its sign-time intent as a successful payment.
		if c.verifyCachedTransaction(id) == signercache.LookupFailed {
			return "", fmt.Errorf("TRON duplicate transaction finalized with failed execution: %w", chainclienttypes.ErrTxExpired)
		}
		c.logger.Info().Str("txid", id).Msg("dup transaction treated as success")
		response.Result = true
	}

	// check the response
	if !response.Result {
		err = fmt.Errorf("failed to broadcast tx: %s - %s", response.Code, response.Message)
		c.logger.Err(err).Msg("")
		// Only an explicit pre-admission rejection can clear a fresh
		// queue guard. A previous uncertain submission stays protected.
		if response.TxId == "" || strings.EqualFold(id, response.TxId) {
			switch response.Code {
			case "SERVER_BUSY", "TAPOS_ERROR", "TRANSACTION_EXPIRATION_ERROR",
				"SIGERROR", "TOO_BIG_TRANSACTION_ERROR", "BANDWITH_ERROR", "BANDWIDTH_ERROR", "CONTRACT_VALIDATE_ERROR": //nolint:misspell // Preserve both TRON bandwidth error spellings.
				return "", fmt.Errorf("%w: %w", chainclienttypes.ErrBroadcastRejected, err)
			}
		}
		return "", err
	}

	// A mismatched response must never redirect replacement authority to a
	// different payment. Protect the exact transaction we submitted.
	if response.TxId != "" && !strings.EqualFold(id, response.TxId) {
		c.logger.Warn().Str("txid", id).Str("response_txid", response.TxId).
			Msg("TRON broadcast response ID differs from signed transaction")
	}
	if err = c.recordAcceptedBroadcast(txOutItem, id, proof); err != nil {
		if errors.Is(err, signercache.ErrSignerCacheConflict) {
			return "", err
		}
		return id, fmt.Errorf("record accepted TRON transaction %s: %w: %w", id, signercache.ErrSignerCacheUnavailable, err)
	}

	return id, nil
}

// verifyCachedTransaction is only called after the cache expires and the
// operational gate opens, and by BroadcastTx to tell a failed duplicate from an
// accepted attempt. Only a solidified receipt for sig is evidence, from the
// separately configured solidity API; there is no fallback to the full-node API.
func (c *TronClient) verifyCachedTransaction(sig string) signercache.LookupResult {
	if c.solidityAPI == nil || !isTronTxID(sig) {
		return signercache.LookupAmbiguous
	}
	info, err := c.solidityAPI.GetTransactionInfo(sig)
	res, _ := classifySolidReceipt(sig, info, err)
	return res
}

func validateTronRecoveryAttempt(tx api.Transaction, check signercache.CacheCheck) error {
	if check.Phase != signercache.PhaseVerifiedFailed {
		return nil
	}
	// Retain the failed cache record until BroadcastTx replaces it. If a
	// restart restores the old checkpoint, retire that local attempt without
	// observing success; THORChain owns rescheduling at a fresh height. A
	// different checkpoint must remain pinned after partial signature exposure.
	if strings.EqualFold(tx.TxId, check.Sig) {
		return fmt.Errorf("TRON failed attempt requires a fresh outbound schedule: %w", chainclienttypes.ErrTxExpired)
	}
	return nil
}

// GetGasEstimateForSolvency returns the current gas fee estimate used by solvency checks.
func (c *TronClient) GetGasEstimateForSolvency() cosmos.Uint {
	fee := math.NewUint(c.tronScanner.currentFee.Load())
	return c.config.ChainID.NativeGasToThorchain(fee)
}

func (c *TronClient) sign(
	data []byte,
	txOutItem types.TxOutItem,
	thorchainHeight int64,
) ([]byte, error) {
	var err error
	var signature, recovery []byte

	pubkey := txOutItem.VaultPubKey

	if c.localKeyManager.Pubkey().Equals(pubkey) {
		signature, err = c.localKeyManager.Sign(data)
		if err != nil {
			c.logger.Err(err).Msg("unable to sign using localKeyManager")
			return nil, err
		}
	} else {
		signature, recovery, err = c.tssKeyManager.RemoteSign(data, common.SigningAlgoSecp256k1, pubkey.String(), thorchainHeight)
		if err == nil && signature != nil {
			return append(signature, recovery...), nil
		}
		if err == nil && signature == nil {
			return nil, tss.ErrNotSelectedForKeysign
		}

		var keysignError tss.KeysignError
		if errors.As(err, &keysignError) {
			if len(keysignError.Blame.BlameNodes) == 0 {
				// TSS doesn't know which node to blame
				c.logger.Err(err).Msg("failed to sign tx")
				return nil, err
			}

			// forward the keysign blame to thorchain
			txId, errPostKeysignFail := c.bridge.PostKeysignFailure(
				keysignError.Blame,
				txOutItem.Height,
				txOutItem.GetMemo(),
				txOutItem.Coins,
				txOutItem.VaultPubKey,
			)
			if errPostKeysignFail != nil {
				return nil, multierror.Append(err, errPostKeysignFail)
			}
			c.logger.Info().
				Str("tx_id", txId.String()).
				Msg("post keysign failure to THORChain")
		}

		c.logger.Err(err).Msg("failed to sign tx")
		return nil, err
	}

	sigPub, err := crypto.Ecrecover(data, signature)
	if err != nil {
		c.logger.Err(err).Msg("failed to get public key")
		return nil, err
	}

	secpPub, err := pubkey.Secp256K1()
	if err != nil {
		c.logger.Err(err).Msg("failed convert public key")
		return nil, err
	}

	ecdsaPub := crypto.FromECDSAPub(secpPub.ToECDSA())

	if !bytes.Equal(sigPub, ecdsaPub) {
		err := fmt.Errorf("unable to verify signature with secp pub key")
		c.logger.Err(err).Msg("")
		return nil, err
	}

	return signature, nil
}

func (c *TronClient) createTrc20Transaction(
	fromAddress, toAddress, contractAddress string,
	amount big.Int,
	feeLimit big.Int,
) (tx api.Transaction, err error) {
	toAddressHex, err := api.ConvertAddress(toAddress)
	if err != nil {
		c.logger.Err(err).Msg("failed to convert address")
		return api.Transaction{}, err
	}

	// convert to proper evm address, so go-ethereum is able to handle it
	toAddressHex = strings.Replace(toAddressHex, "41", "0x", 1)

	data, err := c.abi.Pack(
		"transfer", ethcommon.HexToAddress(toAddressHex), &amount,
	)
	if err != nil {
		c.logger.Err(err).Msg("failed to pack data")
		return tx, err
	}

	tx, err = c.api.TriggerSmartContract(
		fromAddress,
		contractAddress,
		"transfer(address,uint256)",
		hex.EncodeToString(data[4:]),
		feeLimit.Uint64(),
	)
	if err != nil {
		c.logger.Err(err).Msg("failed to create trc20 transfer tx")
		return tx, err
	}

	return tx, nil
}

func (c *TronClient) getTokenBalance(
	address, contract string,
) (*big.Int, error) {
	addresses := []string{address, contract}
	for i, address := range addresses {
		tmp, err := api.ConvertAddress(address)
		if err != nil {
			c.logger.Err(err).Msg("failed to convert address")
			return nil, err
		}

		// convert to proper evm address, so go-ethereum is able to handle it
		addresses[i] = strings.Replace(tmp, "41", "0x", 1)
	}

	data, err := c.abi.Pack(
		"balanceOf", ethcommon.HexToAddress(addresses[0]),
	)
	if err != nil {
		c.logger.Err(err).Msg("failed to pack data")
		return nil, err
	}

	data, err = c.rpc.EthCall(addresses[1], fmt.Sprintf("%x", data))
	if err != nil {
		c.logger.Err(err).Msg("failed to process EthCall")
		return nil, err
	}

	var response rpc.Response
	err = json.Unmarshal(data, &response)
	if err != nil {
		c.logger.Err(err).Msg("failed to unmarshal response")
		return nil, err
	}

	if response.Result == "" {
		err = fmt.Errorf("response result is empty")
		c.logger.Err(err).Msg("")
		return nil, err
	}

	// omit the first two bytes ("0x")
	result, err := hex.DecodeString(response.Result[2:])
	if err != nil {
		c.logger.Err(err).Msg("failed to decode result data")
		return nil, err
	}

	unpacked, err := c.abi.Unpack("balanceOf", result)
	if err != nil {
		c.logger.Err(err).Msg("failed to unpack result data")
		return nil, err
	}

	balance, ok := unpacked[0].(*big.Int)
	if !ok {
		err := fmt.Errorf("failed to convert balance")
		c.logger.Err(err).Msg("")
		return nil, err
	}

	return balance, nil
}
