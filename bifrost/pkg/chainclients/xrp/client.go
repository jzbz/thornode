package xrp

import (
	"context"
	"crypto/sha512"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	tssp "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"

	sdkmath "cosmossdk.io/math"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	chainclienttypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/xrp/keymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/xrp/keymanager/secp256k1"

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

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	"github.com/Peersyst/xrpl-go/xrpl/hash"
	"github.com/Peersyst/xrpl-go/xrpl/queries/account"
	qcommon "github.com/Peersyst/xrpl-go/xrpl/queries/common"
	requests "github.com/Peersyst/xrpl-go/xrpl/queries/transactions"
	"github.com/Peersyst/xrpl-go/xrpl/rpc"
	transactions "github.com/Peersyst/xrpl-go/xrpl/transaction"
	txtypes "github.com/Peersyst/xrpl-go/xrpl/transaction/types"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
)

// Client is a structure to sign and broadcast tx to XRP chain used by signer mostly
type Client struct {
	logger             zerolog.Logger
	cfg                config.BifrostChainConfiguration
	tssKeyManager      *tss.KeySign
	localKeyManager    *keymanager.KeyManager
	thorchainBridge    thorclient.ThorchainBridge
	storage            *blockscanner.BlockScannerStorage
	blockScanner       *blockscanner.BlockScanner
	signerCacheManager *signercache.CacheManager
	xrpScanner         *XrpBlockScanner
	wg                 *sync.WaitGroup
	stopchan           chan struct{}
	rpcClient          *rpc.Client
	networkID          uint32

	// vaultLocks serializes one node's SignTx+BroadcastTx per vault (the signer holds the
	// lock GetVaultLock returns across the whole sign+broadcast lifecycle — see
	// chainVaultLock in bifrost/signer/sign.go), so a vault's outbounds are processed one
	// at a time within this node rather than concurrently. It does NOT by itself keep two
	// outbounds off the same account sequence — the lock releases when an item finishes
	// and across nodes there is no shared lock. Closing the VISIBLE in-flight reuse window
	// is the serial-drain gate's job (signingMetadata defers while the open ledger is ahead
	// of the validated one); a tx still mid-keysign is in no ledger yet, so neither the lock
	// nor the gate closes that window (the accepted stale-pin case). The lock just avoids
	// intra-node races on the sequence read.
	vaultLocksMu sync.Mutex
	vaultLocks   map[string]*sync.Mutex
	// A slot only exists while the signer holds the vault lock.
	proofs map[string]*signercache.ReplacementProof
}

// Compile-time check that the XRP client still satisfies reporter.ChainClient.
var _ reporter.ChainClient = (*Client)(nil)

// NewClient creates a new instance of an XRP-based chain client
func NewClient(
	thorKeys *thorclient.Keys,
	cfg config.BifrostChainConfiguration,
	server *tssp.TssServer,
	thorchainBridge thorclient.ThorchainBridge,
	m *metrics.Metrics,
) (*Client, error) {
	logger := log.With().Str("module", cfg.ChainID.String()).Logger()

	tssKm, err := tss.NewKeySign(server, thorchainBridge)
	if err != nil {
		return nil, fmt.Errorf("fail to create tss signer: %w", err)
	}

	priv, err := thorKeys.GetPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("fail to get private key: %w", err)
	}

	if thorchainBridge == nil {
		return nil, errors.New("thorchain bridge is nil")
	}

	localKm, err := keymanager.NewKeyManager(priv)
	if err != nil {
		return nil, fmt.Errorf("fail to create key manager: %w", err)
	}

	networkID := uint64(1)
	if cfg.ChainNetwork != "" {
		networkID, err = strconv.ParseUint(cfg.ChainNetwork, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("error parsing chain network as uint, %w", err)
		}
	}

	// Override the library's default HTTP client (a hard 1s timeout, no
	// transport retries) with the chain's configured block-scanner timeout and
	// transient-error retry policy — see retryHTTPClient.
	rpcConfig, err := rpc.NewClientConfig(cfg.RPCHost,
		rpc.WithHTTPClient(newRetryHTTPClient(cfg.BlockScanner.HTTPRequestTimeout, cfg.BlockScanner.MaxHTTPRequestRetry, logger)))
	if err != nil {
		return nil, fmt.Errorf("unable to create rpc config for client, %w", err)
	}
	rpcClient := rpc.NewClient(rpcConfig)

	c := &Client{
		logger:          logger,
		cfg:             cfg,
		tssKeyManager:   tssKm,
		localKeyManager: localKm,
		thorchainBridge: thorchainBridge,
		wg:              &sync.WaitGroup{},
		stopchan:        make(chan struct{}),
		rpcClient:       rpcClient,
		networkID:       uint32(networkID),
		vaultLocks:      make(map[string]*sync.Mutex),
	}

	var path string // if not set later, will in memory storage
	if len(c.cfg.BlockScanner.DBPath) > 0 {
		path = fmt.Sprintf("%s/%s", c.cfg.BlockScanner.DBPath, c.cfg.BlockScanner.ChainID)
	}
	c.storage, err = blockscanner.NewBlockScannerStorage(path, c.cfg.ScannerLevelDB)
	if err != nil {
		return nil, fmt.Errorf("fail to create scan storage: %w", err)
	}

	c.xrpScanner, err = NewXrpBlockScanner(
		c.cfg.RPCHost,
		c.cfg.BlockScanner,
		c.storage,
		c.thorchainBridge,
		m,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create cosmos scanner: %w", err)
	}

	c.blockScanner, err = blockscanner.NewBlockScanner(c.cfg.BlockScanner, c.storage, m, c.thorchainBridge, c.xrpScanner)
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

