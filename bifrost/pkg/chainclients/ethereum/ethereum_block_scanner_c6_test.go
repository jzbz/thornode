package ethereum

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	ecommon "github.com/ethereum/go-ethereum/common"
	etypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	evmtypes "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm/types"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	btypes "gitlab.com/thorchain/thornode/v3/bifrost/blockscanner/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	thorcommon "gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// c6BlockJSON builds an eth_getBlockByNumber result for a single-tx block whose
// sole transaction reports `from` as the given 0x-less hex sender. The ethclient
// trusts the server-reported sender, so the signature need not recover to it.
// bloom is the block's logsBloom (use an all-zero bloom to force a receipt fetch
// in extractTxs, or the non-matching one below to isolate the owned-tx gate).
func c6BlockJSON(number, fromHexNoPrefix, bloom string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"difficulty":"0x2","extraData":"0x","baseFeePerGas":"0x1","gasLimit":"0x9e0f54","gasUsed":"0xabd3","hash":"0x60b24090796e2b129156e1cab41ef92ea49e56a516ff3a1cbd7252af700f2d14","logsBloom":"%s","miner":"0x0000000000000000000000000000000000000000","mixHash":"0x0000000000000000000000000000000000000000000000000000000000000000","nonce":"0x0000000000000000","number":"%s","parentHash":"0xf18470c54efec284fb5ad57c0ee4afe2774d61393bd5224ac5484b39a0a07556","receiptsRoot":"0x794a74d56ec50769a1400f7ae0887061b0ec3ea6702589a0b45b9102df2c9954","sha3Uncles":"0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347","size":"0x30a","stateRoot":"0x1c84090d7f5dc8137d6762e3d4babe10b30bf61fa827618346ae1ba8600a9629","timestamp":"0x6008f03a","totalDifficulty":"0xd7","transactions":[{"blockHash":"0x60b24090796e2b129156e1cab41ef92ea49e56a516ff3a1cbd7252af700f2d14","blockNumber":"%s","from":"0x%s","gas":"0x23273","gasPrice":"0x1","hash":"0x501d0b7fc8fcdff367280dc8b0c077f6beb9e324ad9550e2c0e34a2fa8e99aed","input":"0x","nonce":"0x1","to":"0x40bcd4db8889a8bf0b1391d0c819dcd9627f9d0a","transactionIndex":"0x0","value":"0x0","v":"0xa95","r":"0x614fa842510a4293d25ce4799a01a3d3cfeada4b79d7157c755bb4872984fff","s":"0x351e831427ca7e2f1b5f45b5101cc1d170d6fd8e7129378c8d55a6a436f403dc"}],"transactionsRoot":"0x4247bb112edbe20ee8cf406864b335f4a3aa215f65ea686c9820f056c637aca6","uncles":[]}}`, bloom, number, number, fromHexNoPrefix)
}

const (
	c6ZeroBloom = "0x" + "00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
)

// c6ReceiptRetryScanner builds a scanner whose eth_getTransactionReceipt handler
// is driven by receiptResponder (called with the 1-based attempt number, returns
// the JSON-RPC response body) and whose per-tx receipt calls are counted. The
// block has an empty bloom so receiptsMayProduceObservation forces a receipt
// fetch, and eth_getBlockReceipts errors so the per-tx getReceipt path (the one
// under test) is taken.
func c6ReceiptRetryScanner(c *C, s *BlockScannerTestSuite, receiptResponder func(attempt int) string) (*ETHScanner, *int32, func()) {
	var receiptCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch {
		case req.RequestURI == thorclient.ChainVersionEndpoint:
			_, _ = rw.Write([]byte(`{"current":"` + types2.GetCurrentVersion().String() + `"}`))
		case req.RequestURI == thorclient.PubKeysEndpoint:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/vaults/pubKeys.json")
		case req.RequestURI == thorclient.InboundAddressesEndpoint:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/inbound_addresses/inbound_addresses.json")
		case req.RequestURI == thorclient.AsgardVault:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/vaults/asgard.json")
		case strings.HasPrefix(req.RequestURI, thorclient.NodeAccountEndpoint):
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/nodeaccount/template.json")
		default:
			body, _ := io.ReadAll(req.Body)
			var r struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(body, &r)
			switch r.Method {
			case "eth_chainId":
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x539"}`))
			case "eth_gasPrice":
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
			case "eth_getBlockByNumber":
				// empty bloom -> receiptsMayProduceObservation forces a fetch.
				_, _ = rw.Write([]byte(c6BlockJSON("0x6b", "fabb9cc6ec839b1214bb11c53377a56a6ed81762", c6ZeroBloom)))
			case "eth_getBlockReceipts":
				// Error the batch path so the per-tx getReceipt path is taken.
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"boom"}}`))
			case "eth_getTransactionReceipt":
				attempt := int(atomic.AddInt32(&receiptCalls, 1))
				_, _ = rw.Write([]byte(receiptResponder(attempt)))
			}
		}
	}))

	ethClient, err := ethclient.Dial(server.URL)
	c.Assert(err, IsNil)
	storage, err := blockscanner.NewBlockScannerStorage("", config.LevelDBOptions{})
	c.Assert(err, IsNil)
	u, err := url.Parse(server.URL)
	c.Assert(err, IsNil)
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       u.Host,
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: "",
	}, s.m, s.keys)
	c.Assert(err, IsNil)
	pubKeyMgr, err := pubkeymanager.NewPubKeyManager(bridge, s.m)
	c.Assert(err, IsNil)
	c.Assert(pubKeyMgr.Start(), IsNil)

	bs, err := NewETHScanner(getConfigForTest(), storage, big.NewInt(1337), ethClient, bridge, s.m, pubKeyMgr, nil)
	c.Assert(err, IsNil)
	bs.globalNetworkFeeQueue = make(chan thorcommon.NetworkFee, 1)

	cleanup := func() {
		c.Assert(pubKeyMgr.Stop(), IsNil)
		c.Check(storage.Close(), IsNil)
		ethClient.Close()
		server.Close()
	}
	return bs, &receiptCalls, cleanup
}

const c6ReceiptTransportError = `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"boom"}}`

// c6ReceiptNotFound is a JSON-RPC success with a null result, which the ethclient
// maps to ethereum.NotFound — a definitive answer, not a transport blip.
const c6ReceiptNotFound = `{"jsonrpc":"2.0","id":1,"result":null}`

// TestReceiptFetchStopsRetryOnNotFound covers that the bounded inline retry stops
// as soon as a NotFound arrives (it does not waste retries on it — the block-level
// stall retry gives the lagging index time instead). The NotFound still stalls
// the forward scan (see H2 in errScanAvailability): FetchTxs returns an error.
func (s *BlockScannerTestSuite) TestReceiptFetchStopsRetryOnNotFound(c *C) {
	bs, receiptCalls, cleanup := c6ReceiptRetryScanner(c, s, func(attempt int) string {
		if attempt < receiptFetchAttempts {
			return c6ReceiptTransportError
		}
		return c6ReceiptNotFound
	})
	defer cleanup()

	_, err := bs.FetchTxs(int64(1), int64(1))
	c.Assert(err, NotNil) // NotFound for a canonical tx is an availability stall
	// Retried the transient errors, then stopped on the NotFound (no extra retry).
	c.Check(atomic.LoadInt32(receiptCalls), Equals, int32(receiptFetchAttempts))
}

// TestForwardScanStallsOnExhaustedReceipt covers the fail-closed forward path: a
// persistent transport receipt error, after exhausting the bounded retry, makes
// FetchTxs return an error so the scanner stalls at this height rather than
// losing the owned-vault observation — no block meta is saved and the height is
// not advanced, so the generic scanner retries the same height.
func (s *BlockScannerTestSuite) TestForwardScanStallsOnExhaustedReceipt(c *C) {
	bs, receiptCalls, cleanup := c6ReceiptRetryScanner(c, s, func(attempt int) string {
		return c6ReceiptTransportError
	})
	defer cleanup()

	// Request the height the fixture actually serves (block 0x6b), so the
	// persistence assertion below checks the block that would have been saved.
	_, err := bs.FetchTxs(int64(0x6b), int64(0x6b))
	c.Assert(err, NotNil) // fail-closed: the scanner stalls at this height
	// The error must wrap ErrUnavailableBlock so the shared scanner excludes it
	// from skipAheadIfStalled and retries this exact height rather than skipping
	// past the unobserved block after MaxResumeBlockLag.
	c.Check(errors.Is(err, btypes.ErrUnavailableBlock), Equals, true)
	c.Check(atomic.LoadInt32(receiptCalls), Equals, int32(receiptFetchAttempts))
	// Stalled before persisting any state: no block meta saved for the scanned
	// block, and the scanner height is not advanced.
	bm, mErr := bs.blockMetaAccessor.GetBlockMeta(0x6b)
	c.Assert(mErr, IsNil)
	c.Check(bm, IsNil)
	c.Check(bs.getCurrentBlockHeight(), Equals, int64(0))
}

// TestReorgReplayDropsExhaustedReceiptNoError covers the reorg path: on a reorg
// replay, an exhausted receipt fetch must NOT error (reprocessTxs has already
// committed the replacement block hashes, so erroring would discard observations
// already parsed and hide incomplete replay). extractTxs is called with
// reorg=true and drops only the single transaction, returning no error.
func (s *BlockScannerTestSuite) TestReorgReplayDropsExhaustedReceiptNoError(c *C) {
	bs, receiptCalls, cleanup := c6ReceiptRetryScanner(c, s, func(attempt int) string {
		return c6ReceiptTransportError
	})
	defer cleanup()

	block, err := bs.client.BlockByNumber(context.Background(), big.NewInt(0x6b))
	c.Assert(err, IsNil)

	txIn, err := bs.extractTxs(block, true)
	c.Assert(err, IsNil) // reorg replay never errors here
	c.Check(len(txIn.TxArray), Equals, 0)
	// The receipt was still retried before the tx was dropped.
	c.Check(atomic.LoadInt32(receiptCalls), Equals, int32(receiptFetchAttempts))
}

// TestReorgForwardBatchOrdering is the H1 guard Astra asked for: when a block is
// scanned while a reorg is detected at the previous height, processBlock must
// deliver the replayed observations BEFORE the forward ones, so TxArray[0] — the
// element observer.TxInKey derives the batch finality height from — is the replay
// (lower height), matching the pre-reorder baseline. If the order were reversed
// the forward observation's height would drive finality and old/new scanners
// would sign different payloads during a reorg.
func (s *BlockScannerTestSuite) TestReorgForwardBatchOrdering(c *C) {
	signer := etypes.NewPragueSigner(big.NewInt(Mainnet))
	vaultKey := secp256k1.GenPrivKeyFromSecret([]byte("c6-ordering-vault"))
	tm, err := cryptocodec.ToCmtPubKeyInterface(vaultKey.PubKey())
	c.Assert(err, IsNil)
	vaultPubKey, err := thorcommon.NewPubKeyFromCrypto(tm)
	c.Assert(err, IsNil)
	ecdsaKey, err := crypto.ToECDSA(vaultKey.Bytes())
	c.Assert(err, IsNil)

	// A vault-sent transaction with a failed receipt is a self-contained
	// observation (getTxInFromFailedTransaction): its sender is a pool address, so
	// it needs no router logs or token metadata to be observed.
	to := ecommon.HexToAddress("0x40bcd4db8889a8bf0b1391d0c819dcd9627f9d0a")
	vaultTx, err := etypes.SignNewTx(ecdsaKey, signer, &etypes.LegacyTx{
		Nonce: 1, GasPrice: big.NewInt(1e9), Gas: 90000, To: &to, Value: big.NewInt(0),
	})
	c.Assert(err, IsNil)

	// buildBlock serializes a one-tx block the way ethclient decodes it, with a
	// chosen number and parent hash (so a reorg can be forced at height 106).
	buildBlock := func(number int64, parentHash ecommon.Hash) string {
		header := &etypes.Header{
			Number: big.NewInt(number), BaseFee: big.NewInt(1e9), ParentHash: parentHash,
			TxHash: ecommon.Hash{1}, UncleHash: etypes.EmptyUncleHash, Difficulty: big.NewInt(1),
		}
		var fields map[string]any
		raw, _ := json.Marshal(header)
		_ = json.Unmarshal(raw, &fields)
		var txFields map[string]any
		raw, _ = json.Marshal(vaultTx)
		_ = json.Unmarshal(raw, &txFields)
		txFields["blockHash"] = header.Hash().Hex()
		txFields["blockNumber"] = fmt.Sprintf("0x%x", number)
		fields["hash"] = header.Hash().Hex()
		fields["uncles"] = []string{}
		fields["transactions"] = []map[string]any{txFields}
		out, _ := json.Marshal(fields)
		return string(out)
	}
	parent107 := ecommon.HexToHash("0x" + strings.Repeat("c", 64))
	failedJSON, err := json.Marshal(gateReceipt(vaultTx, 0))
	c.Assert(err, IsNil)

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var r struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &r)
		switch r.Method {
		case "eth_chainId":
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
		case "eth_getBlockByNumber":
			num := int64(0x6b)
			if len(r.Params) > 0 {
				var h string
				_ = json.Unmarshal(r.Params[0], &h)
				if parsed, perr := strconv.ParseInt(strings.TrimPrefix(h, "0x"), 16, 64); perr == nil {
					num = parsed
				}
			}
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + buildBlock(num, parent107) + `}`))
		case "eth_getBlockReceipts":
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"use per-tx"}}`))
		case "eth_getTransactionReceipt":
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(failedJSON) + `}`))
		}
	}))
	defer server.Close()
	ethClient, err := ethclient.Dial(server.URL)
	c.Assert(err, IsNil)
	defer ethClient.Close()
	storage, err := blockscanner.NewBlockScannerStorage("", config.LevelDBOptions{})
	c.Assert(err, IsNil)
	defer func() { c.Check(storage.Close(), IsNil) }()
	accessor, err := evm.NewLevelDBBlockMetaAccessor(prefixBlockMeta, prefixSignedTxItem, storage.GetInternalDb())
	c.Assert(err, IsNil)
	pkm, err := pubkeymanager.NewPubKeyManager(nil, nil)
	c.Assert(err, IsNil)
	pkm.AddPubKey(vaultPubKey, false, thorcommon.SigningAlgoSecp256k1)
	cfg := getConfigForTest()
	cfg.Concurrency = 2
	bs := &ETHScanner{
		cfg:               cfg,
		client:            ethClient,
		blockMetaAccessor: accessor,
		pubkeyMgr:         gatePubKeys{PubKeyValidator: pkm},
		eipSigner:         signer,
		gasCache:          make([]*big.Int, 0),
	}

	// Seed the previous height's meta with a hash that differs from block 107's
	// parent, so processReorg detects a reorg at 106 and replays it.
	c.Assert(accessor.SaveBlockMeta(106, &evmtypes.BlockMeta{
		Height:    106,
		BlockHash: "0x" + strings.Repeat("b", 64),
	}), IsNil)

	block107, err := bs.client.BlockByNumber(context.Background(), big.NewInt(0x6b))
	c.Assert(err, IsNil)

	txIn, err := bs.processBlock(block107)
	c.Assert(err, IsNil)
	c.Assert(len(txIn.TxArray), Equals, 2)
	// Replay (block 106) first, forward (block 107) last: TxArray[0] carries the
	// lower height, so the derived finality height matches the baseline order.
	c.Check(txIn.TxArray[0].BlockHeight, Equals, int64(106))
	c.Check(txIn.TxArray[1].BlockHeight, Equals, int64(107))
}