// Start Xrp chain client
func (c *Client) Start(globalTxsQueue chan stypes.TxIn, globalErrataQueue chan stypes.ErrataBlock, globalNetworkFeeQueue chan common.NetworkFee, reporterDispatcher reporter.Dispatcher) {
	c.xrpScanner.globalNetworkFeeQueue = globalNetworkFeeQueue
	c.tssKeyManager.Start()
	c.blockScanner.Start(globalTxsQueue, globalNetworkFeeQueue, reporterDispatcher)
}

// Stop Xrp chain client
func (c *Client) Stop() {
	c.tssKeyManager.Stop()
	c.blockScanner.Stop()
	close(c.stopchan)
	c.wg.Wait()
}

// GetConfig return the configuration used by Xrp chain client
func (c *Client) GetConfig() config.BifrostChainConfiguration {
	return c.cfg
}

func (c *Client) IsBlockScannerHealthy() bool {
	return c.blockScanner.IsHealthy()
}

func (c *Client) GetChain() common.Chain {
	return c.cfg.ChainID
}

func (c *Client) GetHeight() (int64, error) {
	return c.xrpScanner.GetHeight()
}

// GetBlockScannerHeight returns blockscanner height
func (c *Client) GetBlockScannerHeight() (int64, error) {
	return c.blockScanner.PreviousHeight(), nil
}

// RollbackBlockScanner rolls back the block scanner to the last observed block
func (c *Client) RollbackBlockScanner() error {
	return c.blockScanner.RollbackToLastObserved()
}

func (c *Client) GetLatestTxForVault(vault string) (string, string, error) {
	lastObserved, err := c.signerCacheManager.GetLatestRecordedTx(stypes.InboundCacheKey(vault, c.GetChain().String()))
	if err != nil {
		return "", "", err
	}
	lastBroadCasted, err := c.signerCacheManager.GetLatestRecordedTx(stypes.BroadcastCacheKey(vault, c.GetChain().String()))
	return lastObserved, lastBroadCasted, err
}

// GetAddress return current signer address, it will be bech32 encoded address
func (c *Client) GetAddress(poolPubKey common.PubKey) string {
	addr, err := poolPubKey.GetAddress(c.GetChain())
	if err != nil {
		c.logger.Err(err).Str("pool_pub_key", poolPubKey.String()).Msg("fail to get pool address")
		return ""
	}
	return addr.String()
}

func (c *Client) GetAccount(pkey common.PubKey, height *big.Int) (common.Account, error) {
	addr, err := pkey.GetAddress(c.GetChain())
	if err != nil {
		return common.Account{}, fmt.Errorf("failed to convert address (%s) from bech32: %w", pkey, err)
	}
	return c.GetAccountByAddress(addr.String(), height)
}

// GetVaultAccount resolves the chain-specific vault pubkey before querying balances.
func (c *Client) GetVaultAccount(vault ttypes.Vault, height *big.Int) (common.Account, error) {
	accountPubKey, err := vault.AlgoPubKey(c.GetChain())
	if err != nil {
		return common.Account{}, err
	}
	return c.GetAccount(accountPubKey, height)
}

func (c *Client) GetAccountByAddress(address string, height *big.Int) (common.Account, error) {
	aiReq := account.InfoRequest{
		Account:     txtypes.Address(address),
		LedgerIndex: qcommon.Current, // Query current/non-closed/non-validated ledger
	}
	if height != nil && height.Sign() > 0 {
		aiReq.LedgerIndex = qcommon.LedgerIndex(height.Int64())
	}
	return c.accountInfo(aiReq)
}

// accountInfo runs an account_info request and converts the response to a
// common.Account. Shared by the current-ledger (GetAccountByAddress) and
// validated-ledger (getValidatedAccount) readers so the balance/coins/sequence
// conversion lives in one place.
func (c *Client) accountInfo(aiReq account.InfoRequest) (common.Account, error) {
	aiResp, err := c.rpcClient.GetAccountInfo(&aiReq)
	if err != nil {
		return common.Account{}, err
	}
	balance := sdkmath.NewUint(aiResp.AccountData.Balance.Uint64())
	coins, err := fromXrpToThorchain(txtypes.XRPCurrencyAmount(balance.Uint64()))
	if err != nil {
		return common.Account{}, err
	}
	return common.Account{
		Sequence:      int64(aiResp.AccountData.Sequence),
		AccountNumber: 0,
		Coins:         common.NewCoins(coins),
	}, nil
}

// getValidatedAccount reads the account from the VALIDATED ledger. Signing must use
// this, never the current/open ledger (GetAccountByAddress's default): the open
// ledger includes tentatively-applied, not-yet-validated txs and advances before
// consensus, so it differs between nodes. Reading the validated ledger removes that
// per-node source of divergence. NOTE: "validated" is each node's LATEST validated
// ledger, so nodes straddling a validation boundary can still briefly differ — full
// cross-node determinism needs a consensus-agreed validated snapshot, tracked as a
// develop follow-up; this is the safe patch-level step.
func (c *Client) getValidatedAccount(pkey common.PubKey) (common.Account, error) {
	addr, err := pkey.GetAddress(c.GetChain())
	if err != nil {
		return common.Account{}, fmt.Errorf("failed to convert address (%s) from bech32: %w", pkey, err)
	}
	return c.accountInfo(account.InfoRequest{
		Account:     txtypes.Address(addr.String()),
		LedgerIndex: qcommon.Validated,
	})
}