// c6SeededReorgHash is a stored block-meta hash that differs from the served
// block 107's parent hash, so processReorg (which checks the scanned height minus
// one = 106) detects a reorg and reprocessTxs would rewrite the meta.
const c6SeededReorgHash = "0x" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// TestForwardStallDoesNotCommitReorg guards the processBlock ordering: the
// forward block is extracted BEFORE processReorg, so a forward stall returns
// without committing any reorg side effect. Were the order reversed, a reorg
// coinciding with a receipt exhaustion would commit replacement block hashes and
// then be discarded by the stall, permanently losing the replayed observations.
// The seeded meta is at height 106 (= scanned 107 minus one) so processReorg
// actually inspects it; a reversed order would rewrite it, a forward stall leaves
// it untouched.
func (s *BlockScannerTestSuite) TestForwardStallDoesNotCommitReorg(c *C) {
	bs, _, cleanup := c6ReceiptRetryScanner(c, s, func(attempt int) string {
		return c6ReceiptTransportError
	})
	defer cleanup()

	c.Assert(bs.blockMetaAccessor.SaveBlockMeta(106, &evmtypes.BlockMeta{
		Height:    106,
		BlockHash: c6SeededReorgHash,
	}), IsNil)

	_, err := bs.FetchTxs(int64(0x6b), int64(0x6b))
	c.Assert(err, NotNil) // forward stall

	// processReorg never ran: the seeded meta at 106 is untouched.
	bm, mErr := bs.blockMetaAccessor.GetBlockMeta(106)
	c.Assert(mErr, IsNil)
	c.Assert(bm, NotNil)
	c.Check(bm.BlockHash, Equals, c6SeededReorgHash)
}