func (c *Client) processOutboundTx(tx stypes.TxOutItem) (*transactions.Payment, error) {
	fromAddr, err := tx.VaultPubKey.GetAddress(c.GetChain())
	if err != nil {
		return nil, fmt.Errorf("failed to convert address (%s) to bech32: %w", tx.VaultPubKey.String(), err)
	}

	if len(tx.Coins) != 1 {
		return nil, fmt.Errorf("cannot send more than 1 set of coins, trying %d set coins", len(tx.Coins))
	}

	signingPubKey, err := tx.VaultPubKey.Secp256K1()
	if err != nil {
		return nil, err
	}

	coin, err := fromThorchainToXrp(tx.Coins[0])
	if err != nil {
		return nil, err
	}

	payment := transactions.Payment{
		BaseTx: transactions.BaseTx{
			Account:       txtypes.Address(fromAddr),
			SigningPubKey: hex.EncodeToString(signingPubKey.SerializeCompressed()),
		},
		Amount:      coin,
		Destination: txtypes.Address(tx.ToAddress.String()),
	}

	// Network id is required when > 1024 (i.e. mocknet/standalone) and must not be included for mainnet/testnet
	if c.networkID > 1024 {
		payment.BaseTx.NetworkID = c.networkID
	}

	return &payment, nil
}