// TestNotFoundReceiptStallsForwardScan covers H2: a receipt reported NotFound for
// a transaction present in the fetched (canonical) block means the provider's
// receipt index is lagging, not that the transaction needs no observation. It is
// an availability stall, not a silent drop — FetchTxs returns an error so the
// scanner retries the height. getReceipt does not retry a NotFound (count == 1):
// the block-level retry, not the inline one, waits out the lagging index.
func (s *BlockScannerTestSuite) TestNotFoundReceiptStallsForwardScan(c *C) {
	bs, receiptCalls, cleanup := c6ReceiptRetryScanner(c, s, func(attempt int) string {
		return c6ReceiptNotFound
	})
	defer cleanup()

	// Request the height the fixture serves (block 0x6b) so the persistence
	// assertion checks the block that would have been saved.
	_, err := bs.FetchTxs(int64(0x6b), int64(0x6b))
	c.Assert(err, NotNil) // fail-closed: lagging receipt index stalls, not drops
	// Like any availability stall, the error wraps ErrUnavailableBlock so the
	// shared scanner retries this exact height rather than skipping it.
	c.Check(errors.Is(err, btypes.ErrUnavailableBlock), Equals, true)
	c.Check(atomic.LoadInt32(receiptCalls), Equals, int32(1))
	// Stalled before persisting any state.
	bm, mErr := bs.blockMetaAccessor.GetBlockMeta(0x6b)
	c.Assert(mErr, IsNil)
	c.Check(bm, IsNil)
	c.Check(bs.getCurrentBlockHeight(), Equals, int64(0))
}

// TestNotFoundReceiptDropsOnReorg covers that the H2 NotFound stall is forward-only:
// on a reorg replay (extractTxs reorg=true) a NotFound receipt drops the single
// transaction and returns no error, so it cannot discard observations already
// parsed from a replacement block.
func (s *BlockScannerTestSuite) TestNotFoundReceiptDropsOnReorg(c *C) {
	bs, _, cleanup := c6ReceiptRetryScanner(c, s, func(attempt int) string {
		return c6ReceiptNotFound
	})
	defer cleanup()

	block, err := bs.client.BlockByNumber(context.Background(), big.NewInt(0x6b))
	c.Assert(err, IsNil)

	txIn, err := bs.extractTxs(block, true)
	c.Assert(err, IsNil) // reorg replay never errors here
	c.Check(len(txIn.TxArray), Equals, 0)
}