// verifyBroadcast is the signer-cache verifyFn: it reports whether the recorded
// broadcast sig is on chain, via the rippled `tx` query (bounded by a timeout).
// Only a matching validated receipt can prove execution failure. Missing
// history, in-flight transactions and RPC errors are ambiguous.
func (c *Client) verifyBroadcast(sig string) signercache.LookupResult {
	// Wrap the lookup in an explicit timeout to bound the signer goroutine.
	type lookupRes struct {
		res rpc.XRPLResponse
		err error
	}
	resultCh := make(chan lookupRes, 1)
	go func() {
		res, rpcErr := c.rpcClient.Request(&requests.TxRequest{Transaction: sig})
		resultCh <- lookupRes{res: res, err: rpcErr}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var res rpc.XRPLResponse
	var rpcErr error
	select {
	case r := <-resultCh:
		res, rpcErr = r.res, r.err
	case <-ctx.Done():
		rpcErr = ctx.Err()
	}
	// The xrpl-go client surfaces a rippled result-level error (e.g. txnNotFound for
	// a missing tx) as a non-nil rpcErr with a NIL response — so we cannot recover
	// searched_all to distinguish a genuinely-absent tx from a pruned (online_delete)
	// node. Treating txnNotFound as definitive absence would risk clearing the cache
	// and re-signing a tx that a pruned node simply couldn't find (double-spend), so
	// any error is fail-closed ambiguous.
	if rpcErr != nil || res == nil {
		return signercache.LookupAmbiguous
	}
	result, validated := validatedResult(res, sig)
	if !validated {
		return signercache.LookupAmbiguous
	}
	if strings.HasPrefix(result, "tec") {
		return signercache.LookupFailed
	}
	return signercache.LookupFound
}

// validatedResult binds both recovery and delivery decisions to the queried
// payment. Inclusion alone is enough to keep the guard, even without metadata.
func validatedResult(res rpc.XRPLResponse, expected string) (string, bool) {
	var receipt requests.TxResponse
	if res == nil || res.GetResult(&receipt) != nil || !receipt.Validated ||
		receipt.Hash == "" || !strings.EqualFold(string(receipt.Hash), expected) {
		return "", false
	}
	meta, _ := receipt.Meta.(map[string]any)
	result, _ := meta["TransactionResult"].(string)
	return result, true
}

// signingMetadata resolves the XRP account sequence (and block height) to sign an
// outbound with.
//
// A checkpoint from a prior attempt pins the sequence, and the pin is NEVER moved:
// re-signing the exact same transaction can never double-spend. Lowering a pinned
// sequence is unsafe — an above-validated pin can carry a signature a peer sub-party
// already combined (this node's keysign failing does not prove the party's did), and
// XRP outbounds currently carry no LastLedgerSequence, so that floating signature
// could re-validate when the account later reaches its sequence (a second delivery).
// The backlog of divergent checkpoints is cleared out-of-band, not by moving
// pins here. A pin that unmarshals to a non-positive sequence is treated as absent (a
// zero sequence is never a real signed XRP sequence, so it can carry no signature and
// nothing can double-spend) and falls through to a fresh read — so a malformed
// checkpoint self-heals instead of wedging the outbound at sequence 0 forever.
//
// Without a usable checkpoint the sequence is read from the VALIDATED ledger, never
// the open/current ledger whose tentatively-applied txs differ between nodes. This
// removes the per-node divergence behind the telCAN_NOT_QUEUE backlog.
//
// A serial-drain gate then reads the CURRENT (open) ledger from the same rippled: if its
// sequence is ahead of the validated one, this vault already has an applied-but-unvalidated
// outbound, so signing now would reuse that sequence — the gate returns ErrTxPending (no
// signature, no checkpoint) and the item re-reads next round. The signed sequence still
// comes only from the validated ledger. The gate holds no node-local state and cannot
// wedge: if the in-flight tx is dropped, the open ledger falls back to the validated
// sequence and the wait ends.
//
// This is still not a full determinism guarantee: "validated" is each node's latest
// validated ledger (nodes straddling a validation boundary can briefly differ), and
// XRP outbounds carry no LastLedgerSequence. Full cross-node determinism + pipelining
// need a consensus-agreed validated snapshot + a LastLedgerSequence + a bounded re-sync,
// tracked for develop as a follow-up.
func (c *Client) signingMetadata(tx stypes.TxOutItem, currentHeight int64) (XrpMetadata, error) {
	if tx.Checkpoint != nil {
		meta := XrpMetadata{}
		if err := json.Unmarshal(tx.Checkpoint, &meta); err != nil {
			c.logger.Err(err).Msg("fail to unmarshal checkpoint")
			return XrpMetadata{}, err
		}
		if meta.SeqNumber > 0 {
			return meta, nil
		}
		// Malformed/empty checkpoint (non-positive sequence): it can carry no valid
		// signature, so ignore it and read the validated ledger rather than pin 0.
		c.logger.Error().RawJSON("checkpoint", tx.Checkpoint).
			Msg("ignoring xrp checkpoint with non-positive sequence; reading validated ledger")
	}

	acc, err := c.getValidatedAccount(tx.VaultPubKey)
	if err != nil {
		return XrpMetadata{}, fmt.Errorf("fail to get validated account info: %w", err)
	}
	// Serial-drain gate: read the current (open) ledger from the same rippled. If either
	// read fails we return the error (never sign on a half-read). A current sequence ahead
	// of the validated one means a prior outbound from this vault is applied but not yet
	// validated; defer with ErrTxPending (no signature, no checkpoint) so the item re-reads
	// next round once that tx validates — or, if it is dropped, once the open ledger falls
	// back. A loser that slips through the validation-boundary race (a node whose open
	// ledger had not yet seen the prior tx) can return tefPAST_SEQ. Check the
	// signed hash and validated sequence consumer before releasing it for
	// rescheduling. Missing history alone cannot rule out delivery.
	cur, err := c.GetAccount(tx.VaultPubKey, nil)
	if err != nil {
		return XrpMetadata{}, fmt.Errorf("fail to get current account info: %w", err)
	}
	if cur.Sequence > acc.Sequence {
		c.logger.Info().
			Str("vault", tx.VaultPubKey.String()).
			Int64("validated_seq", acc.Sequence).
			Int64("current_seq", cur.Sequence).
			Msg("xrp serial drain: prior outbound applied but not yet validated; deferring new sign")
		return XrpMetadata{}, chainclienttypes.ErrTxPending
	}
	return XrpMetadata{
		SeqNumber:   acc.Sequence,
		BlockHeight: currentHeight,
	}, nil
}

// SignTx signs the given TxArrayItem.
func (c *Client) SignTx(tx stypes.TxOutItem, thorchainHeight int64) (signedTx, checkpoint []byte, _ *stypes.TxInItem, err error) {
	defer func() {
		if err != nil {
			// The serial-drain gate defers a new outbound with ErrTxPending before any
			// keysign: it is normal back-pressure, not a signing failure, so don't log it
			// as "failed to sign tx" or post a keysign-failure to THORChain.
			if errors.Is(err, chainclienttypes.ErrTxPending) {
				return
			}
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

	msg, err := c.processOutboundTx(tx)
	if err != nil {
		c.logger.Err(err).Msg("failed to process outbound tx")
		return nil, nil, nil, err
	}

	currentHeight, err := c.xrpScanner.GetHeight()
	if err != nil {
		c.logger.Err(err).Msg("fail to get current block height")
		return nil, nil, nil, err
	}

	meta, err := c.signingMetadata(tx, currentHeight)
	if err != nil {
		return nil, nil, nil, err
	}

	// serialize the checkpoint for later
	checkpointBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fail to marshal checkpoint: %w", err)
	}

	// gas rate from gas rate units to THORChain decimals
	gasCoin := c.cfg.ChainID.NativeGasToThorCoin(cosmos.NewUint(uint64(tx.GasRate)))
	if gasCoin.Amount.IsZero() {
		gasCoin.Amount = cosmos.OneUint()
	}

	feeCurrency, err := fromThorchainToXrp(gasCoin)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("fail to get fee: %w", err)
	}

	fee, ok := feeCurrency.(txtypes.XRPCurrencyAmount)
	if !ok {
		return nil, nil, nil, fmt.Errorf("fail to cast fee to xrp currency amount")
	}

	msg.Sequence = uint32(meta.SeqNumber)
	msg.Fee = fee
	// For memoless outbounds, skip adding memo to the transaction
	if tx.Memo != "" {
		msg.BaseTx.Memos = []txtypes.MemoWrapper{
			{
				Memo: txtypes.Memo{
					MemoData: hex.EncodeToString([]byte(tx.Memo)),
				},
			},
		}
	}

	txBytes, err := c.signMsg(msg, tx.VaultPubKey, thorchainHeight)
	if err != nil {
		if errors.Is(err, tss.ErrNotSelectedForKeysign) {
			return nil, nil, nil, nil
		}
		// A keysign failing on a PINNED checkpoint is worth surfacing: the pin is never
		// moved (a peer sub-party may already hold a combined signature at that sequence),
		// so a split keysign re-signs the same pinned sequence every retry and the item
		// stalls its vault's queue until it goes stale / THORChain reschedules it. The
		// pinned sequence/height are not visible otherwise (TxOutItem.Checkpoint is
		// json:"-"), so log them to make a stalled vault visible. Only log for a GENUINE
		// pin: a malformed checkpoint self-heals to a fresh validated read (meta is not the
		// pin then), so re-read the checkpoint and log its own sequence, not meta's.
		if tx.Checkpoint != nil {
			var pin XrpMetadata
			if json.Unmarshal(tx.Checkpoint, &pin) == nil && pin.SeqNumber > 0 {
				c.logger.Warn().
					Str("vault", tx.VaultPubKey.String()).
					Int64("pinned_seq", pin.SeqNumber).
					Int64("pinned_block_height", pin.BlockHeight).
					Err(err).
					Msg("keysign failed on pinned xrp checkpoint")
			}
		}
		return nil, checkpointBytes, nil, fmt.Errorf("failed to sign message: %w", err)
	}

	// Bind the exact signed bytes even if an instant observation cannot be constructed.
	blobHex := hex.EncodeToString(txBytes)
	txID, err := hash.SignTxBlob(blobHex)
	if err != nil {
		c.logger.Err(err).Msg("error retrieving txid for instant observation")
		return txBytes, nil, nil, nil
	}
	c.swapReplacementProof(tx.VaultPubKey.String(), check.BindReplacement(txID))
	fromAddr, err := tx.VaultPubKey.GetAddress(c.GetChain())
	if err != nil {
		c.logger.Err(err).Msg("error retrieving from address for instant observation")
		return txBytes, nil, nil, nil
	}
	txIn := stypes.NewTxInItem(
		currentHeight,
		txID,
		tx.Memo,
		fromAddr.String(),
		tx.ToAddress.String(),
		tx.Coins,
		common.Gas([]common.Coin{gasCoin}),
		tx.VaultPubKey,
		"",
		"",
		nil,
	)

	return txBytes, nil, txIn, nil
}

// signMsg takes a payment msg and signs it using either private key or TSS.
func (c *Client) signMsg(
	payment *transactions.Payment,
	pubkey common.PubKey,
	thorchainHeight int64,
) ([]byte, error) {
	xrpPubKey, err := pubkey.Secp256K1()
	if err != nil {
		return nil, err
	}

	flatTx := payment.Flatten()
	encodedTx, err := binarycodec.EncodeForSigning(flatTx)
	if err != nil {
		return nil, err
	}

	signBytes, err := hex.DecodeString(encodedTx)
	if err != nil {
		return nil, err
	}

	var derSignature []byte
	if c.localKeyManager.PublicKeyHex == hex.EncodeToString(xrpPubKey.SerializeCompressed()) {
		derSignature, err = c.localKeyManager.Sign(signBytes)
		if err != nil {
			return nil, fmt.Errorf("unable to sign using localKeyManager: %w", err)
		}
	} else {
		hashedMsg := sha512.Sum512(signBytes)
		var signature []byte
		signature, _, err = c.tssKeyManager.RemoteSign(hashedMsg[:32], common.SigningAlgoSecp256k1, pubkey.String(), thorchainHeight)
		if err != nil {
			c.logger.Err(err).Msg("xrp remote sign")
			return nil, fmt.Errorf("error, xrp remote sign: %w", err)
		}
		if signature == nil {
			return nil, tss.ErrNotSelectedForKeysign
		}
		if len(signature) < 64 {
			c.logger.Error().Msg("xrp remote sign, signature is <64 bytes")
			return nil, fmt.Errorf("error, xrp remote sign, signature is <64 bytes")
		}
		// Extract R and S from the signature
		// The signature is in the format R || S || V where V is the recovery ID
		r := new(big.Int).SetBytes(signature[:32])
		s := new(big.Int).SetBytes(signature[32:64])

		// Create an ECDSASignature struct for ASN.1 DER encoding
		sig := secp256k1.ECDSASignature{
			R: r,
			S: s,
		}

		// Encode the signature in DER format
		derSignature, err = asn1.Marshal(sig)
		if err != nil {
			return nil, fmt.Errorf("failed to DER encode signature: %w", err)
		}
	}
	flatTx["TxnSignature"] = hex.EncodeToString(derSignature) // use flatTx so we don't need to call autofill again

	// Ensure the signature is valid
	if !verifySignature(signBytes, derSignature, xrpPubKey.SerializeCompressed()) {
		return nil, fmt.Errorf("unable to verify signature with secpPubKey")
	}

	txHex, err := binarycodec.Encode(flatTx)
	if err != nil {
		return nil, err
	}

	txBytes, err := hex.DecodeString(txHex)
	if err != nil {
		return nil, err
	}

	return txBytes, nil
}

func verifySignature(signBytes, signature, compressedPubKey []byte) bool {
	// Hash the transaction data
	messageHashFull := sha512.Sum512(signBytes)
	messageHash := messageHashFull[:32]

	// Parse the DER signature
	var sig secp256k1.ECDSASignature
	_, err := asn1.Unmarshal(signature, &sig)
	if err != nil {
		return false
	}

	// Prepare signature in the format expected by VerifySignature
	// Ensure R and S are padded to 32 bytes
	rBytes := secp256k1.PaddedBytes(sig.R, 32)
	sBytes := secp256k1.PaddedBytes(sig.S, 32)

	// Verify the signature
	return ethcrypto.VerifySignature(
		compressedPubKey,
		messageHash,
		append(rBytes, sBytes...),
	)
}

// broadcastTx submits the blob and returns the engine result (so the caller can
// distinguish the ambiguous tefPAST_SEQ from a definite success). It errors only on a
// result that is neither a success nor a retryable "already seen this sequence/tx".
func (c *Client) broadcastTx(txBlob string) (engineResult string, err error) {
	response, err := c.rpcClient.Submit(txBlob, true)
	if err != nil {
		return "", fmt.Errorf("broadcast msg failed, %w", err)
	}

	// So for other scenario , like transaction already in mempool , invalid account sequence # , the transaction can be rescheduled , and retried
	// If we get tefPAST_SEQ, tx is already in current ledger, most likely by another validator.
	// tefALREADY means this exact tx was already applied, e.g. a retried submit.
	if response.EngineResult != "tesSUCCESS" && response.EngineResult != "tefPAST_SEQ" &&
		response.EngineResult != "tefALREADY" {
		c.logger.Info().Interface("broadcastRes", response).Msg("XRP BroadcastTx failed")
		// Only malformed transactions are unambiguously rejected here.
		// Queued, provisional and unknown results can still reach a ledger.
		if strings.HasPrefix(response.EngineResult, "tem") {
			return response.EngineResult, fmt.Errorf("%w: %s", chainclienttypes.ErrBroadcastRejected, response.EngineResult)
		}
		return response.EngineResult, fmt.Errorf("transaction failed to submit with engine result: %s", response.EngineResult)
	}
	c.logger.Info().Interface("broadcastRes", response).Msg("XRP BroadcastTx success")
	return response.EngineResult, nil
}

// xrpTxStatus is the resolved on-chain state of a signed XRP tx, used to decide whether
// a broadcast is settled on chain (delivered, or failed with a tec* result) or still
// unknown.
type xrpTxStatus int

const (
	// xrpTxUnknown: the RPC/parse failed, or the tx is seen but not yet validated — no
	// definite answer, so retry/wait rather than acting.
	xrpTxUnknown xrpTxStatus = iota
	// xrpTxNotFound: the RPC answered and the tx is on no ledger (txnNotFound).
	xrpTxNotFound
	// xrpTxValidatedSuccess: validated in a closed ledger with a tesSUCCESS result.
	xrpTxValidatedSuccess
	// xrpTxValidatedFailed: validated with a tec* result — the sequence is burned and the
	// fee spent, but it delivered nothing, so the outbound obligation is NOT met. The
	// signed tx is dead: see retireTecResult.
	xrpTxValidatedFailed
)

// xrpTxStatusOf resolves a tx hash to one of the xrpTxStatus states. It distinguishes a
// definitive txnNotFound (the node answered: not on chain) from a transport/parse error
// (unknown), so callers never act on a flaky lookup.
func (c *Client) xrpTxStatusOf(txHash string) xrpTxStatus {
	status, _ := c.xrpTxResultOf(txHash)
	return status
}

// xrpTxResultOf is xrpTxStatusOf plus the validated TransactionResult code, if any.
func (c *Client) xrpTxResultOf(txHash string) (xrpTxStatus, string) {
	res, err := c.rpcClient.Request(&requests.TxRequest{Transaction: txHash})
	if err != nil {
		var ce *rpc.ClientError
		if errors.As(err, &ce) && ce.ErrorString == "txnNotFound" {
			return xrpTxNotFound, ""
		}
		// transport, timeout, or any other error result — we do not know.
		return xrpTxUnknown, ""
	}
	result, validated := validatedResult(res, txHash)
	if !validated {
		return xrpTxUnknown, ""
	}
	switch {
	case result == "tesSUCCESS":
		return xrpTxValidatedSuccess, result
	case strings.HasPrefix(result, "tec"): // claimed-cost failure: sequence burned, delivered nothing
		return xrpTxValidatedFailed, result
	default:
		// a validated tx never carries a tef/ter/tem/tel result, so an unrecognized code
		// is an unexpected response — fail safe as unknown rather than as a failure.
		return xrpTxUnknown, ""
	}
}

// cacheSent records an outbound in the signer cache so it is not re-signed. Reached on a
// validated tesSUCCESS (confirmed delivered) or on a fresh submit-time tesSUCCESS (accepted
// optimistically, as the prior code did — THORChain reschedules it if it never validates).
func (c *Client) cacheSent(tx stypes.TxOutItem, txHash string, proof *signercache.ReplacementProof) (string, error) {
	expiry := time.Now().Add(c.getSignerCacheExpiry()).UnixMilli()
	err := c.signerCacheManager.RecordAcceptedBroadcast(tx.CacheHash(), tx.CacheVault(c.GetChain()), txHash, expiry, proof, c.verifyBroadcast)
	if errors.Is(err, signercache.ErrSignerCacheConflict) {
		return "", err
	}
	if err != nil {
		// Preserve acceptance in the signer queue. Only the cache write needs
		// retrying, even if the original signing window has since closed.
		return txHash, fmt.Errorf("record accepted XRP transaction %s: %w: %w", txHash, signercache.ErrSignerCacheUnavailable, err)
	}
	return txHash, nil
}

// SignedTxID derives the submission ID from the exact bytes sent to rippled.
func (c *Client) SignedTxID(signed []byte) (string, error) {
	return hash.SignTxBlob(hex.EncodeToString(signed))
}

// RetryAcceptedTxCache cannot submit or re-sign. A retry no longer holds the
// original sign-time proof, so replacement requires fresh failure evidence.
func (c *Client) RetryAcceptedTxCache(tx stypes.TxOutItem, signed []byte, acceptedID string) error {
	id, err := c.SignedTxID(signed)
	if err != nil {
		return fmt.Errorf("hash accepted XRP transaction: %w", err)
	}
	if !strings.EqualFold(id, acceptedID) {
		return errors.New("accepted XRP transaction ID does not match signed bytes")
	}
	_, err = c.cacheSent(tx, id, nil)
	return err
}

// BroadcastTx submits the signed XRP tx (or confirms a prior submit) and reports it to
// the signer. An AMBIGUOUS accept — tefPAST_SEQ ("the sequence is already past") or
// tefALREADY ("this exact tx already seen") — is treated as sent ONLY if this exact tx
// hash is confirmed validated with tesSUCCESS; a tec* failure burns the sequence but pays
// nothing, and a bare txnNotFound is not proof of anything (a pruned node drops a tx it
// delivered). A fresh submit-time tesSUCCESS is still accepted optimistically, as the prior
// code did (THORChain reschedules it if it never validates).
//
// A tx validated with a tec* result is retired for THORChain to reschedule (see
// retireTecResult), never re-signed here. Nor is a tx re-signed on a mere absence, which
// would risk paying a delivered tx twice.
func (c *Client) BroadcastTx(tx stypes.TxOutItem, txBytes []byte) (string, error) {
	proof := c.swapReplacementProof(tx.VaultPubKey.String(), nil)
	txBlob := hex.EncodeToString(txBytes)
	txHash, err := hash.SignTxBlob(txBlob)
	if err != nil {
		c.logger.Error().Msg("error hashing txBlob on broadcast")
		return "", err
	}

	// Has this tx already resolved on chain (a prior submit / another node)? Decide from
	// its result before re-submitting.
	switch status, result := c.xrpTxResultOf(txHash); status {
	case xrpTxValidatedSuccess:
		return c.cacheSent(tx, txHash, proof)
	case xrpTxValidatedFailed:
		return "", c.retireTecResult(txHash, result, "")
	}
	// xrpTxNotFound (never submitted) or xrpTxUnknown (lookup flaked) — (re-)submit.

	engineResult, bErr := c.broadcastTx(txBlob)
	if bErr != nil {
		return "", bErr
	}

	// tefPAST_SEQ ("sequence already past") and tefALREADY ("this exact tx already seen")
	// are NOT proof of delivery. Confirm on chain before caching as sent.
	switch engineResult {
	case "tefPAST_SEQ":
		switch status, result := c.xrpTxResultOf(txHash); status {
		case xrpTxValidatedSuccess:
			// our tx is the one that consumed the sequence and it succeeded.
		case xrpTxValidatedFailed:
			// our exact tx consumed the sequence with a tec* failure.
			return "", c.retireTecResult(txHash, result, engineResult)
		default: // xrpTxNotFound or xrpTxUnknown
			// A pruned node can report txnNotFound even after delivery.
			if c.sequenceConsumedByOtherPayment(txBlob, txHash) {
				return "", fmt.Errorf("xrp sequence for %s consumed by another payment: %w", txHash, chainclienttypes.ErrTxExpired)
			}
			return "", fmt.Errorf("xrp tefPAST_SEQ: cannot confirm tx %s is a validated success; retrying", txHash)
		}
	case "tefALREADY":
		// The same-hash tx is already seen; it may still validate at its sequence, so NEVER
		// retire on absence (re-signing at a new sequence while the original is pending
		// would double-pay). Only a confirmed result is actionable.
		switch status, result := c.xrpTxResultOf(txHash); status {
		case xrpTxValidatedSuccess:
			// delivered — cache as sent.
		case xrpTxValidatedFailed:
			return "", c.retireTecResult(txHash, result, engineResult)
		default: // xrpTxNotFound / xrpTxUnknown — wait and re-check, do not cache.
			return "", fmt.Errorf("xrp tefALREADY: cannot confirm tx %s on chain yet; retrying", txHash)
		}
	}
	// tesSUCCESS (fresh optimistic accept), or a tefPAST_SEQ/tefALREADY confirmed as a
	// validated success above.
	return c.cacheSent(tx, txHash, proof)
}

// sequenceConsumedByOtherPayment checks one recent page for positive proof
// of a competing payment. A later account sequence or a different hash alone
// cannot exclude a successful payout under another signature. Missing or
// incomplete history leaves the original submission guarded.
func (c *Client) sequenceConsumedByOtherPayment(blob, id string) bool {
	signed, err := binarycodec.Decode(blob)
	if err != nil {
		return false
	}
	sender, _ := signed["Account"].(string)
	sequence, _ := signed["Sequence"].(uint32)
	destination, _ := signed["Destination"].(string)
	if sender == "" || sequence == 0 || destination == "" {
		return false
	}

	// account_tx API v2 puts the hash outside tx_json.
	res, err := c.rpcClient.Request(&account.TransactionsRequest{
		Account: txtypes.Address(sender), LedgerIndexMin: -1, LedgerIndexMax: -1, Limit: 32,
	})
	var history struct {
		Account      string
		Validated    bool
		Transactions []struct {
			Validated bool
			Hash      string
			Tx        struct {
				Account, TransactionType, Destination string
				Sequence                              uint32
			} `json:"tx_json"`
			Meta struct{ TransactionResult string }
		}
	}
	if err != nil || res == nil || res.GetResult(&history) != nil || !history.Validated || history.Account != sender {
		return false
	}
	for _, entry := range history.Transactions {
		tx := entry.Tx
		if !entry.Validated || tx.Account != sender || tx.Sequence != sequence || tx.TransactionType != "Payment" {
			continue
		}
		hashBytes, hashErr := hex.DecodeString(entry.Hash)
		if hashErr != nil || len(hashBytes) != 32 || strings.EqualFold(entry.Hash, id) {
			return false
		}
		result := entry.Meta.TransactionResult
		return strings.HasPrefix(result, "tec") ||
			(result == "tesSUCCESS" && addresscodec.IsValidClassicAddress(tx.Destination) && tx.Destination != destination)
	}
	return false
}

// retireTecResult reports txHash, validated with the tec* result code, as a dead
// signing attempt. A tec* result burns the sequence and the fee but delivers nothing, and
// signing the outbound again from this vault fails the same way: destination-side codes
// (tecDST_TAG_NEEDED, tecNO_PERMISSION, tecNO_DST_INSUF_XRP) are permanent, and a
// sender-side code such as tecUNFUNDED_PAYMENT needs another vault. ErrTxExpired makes the
// signer retire the attempt without re-signing it, without observing it as sent and without
// a signer-cache entry. THORChain never observes the tx (the scanner skips non-tesSUCCESS
// results), so it reschedules the outbound once its signing period passes.
func (c *Client) retireTecResult(txHash, result, engineResult string) error {
	c.logger.Warn().Str("txHash", txHash).Str("result", result).Str("engine_result", engineResult).
		Msg("xrp outbound validated with a tec* result; retiring the attempt for THORChain to reschedule")
	return fmt.Errorf("xrp tx %s validated with %s: %w", txHash, result, chainclienttypes.ErrTxExpired)
}

// LockTxOut retains per-vault sequence serialization across signing and
// broadcast. Observers and other vaults can still change cache ownership,
// so the store also compares the verified payment snapshot.
func (c *Client) LockTxOut(tx stypes.TxOutItem) func() {
	vault := tx.VaultPubKey.String()
	lock := c.GetVaultLock(vault)
	lock.Lock()
	c.vaultLocksMu.Lock()
	if c.proofs == nil {
		c.proofs = make(map[string]*signercache.ReplacementProof)
	}
	c.proofs[vault] = nil
	c.vaultLocksMu.Unlock()
	return func() {
		c.vaultLocksMu.Lock()
		delete(c.proofs, vault)
		c.vaultLocksMu.Unlock()
		lock.Unlock()
	}
}

func (c *Client) swapReplacementProof(vault string, proof *signercache.ReplacementProof) *signercache.ReplacementProof {
	c.vaultLocksMu.Lock()
	defer c.vaultLocksMu.Unlock()
	previous, held := c.proofs[vault]
	if held {
		c.proofs[vault] = proof
	}
	return previous
}

// GetVaultLock returns the per-vault mutex the signer holds across SignTx+BroadcastTx,
// implementing the vaultLocker interface in bifrost/signer/sign.go. It serializes a
// single node's same-vault outbounds so they are processed one at a time (no intra-node
// race on the sequence read); it does NOT by itself keep two outbounds off the same
// account sequence — that is the serial-drain gate's job (see signingMetadata). The map
// holds one small mutex per vault pubkey and is not pruned; vault cardinality is bounded
// by churn (~daily), so the growth is negligible over process lifetime.
func (c *Client) GetVaultLock(vaultPubKey string) *sync.Mutex {
	c.vaultLocksMu.Lock()
	defer c.vaultLocksMu.Unlock()
	if c.vaultLocks == nil {
		c.vaultLocks = make(map[string]*sync.Mutex)
	}
	lock, ok := c.vaultLocks[vaultPubKey]
	if !ok {
		lock = &sync.Mutex{}
		c.vaultLocks[vaultPubKey] = lock
	}
	return lock
}

// ConfirmationCountReady xrp chain has almost instant finality, so doesn't need to wait for confirmation
func (c *Client) ConfirmationCountReady(txIn stypes.TxIn) bool {
	return true
}

// GetConfirmationCount determine how many confirmations are required
// NOTE: Xrp chains are instant finality, so confirmations are not needed.
// If the transaction was successful, we know it is included in a block and thus immutable.
func (c *Client) GetConfirmationCount(txIn stypes.TxIn) int64 {
	return 0
}

// getSignerCacheExpiry returns the configured signer-cache expiry (config signer_cache_expiry).
func (c *Client) getSignerCacheExpiry() time.Duration {
	return c.cfg.SignerCacheExpiry
}

// GetGasEstimateForSolvency returns the current gas fee estimate used by solvency checks.
func (c *Client) GetGasEstimateForSolvency() cosmos.Uint {
	// Prefer scanner-observed fee once initialized.
	lastFee := c.xrpScanner.getLastFee()
	if !lastFee.IsZero() {
		return c.cfg.ChainID.NativeGasToThorchain(lastFee)
	}

	// Fallback to the latest THORNode network fee for early/low-traffic periods where
	// scanner fee cache has not warmed yet.
	txSize, txRate, err := c.thorchainBridge.GetNetworkFee(c.cfg.ChainID)
	if err != nil || txSize == 0 || txRate == 0 {
		return cosmos.ZeroUint()
	}

	fee := cosmos.NewUint(txRate).MulUint64(txSize)
	return c.cfg.ChainID.NativeGasToThorchain(fee)
}

// OnObservedTxIn update the signer cache (in case we haven't already)
func (c *Client) OnObservedTxIn(txIn stypes.TxInItem, blockHeight int64) {
	if err := c.OnObservedTxInDurable(txIn, blockHeight); err != nil {
		c.logger.Err(err).Msg("fail to update signer cache")
	}
}

// OnObservedTxInDurable lets Observer retain the observation if persistence fails.
func (c *Client) OnObservedTxInDurable(txIn stypes.TxInItem, blockHeight int64) error {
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
