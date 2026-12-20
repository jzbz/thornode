package utxo

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcec"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcutil"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	sutxo "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/zcash"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	btctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/txscript"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// CoverageBackfillSuite focuses on testing uncovered functions for the utxo package.
type CoverageBackfillSuite struct {
	client *Client
	server *httptest.Server
	bridge thorclient.ThorchainBridge
	cfg    config.BifrostChainConfiguration
	m      *metrics.Metrics
	keys   *thorclient.Keys
}

var _ = Suite(&CoverageBackfillSuite{})

func (s *CoverageBackfillSuite) SetUpSuite(c *C) {
	ttypes.SetupConfigForTest()
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	kb := cKeys.NewInMemory(cdc)
	_, _, err := kb.NewMnemonic(bob, cKeys.English, cmd.THORChainHDPath, password, hd.Secp256k1)
	c.Assert(err, IsNil)
	s.keys = thorclient.NewKeysWithKeybase(kb, bob, password)
}

func (s *CoverageBackfillSuite) SetUpTest(c *C) {
	s.m = GetMetricForTest(c, common.BTCChain)
	s.cfg = config.BifrostChainConfiguration{
		ChainID:     "BTC",
		UserName:    bob,
		Password:    password,
		DisableTLS:  true,
		HTTPostMode: true,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			// Bound mock RPC calls without depending on short CI scheduling windows.
			HTTPRequestTimeout:           30 * time.Second,
			StartBlockHeight:             1,
			MaxReorgRescanBlocks:         1,
			GasCacheBlocks:               3,
			GasPriceResolution:           10,
			ObservationFlexibilityBlocks: 5,
		},
	}
	s.cfg.UTXO.TransactionBatchSize = 500
	s.cfg.UTXO.MaxMempoolBatches = 10
	s.cfg.UTXO.EstimatedAverageTxSize = 1000
	s.cfg.UTXO.MaxUTXOsToSpend = 15
	s.cfg.UTXO.DefaultSatsPerVByte = 25
	s.cfg.UTXO.MaxSatsPerVByte = 1000
	s.cfg.UTXO.MinSatsPerVByte = 1
	s.cfg.UTXO.DefaultMinRelayFeeSats = 1000
	s.cfg.UTXO.BlockCacheCount = 100

	ns := strconv.Itoa(time.Now().Nanosecond())
	thordir := filepath.Join(os.TempDir(), ns, ".thorcli")
	cfg := config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       "localhost",
		SignerName:      bob,
		SignerPasswd:    password,
		ChainHomeFolder: thordir,
	}

	handleRPC := func(body []byte, rw http.ResponseWriter) {
		r := struct {
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
		}{}

		err := json.Unmarshal(body, &r)
		c.Assert(err, IsNil)

		rw.Header().Set("Content-Type", "application/json")
		key := r.Method
		if r.Method == "getrawtransaction" {
			key = fmt.Sprintf("%s-%s", r.Method, r.Params[0])
		}
		if btcChainRPCs[key] == nil {
			key = r.Method
		}

		err = json.NewEncoder(rw).Encode(btcChainRPCs[key])
		c.Assert(err, IsNil)
	}

	handleBatchRPC := func(body []byte, rw http.ResponseWriter) {
		r := []struct {
			Method string        `json:"method"`
			Params []interface{} `json:"params"`
			ID     int           `json:"id"`
		}{}
		err := json.Unmarshal(body, &r)
		c.Assert(err, IsNil)
		rw.Header().Set("Content-Type", "application/json")
		result := make([]map[string]interface{}, len(r))
		for i, v := range r {
			key := v.Method
			if v.Method == "getrawtransaction" {
				key = fmt.Sprintf("%s-%s", v.Method, v.Params[0])
			}
			if btcChainRPCs[key] == nil {
				key = v.Method
			}
			result[i] = btcChainRPCs[key]
			result[i]["id"] = v.ID
		}
		err = json.NewEncoder(rw).Encode(result)
		c.Assert(err, IsNil)
	}

	s.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch {
		case req.RequestURI == "/":
			body, _ := io.ReadAll(req.Body)
			if body[0] == '[' {
				handleBatchRPC(body, rw)
			} else {
				handleRPC(body, rw)
			}
		case strings.HasPrefix(req.RequestURI, "/thorchain/node/"):
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/nodeaccount/template.json")
		case req.RequestURI == "/thorchain/lastblock":
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/lastblock/btc.json")
		case strings.HasPrefix(req.RequestURI, "/auth/accounts/"):
			_, err := rw.Write([]byte(`{ "jsonrpc": "2.0", "id": "", "result": { "height": "0", "result": { "value": { "account_number": "0", "sequence": "0" } } } }`))
			c.Assert(err, IsNil)
		case req.RequestURI == "/txs":
			_, err := rw.Write([]byte(`{"height": "1", "txhash": "AAAA000000000000000000000000000000000000000000000000000000000000", "logs": [{"success": "true", "log": ""}]}`))
			c.Assert(err, IsNil)
		case strings.HasPrefix(req.RequestURI, thorclient.AsgardVault):
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/vaults/asgard.json")
		case req.RequestURI == "/thorchain/mimir/key/MaxUTXOsToSpend":
			_, err := rw.Write([]byte(`-1`))
			c.Assert(err, IsNil)
		case req.RequestURI == "/thorchain/vaults/pubkeys":
			if common.CurrentChainNetwork == common.MainNet {
				httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/vaults/pubKeys-Mainnet.json")
			} else {
				httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/vaults/pubKeys.json")
			}
		case strings.HasPrefix(req.RequestURI, "/thorchain/mimir/key/"):
			_, err := rw.Write([]byte(`-1`))
			c.Assert(err, IsNil)
		}
	}))

	var err error
	cfg.ChainHost = s.server.Listener.Addr().String()
	s.bridge, err = thorclient.NewThorchainBridge(cfg, s.m, s.keys)
	c.Assert(err, IsNil)
	s.cfg.RPCHost = s.server.Listener.Addr().String()
	s.client, err = NewClient(s.keys, s.cfg, nil, s.bridge, s.m)
	// Check initialization before accessing client fields so a wallet RPC error
	// is reported instead of being masked by a nil-pointer panic.
	c.Assert(err, IsNil)
	c.Assert(s.client, NotNil)
	s.client.disableVinZeroBatch = true
	netFeeQueue := make(chan common.NetworkFee, 100)
	s.client.globalNetworkFeeQueue = netFeeQueue
	s.client.globalErrataQueue = make(chan stypes.ErrataBlock, 10)
	c.Assert(err, IsNil)
	c.Assert(s.client, NotNil)
}

func (s *CoverageBackfillSuite) TearDownTest(_ *C) {
	s.server.Close()
}

////////////////////////////////////////////////////////////////////////////////////////
// helpers.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestBech32AccountPubKey(c *C) {
	// Generate a key and convert it
	privKey, err := btcec.NewPrivateKey(btcec.S256())
	c.Assert(err, IsNil)
	pk, err := bech32AccountPubKey(privKey)
	c.Assert(err, IsNil)
	c.Assert(pk.IsEmpty(), Equals, false)
}

func (s *CoverageBackfillSuite) TestSumVoutSats(c *C) {
	// Test with valid vouts
	tx := &btcjson.TxRawResult{
		Vout: []btcjson.Vout{
			{Value: 0.5},
			{Value: 1.0},
			{Value: 0.1},
		},
	}
	sum, err := sumVoutSats(tx)
	c.Assert(err, IsNil)
	c.Assert(sum, Equals, uint64(160000000)) // 1.6 BTC in sats

	// Test with no vouts
	tx = &btcjson.TxRawResult{Vout: nil}
	sum, err = sumVoutSats(tx)
	c.Assert(err, IsNil)
	c.Assert(sum, Equals, uint64(0))
}

////////////////////////////////////////////////////////////////////////////////////////
// bitcoin.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestGetChainCfgBTC(c *C) {
	cfg := s.client.getChainCfgBTC()
	c.Assert(cfg, NotNil)
	switch common.CurrentChainNetwork {
	case common.MockNet:
		c.Assert(cfg.Name, Equals, "regtest")
	case common.TestNet:
		c.Assert(cfg.Name, Equals, "testnet3")
	default:
		c.Assert(cfg.Name, Equals, "mainnet")
	}
}

func (s *CoverageBackfillSuite) TestGetAddressesFromScriptPubKeyBTC(c *C) {
	// Test with addresses already present
	spk := btcjson.ScriptPubKeyResult{
		Addresses: []string{"tb1qfoo", "tb1qbar"},
	}
	addresses := s.client.getAddressesFromScriptPubKeyBTC(spk)
	c.Assert(len(addresses), Equals, 2)
	c.Assert(addresses[0], Equals, "tb1qfoo")

	// Test with empty addresses but hex present
	// A P2PKH scriptPubKey: OP_DUP OP_HASH160 <hash> OP_EQUALVERIFY OP_CHECKSIG
	spk = btcjson.ScriptPubKeyResult{
		Hex: "76a914000000000000000000000000000000000000000088ac",
	}
	addresses = s.client.getAddressesFromScriptPubKeyBTC(spk)
	c.Assert(len(addresses) > 0, Equals, true)

	// Test with empty addresses and empty hex
	spk = btcjson.ScriptPubKeyResult{}
	addresses = s.client.getAddressesFromScriptPubKeyBTC(spk)
	c.Assert(addresses, IsNil)

	// Test with invalid hex
	spk = btcjson.ScriptPubKeyResult{Hex: "zzzz"}
	addresses = s.client.getAddressesFromScriptPubKeyBTC(spk)
	c.Assert(addresses, IsNil)
}

////////////////////////////////////////////////////////////////////////////////////////
// zcash.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestGetChainCfgZEC(c *C) {
	// Create a ZEC client config
	zecClient := &Client{
		cfg: config.BifrostChainConfiguration{ChainID: common.ZECChain},
	}
	cfg := zecClient.getChainCfgZEC()
	c.Assert(cfg, NotNil)
	switch common.CurrentChainNetwork {
	case common.MockNet:
		c.Assert(cfg.Name, Equals, "testnet3")
	default:
		c.Assert(cfg.Name, Equals, "mainnet")
	}
}

////////////////////////////////////////////////////////////////////////////////////////
// client.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestGetConfig(c *C) {
	cfg := s.client.GetConfig()
	c.Assert(cfg.ChainID, Equals, common.BTCChain)
}

func (s *CoverageBackfillSuite) TestGetAccountByAddress(c *C) {
	acct, err := s.client.GetAccountByAddress("anything", nil)
	c.Assert(err, IsNil)
	c.Assert(acct, DeepEquals, common.Account{})
}

func (s *CoverageBackfillSuite) TestGetNetworkFee(c *C) {
	s.client.lastFeeRate.Store(42)
	s.client.cfg.UTXO.EstimatedAverageTxSize = 1000
	txSize, feeRate := s.client.GetNetworkFee()
	c.Assert(txSize, Equals, uint64(1000))
	c.Assert(feeRate, Equals, uint64(42))
}

func (s *CoverageBackfillSuite) TestGetBlockScannerHeight(c *C) {
	h, err := s.client.GetBlockScannerHeight()
	c.Assert(err, IsNil)
	c.Assert(h >= 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestGetAddress(c *C) {
	// Valid pubkey
	addr := s.client.GetAddress(s.client.nodePubKey)
	c.Assert(addr, Not(Equals), "")

	// Empty pubkey
	addr = s.client.GetAddress(common.PubKey(""))
	c.Assert(addr, Equals, "")
}

func (s *CoverageBackfillSuite) TestGetLatestTxForVault(c *C) {
	// GetLatestTxForVault may return "not found" for a vault that hasn't been cached
	lastObserved, lastBroadcast, err := s.client.GetLatestTxForVault("somevault")
	// The function may return an error or empty strings - both are valid
	if err == nil {
		c.Assert(lastObserved, Equals, "")
		c.Assert(lastBroadcast, Equals, "")
	}
}

func (s *CoverageBackfillSuite) TestConfirmationCountReady(c *C) {
	// No txs
	txIn := stypes.TxIn{TxArray: nil}
	c.Assert(s.client.ConfirmationCountReady(txIn), Equals, true)

	// Mempool
	txIn = stypes.TxIn{
		TxArray: []*stypes.TxInItem{{BlockHeight: 10}},
		MemPool: true,
	}
	c.Assert(s.client.ConfirmationCountReady(txIn), Equals, true)

	// Normal tx - check against block height
	s.client.currentBlockHeight.Store(110)
	txIn = stypes.TxIn{
		TxArray:              []*stypes.TxInItem{{BlockHeight: 100}},
		ConfirmationRequired: 5,
	}
	c.Assert(s.client.ConfirmationCountReady(txIn), Equals, true)

	// Not ready yet
	txIn.ConfirmationRequired = 15
	c.Assert(s.client.ConfirmationCountReady(txIn), Equals, false)
}

func (s *CoverageBackfillSuite) TestGetConfirmationCountEmpty(c *C) {
	txIn := stypes.TxIn{TxArray: nil}
	c.Assert(s.client.GetConfirmationCount(txIn), Equals, int64(0))

	txIn = stypes.TxIn{
		TxArray: []*stypes.TxInItem{{BlockHeight: 10}},
		MemPool: true,
	}
	c.Assert(s.client.GetConfirmationCount(txIn), Equals, int64(0))
}

func (s *CoverageBackfillSuite) TestGetAccount(c *C) {
	// Empty pubkey
	_, err := s.client.GetAccount(common.PubKey(""), nil)
	c.Assert(err, NotNil)

	// Valid pubkey
	acct, err := s.client.GetAccount(s.client.nodePubKey, nil)
	c.Assert(err, IsNil)
	c.Assert(acct.Coins, NotNil)
}

////////////////////////////////////////////////////////////////////////////////////////
// client_internal.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestStripBCHAddress(c *C) {
	c.Assert(s.client.stripBCHAddress("bitcoincash:qp3w"), Equals, "qp3w")
	c.Assert(s.client.stripBCHAddress("qp3w"), Equals, "qp3w")
}

func (s *CoverageBackfillSuite) TestDecodeHexString(c *C) {
	// Valid ASCII hex
	decoded, err := s.client.decodeHexString("48656c6c6f")
	c.Assert(err, IsNil)
	c.Assert(decoded, Equals, "Hello")

	// Invalid hex
	_, err = s.client.decodeHexString("zzzz")
	c.Assert(err, NotNil)

	// Non-printable characters
	_, err = s.client.decodeHexString("0001") // 0x00 is < 0x20
	c.Assert(err, NotNil)

	// High byte
	_, err = s.client.decodeHexString("ff")
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestCanDeleteBlock(c *C) {
	// nil block meta
	c.Assert(s.client.canDeleteBlock(nil), Equals, true)

	// Block meta with no self transactions
	bm := sutxo.NewBlockMeta("prev", 100, "hash")
	c.Assert(s.client.canDeleteBlock(bm), Equals, true)

	// Block meta with self transaction in mempool
	bm.AddSelfTransaction("sometxid")
	result := s.client.canDeleteBlock(bm)
	// will call GetMempoolEntry which may fail, so should return true (can delete)
	c.Assert(result, Equals, true)
}

func (s *CoverageBackfillSuite) TestIsRBFEnabled(c *C) {
	// RBF enabled (sequence < 0xffffffff - 1)
	tx := &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Sequence: 0},
		},
	}
	c.Assert(s.client.isRBFEnabled(tx), Equals, true)

	// RBF disabled
	tx = &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Sequence: 0xffffffff},
		},
	}
	c.Assert(s.client.isRBFEnabled(tx), Equals, false)

	// Edge case: exactly at threshold
	tx = &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Sequence: 0xfffffffe},
		},
	}
	c.Assert(s.client.isRBFEnabled(tx), Equals, false)
}

func (s *CoverageBackfillSuite) TestGetAddressesFromScriptPubKey(c *C) {
	// BTC chain uses special path
	spk := btcjson.ScriptPubKeyResult{
		Addresses: []string{"tb1qfoo"},
	}
	addrs := s.client.getAddressesFromScriptPubKey(spk)
	c.Assert(addrs, DeepEquals, []string{"tb1qfoo"})

	// Non-BTC chain (e.g., DOGE) uses the direct Addresses field
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.DOGEChain
	addrs = s.client.getAddressesFromScriptPubKey(spk)
	c.Assert(addrs, DeepEquals, []string{"tb1qfoo"})
	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestIsAsgardAddress(c *C) {
	// Should not be asgard (arbitrary address)
	result := s.client.isAsgardAddress("some_random_address")
	c.Assert(result, Equals, false)
}

func (s *CoverageBackfillSuite) TestGetAsgardAddress(c *C) {
	addrs, err := s.client.getAsgardAddress()
	c.Assert(err, IsNil)
	// The fixture uses tthorpub1 (testnet/mocknet) keys, which can only derive
	// BTC addresses on mocknet. On mainnet builds, addresses will be empty.
	if common.CurrentChainNetwork == common.MockNet {
		c.Assert(addrs, NotNil)
	}

	// Test caching - call again within ThorchainBlockTime
	addrs2, err := s.client.getAsgardAddress()
	c.Assert(err, IsNil)
	c.Assert(len(addrs2), Equals, len(addrs))
}

func (s *CoverageBackfillSuite) TestUpdateNetworkInfo(c *C) {
	// BTC pins the min-relay-fee floor to a fixed, daemon-independent value because it
	// is signing-consensus-relevant (Core <=29.0 reports 1000 sat, 29.1+/30.x report
	// 100 — a daemon-derived floor splits the signing party with nothing in the
	// minority node's log).

	// 1) NewClient seeds the BTC floor at construction, so it is the fixed value before
	//    any updateNetworkInfo tick (never 0, even if the daemon RPC is unavailable).
	c.Assert(s.client.minRelayFeeSats.Load(), Equals, btcFixedMinRelayFeeSats)

	// 2) updateNetworkInfo re-pins BTC to the fixed value independent of the daemon.
	//    Point the mock at relayfee 1e-6 — the 100-sat floor a Core 29.1+/30.x node
	//    reports (the fixture default is 1e-5 == 1000, which would pass even without
	//    the pin). A pass here with a sentinel seed therefore proves the pin, not the
	//    daemon value, sets the floor — and this assertion fails if the pin is removed.
	ni, ok := btcChainRPCs["getnetworkinfo"]["result"].(map[string]interface{})
	c.Assert(ok, Equals, true)
	origRelay := ni["relayfee"]
	ni["relayfee"] = 1.0e-6
	defer func() { ni["relayfee"] = origRelay }()
	s.client.minRelayFeeSats.Store(424242)
	s.client.updateNetworkInfo()
	c.Assert(s.client.minRelayFeeSats.Load(), Equals, btcFixedMinRelayFeeSats)
}

func (s *CoverageBackfillSuite) TestSendNetworkFee(c *C) {
	s.client.lastFeeRate.Store(0)
	s.client.minRelayFeeSats.Store(0)
	s.client.feeRateCache = nil
	err := s.client.sendNetworkFee(1696761)
	c.Assert(err, IsNil)

	// The fee was sent to the queue - verify lastFeeRate was set
	c.Assert(s.client.lastFeeRate.Load() > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeSameFee(c *C) {
	// When fee hasn't changed, should not send
	s.client.lastFeeRate.Store(0)
	s.client.feeRateCache = nil
	err := s.client.sendNetworkFee(1696761)
	c.Assert(err, IsNil)
	savedFeeRate := s.client.lastFeeRate.Load()

	// Call again - should skip since fee is the same
	err = s.client.sendNetworkFee(1696761)
	c.Assert(err, IsNil)
	// lastFeeRate should be unchanged
	c.Assert(s.client.lastFeeRate.Load(), Equals, savedFeeRate)
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeMinRelayFee(c *C) {
	// Set high min relay fee to trigger the fee floor
	s.client.minRelayFeeSats.Store(999999999)
	s.client.lastFeeRate.Store(0)
	s.client.feeRateCache = nil
	err := s.client.sendNetworkFee(1696761)
	c.Assert(err, IsNil)
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeGasCache(c *C) {
	s.client.lastFeeRate.Store(0)
	s.client.feeRateCache = []uint64{100, 200}
	s.client.cfg.BlockScanner.GasCacheBlocks = 3
	err := s.client.sendNetworkFee(1696761)
	c.Assert(err, IsNil)
	// Cache should include old values plus new
	c.Assert(len(s.client.feeRateCache) > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeFromBlock(c *C) {
	// Create a block with coinbase and non-coinbase txs
	block := &btcjson.GetBlockVerboseTxResult{
		Height: 100,
		Tx: []btcjson.TxRawResult{
			{
				Vin:   []btcjson.Vin{{Coinbase: "04ffff001d0104"}},
				Vout:  []btcjson.Vout{{Value: 50.0}},
				Vsize: 200,
			},
			{
				Vin:   []btcjson.Vin{{Txid: "abc123", Vout: 0}},
				Vout:  []btcjson.Vout{{Value: 0.5}},
				Vsize: 250,
			},
		},
	}

	// Save for DOGE chain which uses sendNetworkFeeFromBlock
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.DOGEChain
	s.client.lastFeeRate.Store(0)

	err := s.client.sendNetworkFeeFromBlock(block)
	c.Assert(err, IsNil)

	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeFromBlockNoNonCoinbase(c *C) {
	// Block with only coinbase - should skip
	block := &btcjson.GetBlockVerboseTxResult{
		Height: 100,
		Tx: []btcjson.TxRawResult{
			{
				Vin:  []btcjson.Vin{{Coinbase: "04ffff001d0104"}},
				Vout: []btcjson.Vout{{Value: 50.0}},
			},
		},
	}
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.DOGEChain
	err := s.client.sendNetworkFeeFromBlock(block)
	c.Assert(err, IsNil)
	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeFromBlockSmallDelta(c *C) {
	// When delta is small, should skip
	block := &btcjson.GetBlockVerboseTxResult{
		Height: 100,
		Tx: []btcjson.TxRawResult{
			{
				Vin:  []btcjson.Vin{{Coinbase: "04ffff001d0104"}},
				Vout: []btcjson.Vout{{Value: 50.0}},
			},
			{
				Vin:   []btcjson.Vin{{Txid: "abc123"}},
				Vout:  []btcjson.Vout{{Value: 0.5}},
				Vsize: 250,
			},
		},
	}

	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.DOGEChain
	s.client.lastFeeRate.Store(0)

	// First call sets the fee
	err := s.client.sendNetworkFeeFromBlock(block)
	c.Assert(err, IsNil)
	savedRate := s.client.lastFeeRate.Load()

	// Second call with same block should skip because delta <= resolution
	err = s.client.sendNetworkFeeFromBlock(block)
	c.Assert(err, IsNil)
	c.Assert(s.client.lastFeeRate.Load(), Equals, savedRate)

	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestConfirmTx(c *C) {
	// GetRawTransaction calls with verbose=false expecting a hex string result,
	// but the mock returns a JSON object, so the unmarshal fails and confirmTx returns false.
	// This exercises the error path in confirmTx.
	result := s.client.confirmTx("sometxid")
	c.Assert(result, Equals, false)
}

func (s *CoverageBackfillSuite) TestIsSelfTransaction(c *C) {
	// Without any block metas, should return false
	c.Assert(s.client.isSelfTransaction("sometxid"), Equals, false)
}

func (s *CoverageBackfillSuite) TestTryAddToMemPoolCache(c *C) {
	added := s.client.tryAddToMemPoolCache("txhash123")
	c.Assert(added, Equals, true)

	// Adding same hash again should return false
	added = s.client.tryAddToMemPoolCache("txhash123")
	c.Assert(added, Equals, false)
}

func (s *CoverageBackfillSuite) TestRemoveFromMemPoolCache(c *C) {
	s.client.tryAddToMemPoolCache("txhash456")
	s.client.removeFromMemPoolCache("txhash456")
	// Should be able to add again
	added := s.client.tryAddToMemPoolCache("txhash456")
	c.Assert(added, Equals, true)
}

////////////////////////////////////////////////////////////////////////////////////////
// signer_internal.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestIsSegwitChain(c *C) {
	// BTC is segwit
	s.client.cfg.ChainID = common.BTCChain
	c.Assert(s.client.isSegwitChain(), Equals, true)

	// LTC is segwit
	s.client.cfg.ChainID = common.LTCChain
	c.Assert(s.client.isSegwitChain(), Equals, true)

	// DOGE is not
	s.client.cfg.ChainID = common.DOGEChain
	c.Assert(s.client.isSegwitChain(), Equals, false)

	// BCH is not
	s.client.cfg.ChainID = common.BCHChain
	c.Assert(s.client.isSegwitChain(), Equals, false)

	// ZEC is not
	s.client.cfg.ChainID = common.ZECChain
	c.Assert(s.client.isSegwitChain(), Equals, false)

	// Restore
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetPaymentAmount(c *C) {
	// With MaxGas
	tx := stypes.TxOutItem{
		Chain: common.BTCChain,
		Coins: common.Coins{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(100000)),
		},
		MaxGas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(5000)),
		},
	}
	amt := s.client.getPaymentAmount(tx)
	c.Assert(int64(amt), Equals, int64(105000))

	// Without MaxGas
	tx.MaxGas = nil
	amt = s.client.getPaymentAmount(tx)
	c.Assert(int64(amt), Equals, int64(100000))

	// ZEC chain ignores MaxGas
	s.client.cfg.ChainID = common.ZECChain
	tx.MaxGas = common.Gas{
		common.NewCoin(common.ZECAsset, cosmos.NewUint(5000)),
	}
	tx.Coins = common.Coins{
		common.NewCoin(common.ZECAsset, cosmos.NewUint(100000)),
	}
	amt = s.client.getPaymentAmount(tx)
	c.Assert(int64(amt), Equals, int64(100000)) // ZEC doesn't add gas
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetMaximumUtxosToSpend(c *C) {
	utxos := s.client.getMaximumUtxosToSpend()
	c.Assert(utxos > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestGetGasCoin(c *C) {
	tx := stypes.TxOutItem{
		GasRate: 10,
	}
	gas := s.client.getGasCoin(tx, 250)
	c.Assert(gas.Amount.Uint64(), Equals, uint64(2500))

	// Zero gas rate - should try to get from storage
	tx.GasRate = 0
	gas = s.client.getGasCoin(tx, 250)
	// With default fallback
	c.Assert(gas.Asset, Equals, common.BTCAsset)
}

func (s *CoverageBackfillSuite) TestGetGasCoinWithDefaultSatsPerVByte(c *C) {
	tx := stypes.TxOutItem{
		GasRate: 0,
	}
	s.client.cfg.UTXO.DefaultSatsPerVByte = 50

	// Store a zero fee so GetTransactionFee doesn't error (which causes early return).
	// With fee=0.0 the inner condition is false, gasRate stays 0, and falls through
	// to the DefaultSatsPerVByte fallback.
	err := s.client.temporalStorage.UpsertTransactionFee(0.0, 250)
	c.Assert(err, IsNil)

	gas := s.client.getGasCoin(tx, 100)
	c.Assert(gas.Asset, Equals, common.BTCAsset)
	// 50 sats/vbyte * 100 vbytes = 5000
	c.Assert(gas.Amount.Uint64(), Equals, uint64(5000))
}

func (s *CoverageBackfillSuite) TestGetGasCoinZEC(c *C) {
	// Create a wire tx with inputs
	msgTx := wire.NewMsgTx(wire.TxVersion)
	msgTx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), nil, nil))
	msgTx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), nil, nil))
	msgTx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), nil, nil))

	memoScripts, err := zecMemoScripts("swap:BTC.BTC:bc1qfoo")
	c.Assert(err, IsNil)
	gas := s.client.getGasCoinZEC(msgTx, memoScripts)
	c.Assert(gas.Asset, Equals, common.ZECAsset)
	c.Assert(gas.Amount.Uint64() > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestEstimateTxSize(c *C) {
	txes := []btcjson.ListUnspentResult{
		{TxID: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513", Vout: 0},
		{TxID: "54ef2f4679fb90af42e8d963a5d85645d0fd86e5fe8ea4e69dbf2d444cb26528", Vout: 0},
	}

	memoData := []byte("SWAP:ETH.ETH:0xfoo")
	memoScript, err := btctxscript.NullDataScript(memoData)
	c.Assert(err, IsNil)

	// BTC (segwit)
	s.client.cfg.ChainID = common.BTCChain
	size := s.client.estimateTxSize(txes, [][]byte{memoScript}, make([]byte, 25), make([]byte, 25))
	c.Assert(size > 0, Equals, true)

	// DOGE (non-segwit)
	s.client.cfg.ChainID = common.DOGEChain
	sizeNonSegwit := s.client.estimateTxSize(txes, [][]byte{memoScript}, make([]byte, 25), make([]byte, 25))
	c.Assert(sizeNonSegwit > 0, Equals, true)

	// Restore
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestMemoToScripts(c *C) {
	// Empty memo
	scripts, err := MemoToScripts("", 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(scripts, IsNil)

	// Short memo (< 80 bytes)
	scripts, err = MemoToScripts("SWAP:ETH.ETH:0xfoo", 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 1) // just OP_RETURN

	// Exactly 80 bytes
	memo80 := strings.Repeat("A", 80)
	scripts, err = MemoToScripts(memo80, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 1) // fits in single OP_RETURN

	// Over 80 bytes - needs continuation
	memo100 := strings.Repeat("A", 100)
	scripts, err = MemoToScripts(memo100, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts) > 1, Equals, true)

	// Way over 80 bytes
	memo200 := strings.Repeat("B", 200)
	scripts, err = MemoToScripts(memo200, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts) > 2, Equals, true)

	// Memo too long (> MaxMemoSize)
	memoTooLong := strings.Repeat("X", 1000)
	_, err = MemoToScripts(memoTooLong, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestZECMemoContinuationUsesTransparentP2PKH(c *C) {
	memo := strings.Repeat("Z", 100)
	scripts, err := MemoToScripts(memo, btctxscript.MaxDataCarrierSize, btctxscript.NullDataScript, zcash.PayToPubKeyHashScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 3)

	asm, err := btctxscript.DisasmString(scripts[1])
	c.Assert(err, IsNil)
	c.Assert(strings.HasPrefix(asm, "OP_DUP OP_HASH160 "), Equals, true)
	c.Assert(strings.HasSuffix(asm, " OP_EQUALVERIFY OP_CHECKSIG"), Equals, true)
}

func (s *CoverageBackfillSuite) TestGetSourceScript(c *C) {
	tx := stypes.TxOutItem{
		VaultPubKey: s.client.nodePubKey,
		Chain:       common.BTCChain,
	}
	script, err := s.client.getSourceScript(tx)
	c.Assert(err, IsNil)
	c.Assert(len(script) > 0, Equals, true)
}

////////////////////////////////////////////////////////////////////////////////////////
// signer.go tests
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestGetVaultLock(c *C) {
	lock1 := s.client.GetVaultLock("vault1")
	c.Assert(lock1, NotNil)

	// Same vault should return same lock
	lock2 := s.client.GetVaultLock("vault1")
	c.Assert(lock1, Equals, lock2)

	// Different vault should return different lock
	lock3 := s.client.GetVaultLock("vault2")
	c.Assert(lock3, NotNil)
	c.Assert(lock1 == lock3, Equals, false)
}

func (s *CoverageBackfillSuite) TestSignTxWrongChain(c *C) {
	tx := stypes.TxOutItem{
		Chain: common.ETHChain,
	}
	_, _, _, err := s.client.SignTx(tx, 1)
	c.Assert(err, NotNil)
	c.Assert(err.Error(), Equals, "wrong chain")
}

func (s *CoverageBackfillSuite) TestSignTxEmptyCoins(c *C) {
	tx := stypes.TxOutItem{
		Chain: common.BTCChain,
		Coins: common.Coins{},
	}
	raw, checkpoint, txIn, err := s.client.SignTx(tx, 1)
	c.Assert(err, IsNil)
	c.Assert(raw, IsNil)
	c.Assert(checkpoint, IsNil)
	c.Assert(txIn, IsNil)
}

func (s *CoverageBackfillSuite) TestBroadcastTxEmptyPayloadZEC(c *C) {
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.ZECChain
	_, err := s.client.BroadcastTx(stypes.TxOutItem{Chain: common.ZECChain}, nil)
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "payload is empty"), Equals, true)
	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestIsValidUTXO(c *C) {
	// Invalid hex
	c.Assert(s.client.isValidUTXO("zzzz"), Equals, false)

	// Valid P2PKH script
	valid := s.client.isValidUTXO("76a914000000000000000000000000000000000000000088ac")
	c.Assert(valid, Equals, true)
}

func (s *CoverageBackfillSuite) TestIsValidUTXOChains(c *C) {
	p2pkh := "76a914000000000000000000000000000000000000000088ac"

	// Test for DOGE chain
	s.client.cfg.ChainID = common.DOGEChain
	c.Assert(s.client.isValidUTXO(p2pkh), Equals, true)

	// Test for BCH chain
	s.client.cfg.ChainID = common.BCHChain
	c.Assert(s.client.isValidUTXO(p2pkh), Equals, true)

	// Test for LTC chain
	s.client.cfg.ChainID = common.LTCChain
	c.Assert(s.client.isValidUTXO(p2pkh), Equals, true)

	// Test for ZEC chain (uses BTC path)
	s.client.cfg.ChainID = common.ZECChain
	c.Assert(s.client.isValidUTXO(p2pkh), Equals, true)

	// Restore
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestIgnoreTxMoreCases(c *C) {
	// No vin
	tx := &btcjson.TxRawResult{
		Vin:  nil,
		Vout: []btcjson.Vout{{Value: 1}},
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// No vout
	tx = &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: "abc"}},
		Vout: nil,
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// Too many vouts
	vouts := make([]btcjson.Vout, 13)
	for i := range vouts {
		vouts[i].Value = 0.01
	}
	tx = &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: "abc"}},
		Vout: vouts,
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// Coinbase tx (empty vin[0].Txid)
	tx = &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: ""}},
		Vout: []btcjson.Vout{{Value: 1}},
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// LockTime > height
	tx = &btcjson.TxRawResult{
		Vin:      []btcjson.Vin{{Txid: "abc"}},
		Vout:     []btcjson.Vout{{Value: 1}},
		LockTime: 200,
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// No value outputs
	tx = &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: "abc"}},
		Vout: []btcjson.Vout{{Value: 0}},
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// Too many outputs with value
	vouts11 := make([]btcjson.Vout, 11)
	for i := range vouts11 {
		vouts11[i].Value = 0.01
	}
	tx = &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: "abc"}},
		Vout: vouts11,
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, true)

	// Valid tx should NOT be ignored
	tx = &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: "abc"}},
		Vout: []btcjson.Vout{{Value: 0.01}, {Value: 0}},
	}
	c.Assert(s.client.ignoreTx(tx, 100), Equals, false)
}

func (s *CoverageBackfillSuite) TestGetMemoExtendedCases(c *C) {
	// Empty tx
	tx := &btcjson.TxRawResult{
		Vout: nil,
	}
	memo, err := s.client.getMemo(tx)
	c.Assert(err, IsNil)
	c.Assert(memo, Equals, "")

	// ZEC shielded tx (no vin/vout)
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.ZECChain
	tx = &btcjson.TxRawResult{
		Txid: "test",
		Vin:  nil,
		Vout: nil,
	}
	memo, err = s.client.getMemo(tx)
	c.Assert(err, IsNil)
	c.Assert(memo, Equals, "")
	s.client.cfg.ChainID = oldChain

	// OP_RETURN with "0" data (should be skipped)
	tx = &btcjson.TxRawResult{
		Vout: []btcjson.Vout{
			{
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Asm:  "OP_RETURN 0",
					Hex:  "6a0100",
					Type: "nulldata",
				},
			},
		},
	}
	memo, err = s.client.getMemo(tx)
	c.Assert(err, IsNil)
	c.Assert(memo, Equals, "")

	// OP_RETURN with invalid hex
	tx = &btcjson.TxRawResult{
		Vout: []btcjson.Vout{
			{
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Asm:  "OP_RETURN zzzz",
					Hex:  "6a04deadbeef",
					Type: "nulldata",
				},
			},
		},
	}
	_, err = s.client.getMemo(tx)
	c.Assert(err, IsNil)
}

func (s *CoverageBackfillSuite) TestGetMemoChains(c *C) {
	// The hex "6a1574686f72636861696e3a636f6e736f6c6964617465" is an OP_RETURN script
	// DisasmString works differently per chain library, so we test with the raw hex
	// and rely on each chain's DisasmString implementation

	// Each chain tests getMemo's chain switch
	for _, chain := range []common.Chain{common.DOGEChain, common.BCHChain, common.LTCChain, common.ZECChain} {
		s.client.cfg.ChainID = chain
		tx := &btcjson.TxRawResult{
			Vin: []btcjson.Vin{{Txid: "abc"}}, // needed for ZEC check
			Vout: []btcjson.Vout{
				{
					ScriptPubKey: btcjson.ScriptPubKeyResult{
						Hex:  "6a1574686f72636861696e3a636f6e736f6c6964617465",
						Type: "nulldata",
					},
				},
			},
		}
		memo, err := s.client.getMemo(tx)
		c.Assert(err, IsNil, Commentf("chain: %s", chain))
		// Each chain's DisasmString may parse the hex differently, but all should work
		// The important thing is the chain switch is exercised without errors
		_ = memo
	}
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetOutput(c *C) {
	// No matching output
	tx := &btcjson.TxRawResult{
		Vout: []btcjson.Vout{
			{
				Value: 0,
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Type:      "pubkeyhash",
					Addresses: []string{"addr1"},
				},
			},
		},
	}
	_, err := s.client.getOutput("sender", tx, false)
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestRegisterPublicKey(c *C) {
	// Test RegisterPublicKey
	err := s.client.RegisterPublicKey(s.client.nodePubKey)
	c.Assert(err, IsNil)
}

func (s *CoverageBackfillSuite) TestRegisterPublicKeyInvalidPubKey(c *C) {
	// An invalid pubkey should fail GetAddress
	err := s.client.RegisterPublicKey(common.PubKey("invalid_key"))
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestOnObservedTxIn(c *C) {
	// Valid outbound tx
	txIn := stypes.TxInItem{
		Tx:     "24ed2d26fd5d4e0e8fa86633e40faf1bdfc8d1903b1cd02855286312d48818a2",
		Sender: "tb1qfoo",
		Memo:   "OUT:AAAA000000000000000000000000000000000000000000000000000000000000",
	}
	s.client.OnObservedTxIn(txIn, 100)

	// Invalid tx hash
	txIn = stypes.TxInItem{
		Tx:     "not-a-valid-hash",
		Sender: "tb1qfoo",
	}
	s.client.OnObservedTxIn(txIn, 100)

	// Non-outbound memo
	txIn = stypes.TxInItem{
		Tx:     "24ed2d26fd5d4e0e8fa86633e40faf1bdfc8d1903b1cd02855286312d48818a2",
		Sender: "tb1qfoo",
		Memo:   "SWAP:BTC.BTC:bc1qfoo",
	}
	s.client.OnObservedTxIn(txIn, 101)
}

func (s *CoverageBackfillSuite) TestNewClientUnsupportedChain(c *C) {
	cfg := s.cfg
	cfg.ChainID = common.ETHChain
	_, err := NewClient(s.keys, cfg, nil, s.bridge, s.m)
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "unsupported utxo chain"), Equals, true)
}

func (s *CoverageBackfillSuite) TestGetSenderWithVinZeroTxs(c *C) {
	// Test getSender with vinZeroTxs map
	vinTx := &btcjson.TxRawResult{
		Txid: "abc123",
		Vout: []btcjson.Vout{
			{
				Value: 1.0,
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					// P2PKH script; isValidUTXO accepts single-address/single-sig.
					Hex:       "76a91415fb126815935f6ae83a206d7d82f1065bc63e2588ac",
					Addresses: []string{"sender_addr"},
				},
			},
		},
	}

	vinZeroTxs := map[string]*btcjson.TxRawResult{
		"abc123": vinTx,
	}

	tx := &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Txid: "abc123", Vout: 0},
		},
	}

	sender, err := s.client.getSender(tx, vinZeroTxs)
	c.Assert(err, IsNil)
	c.Assert(sender, Equals, "sender_addr")

	// Missing vin zero tx
	tx2 := &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Txid: "missing123", Vout: 0},
		},
		Vout: []btcjson.Vout{{Value: 0.1}},
	}
	_, err = s.client.getSender(tx2, vinZeroTxs)
	c.Assert(err, NotNil)

	// Empty vin
	tx3 := &btcjson.TxRawResult{Vin: nil}
	_, err = s.client.getSender(tx3, nil)
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestIsFromAsgard(c *C) {
	// Should return false for a non-asgard tx
	result := s.client.isFromAsgard("5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513")
	c.Assert(result, Equals, false)
}

func (s *CoverageBackfillSuite) TestGetTxIn(c *C) {
	// Test with coinbase tx (should be ignored)
	tx := &btcjson.TxRawResult{
		Vin:  []btcjson.Vin{{Txid: ""}},
		Vout: []btcjson.Vout{{Value: 50.0}},
	}
	txIn, err := s.client.getTxIn(tx, 100, false, nil)
	c.Assert(err, IsNil)
	c.Assert(txIn.IsEmpty(), Equals, true)

	// Test with RBF enabled tx in mempool (should be skipped)
	tx = &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Txid: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513", Vout: 0, Sequence: 0},
		},
		Vout: []btcjson.Vout{{Value: 0.01}},
	}
	txIn, err = s.client.getTxIn(tx, 100, true, nil)
	c.Assert(err, IsNil)
	c.Assert(txIn.IsEmpty(), Equals, true)
}

////////////////////////////////////////////////////////////////////////////////////////
// Wire conversion tests (signable_gen.go coverage)
////////////////////////////////////////////////////////////////////////////////////////

func makeTestOutPoint() *wire.OutPoint {
	h, _ := chainhash.NewHashFromStr("5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513")
	return wire.NewOutPoint(h, 0)
}

func (s *CoverageBackfillSuite) TestWireToBTCAndBack(c *C) {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), nil, nil))
	tx.AddTxOut(wire.NewTxOut(100000, []byte{0x76, 0xa9}))

	btcTx := wireToBTC(tx)
	c.Assert(btcTx, NotNil)

	wireBack := btcToWire(btcTx)
	c.Assert(wireBack, NotNil)
	c.Assert(len(wireBack.TxIn), Equals, len(tx.TxIn))
	c.Assert(len(wireBack.TxOut), Equals, len(tx.TxOut))
}

func (s *CoverageBackfillSuite) TestWireToDOGEAndBack(c *C) {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), []byte{0x01}, nil))
	tx.AddTxOut(wire.NewTxOut(100000, []byte{0x76, 0xa9}))

	dogeTx := wireToDOGE(tx)
	c.Assert(dogeTx, NotNil)

	wireBack := dogeToWire(dogeTx)
	c.Assert(wireBack, NotNil)
}

func (s *CoverageBackfillSuite) TestWireToBCHAndBack(c *C) {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), []byte{0x01}, nil))
	tx.AddTxOut(wire.NewTxOut(100000, []byte{0x76, 0xa9}))

	bchTx := wireToBCH(tx)
	c.Assert(bchTx, NotNil)

	wireBack := bchToWire(bchTx)
	c.Assert(wireBack, NotNil)
}

func (s *CoverageBackfillSuite) TestWireToLTCAndBack(c *C) {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), nil, nil))
	tx.AddTxOut(wire.NewTxOut(100000, []byte{0x76, 0xa9}))

	ltcTx := wireToLTC(tx)
	c.Assert(ltcTx, NotNil)

	wireBack := ltcToWire(ltcTx)
	c.Assert(wireBack, NotNil)
}

////////////////////////////////////////////////////////////////////////////////////////
// Additional edge case tests for more coverage
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestProcessReorgNoPrevBlock(c *C) {
	block := &btcjson.GetBlockVerboseTxResult{
		Height:       999999,
		PreviousHash: "0000000000000000000000000000000000000000000000000000000000000000",
	}
	txIns, err := s.client.processReorg(block)
	c.Assert(err, IsNil)
	c.Assert(txIns, IsNil) // no prev block meta => nil
}

func (s *CoverageBackfillSuite) TestExtractTxs(c *C) {
	block := &btcjson.GetBlockVerboseTxResult{
		Height: 100,
		Tx: []btcjson.TxRawResult{
			{
				// Coinbase tx - should be ignored
				Vin:  []btcjson.Vin{{Txid: ""}},
				Vout: []btcjson.Vout{{Value: 50.0}},
			},
		},
	}
	s.client.disableVinZeroBatch = true
	txIn, err := s.client.extractTxs(block)
	c.Assert(err, IsNil)
	c.Assert(len(txIn.TxArray), Equals, 0)
}

func (s *CoverageBackfillSuite) TestFetchMemPool(c *C) {
	s.client.cfg.UTXO.TransactionBatchSize = 2
	s.client.cfg.UTXO.MaxMempoolBatches = 1
	txIn, err := s.client.FetchMemPool(100)
	c.Assert(err, IsNil)
	c.Assert(txIn.Chain, Equals, common.BTCChain)
	c.Assert(txIn.MemPool, Equals, true)
}

func (s *CoverageBackfillSuite) TestVinsUnspent(c *C) {
	tx := stypes.TxOutItem{
		VaultPubKey: s.client.nodePubKey,
		Chain:       common.BTCChain,
	}
	vins := []*wire.TxIn{
		wire.NewTxIn(makeTestOutPoint(), nil, nil),
	}
	unspent, err := s.client.vinsUnspent(tx, vins)
	c.Assert(err, IsNil)
	// Doesn't matter if unspent or not, just that it doesn't error
	_ = unspent
}

// TestClientWithMinimalSetup creates a Client with minimal fields for testing internal methods
func (s *CoverageBackfillSuite) TestGetBlockRequiredConfirmation(c *C) {
	// Create a minimal txIn with a tx that has value
	txIn := stypes.TxIn{
		Chain: common.BTCChain,
		TxArray: []*stypes.TxInItem{
			{
				BlockHeight: 1696761,
				Coins: common.Coins{
					common.NewCoin(common.BTCAsset, cosmos.NewUint(100000)),
				},
			},
		},
	}

	confirm, err := s.client.getBlockRequiredConfirmation(txIn, 1696761)
	c.Assert(err, IsNil)
	c.Assert(confirm >= 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestGetCoinbaseValue(c *C) {
	value, err := s.client.getCoinbaseValue(1696761)
	c.Assert(err, IsNil)
	c.Assert(value > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestGetGas(c *C) {
	tx := &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Txid: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513", Vout: 0},
		},
		Vout: []btcjson.Vout{
			{Value: 0.1},
		},
	}
	gas, err := s.client.getGas(tx, true)
	c.Assert(err, IsNil)
	c.Assert(len(gas) > 0, Equals, true)

	// Test with outbound (should stop summing vout at nulldata)
	tx2 := &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Txid: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513", Vout: 0},
		},
		Vout: []btcjson.Vout{
			{Value: 0.1},
			{
				Value: 0,
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Type: "nulldata",
				},
			},
			{Value: 0.05}, // should not be counted for outbound
		},
	}
	gas2, err := s.client.getGas(tx2, false)
	c.Assert(err, IsNil)
	c.Assert(len(gas2) > 0, Equals, true)
	// For outbound, we stop at nulldata, so vout sum is only 0.1
	// For inbound (gas), vout sum is 0.1
	// Both should be positive gas values
	c.Assert(gas2[0].Amount.GT(cosmos.ZeroUint()), Equals, true)
}

func (s *CoverageBackfillSuite) TestIsBlockScannerHealthy(c *C) {
	// Just ensure it doesn't panic
	_ = s.client.IsBlockScannerHealthy()
}

func (s *CoverageBackfillSuite) TestGetChain(c *C) {
	c.Assert(s.client.GetChain(), Equals, common.BTCChain)
}

func (s *CoverageBackfillSuite) TestRegexpRemoveTrailingZeros(c *C) {
	// Verify the regex is compiled and works
	c.Assert(s.client.regexpRemoveTrailingZeros, NotNil)
	result := s.client.regexpRemoveTrailingZeros.ReplaceAllString("abcdef0000", "")
	c.Assert(result, Equals, "abcdef")
	result = s.client.regexpRemoveTrailingZeros.ReplaceAllString("abcdef00", "")
	c.Assert(result, Equals, "abcdef")
	result = s.client.regexpRemoveTrailingZeros.ReplaceAllString("abcdef", "")
	c.Assert(result, Equals, "abcdef")
}

// HelpersSuite tests helper functions without requiring the full Client setup
type HelpersSuite struct{}

var _ = Suite(&HelpersSuite{})

func (s *HelpersSuite) TestSumVoutSatsEmpty(c *C) {
	tx := &btcjson.TxRawResult{}
	sum, err := sumVoutSats(tx)
	c.Assert(err, IsNil)
	c.Assert(sum, Equals, uint64(0))
}

func (s *HelpersSuite) TestSumVoutSatsSingleVout(c *C) {
	tx := &btcjson.TxRawResult{
		Vout: []btcjson.Vout{
			{Value: 1.0},
		},
	}
	sum, err := sumVoutSats(tx)
	c.Assert(err, IsNil)
	c.Assert(sum, Equals, uint64(100000000))
}

// MemoToScriptsSuite tests the exported MemoToScripts function independently
type MemoToScriptsSuite struct{}

var _ = Suite(&MemoToScriptsSuite{})

func (s *MemoToScriptsSuite) TestMemoToScriptsEdgeCases(c *C) {
	// Test with exactly maxDataCarrierSize - 1 bytes (should not need continuation)
	memo79 := strings.Repeat("A", 79)
	scripts, err := MemoToScripts(memo79, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 1)

	// Test with exactly maxDataCarrierSize + 1 bytes (should need continuation)
	memo81 := strings.Repeat("A", 81)
	scripts, err = MemoToScripts(memo81, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 2) // 1 OP_RETURN + 1 P2WPKH

	// Test P2WPKH boundary: 79 + 20 = 99 bytes (1 OP_RETURN + 1 P2WPKH)
	memo99 := strings.Repeat("A", 99)
	scripts, err = MemoToScripts(memo99, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 2)

	// Test P2WPKH boundary: 79 + 21 = 100 bytes (1 OP_RETURN + 2 P2WPKH)
	memo100 := strings.Repeat("A", 100)
	scripts, err = MemoToScripts(memo100, 80, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
	c.Assert(err, IsNil)
	c.Assert(len(scripts), Equals, 3) // 1 OP_RETURN + 2 P2WPKH
}

// Additional signer_internal coverage using a minimal client
type SignerInternalSuite struct {
	client *Client
}

var _ = Suite(&SignerInternalSuite{})

func (s *SignerInternalSuite) SetUpTest(c *C) {
	ttypes.SetupConfigForTest()

	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	c.Assert(err, IsNil)

	ts, err := sutxo.NewTemporalStorage(db, 100)
	c.Assert(err, IsNil)

	cfg := config.BifrostChainConfiguration{
		ChainID: common.BTCChain,
	}
	cfg.UTXO.MaxUTXOsToSpend = 15
	cfg.UTXO.DefaultSatsPerVByte = 25
	cfg.UTXO.MaxSatsPerVByte = 1000

	s.client = &Client{
		cfg:                       cfg,
		temporalStorage:           ts,
		signerLock:                &sync.Mutex{},
		vaultLocks:                make(map[string]*sync.Mutex),
		wg:                        &sync.WaitGroup{},
		regexpRemoveTrailingZeros: regexp.MustCompile(`(?:00)+$`),
	}
	s.client.currentBlockHeight.Store(100)
}

func (s *SignerInternalSuite) TestGetGasCoinZeroGasRate(c *C) {
	tx := stypes.TxOutItem{GasRate: 0}
	// With no transaction fee in storage and GasRate=0, first path returns
	// NewCoin(asset, 0) because gasRate is 0 at the time of return.
	// Then it tries temporal storage (which returns 0 fee), and then falls back to default.
	gas := s.client.getGasCoin(tx, 100)
	c.Assert(gas.Asset, Equals, common.BTCAsset)
	// The result depends on whether temporal storage has a fee or not
	// The important thing is the function covers all three code paths
}

func (s *SignerInternalSuite) TestGetGasCoinWithStoredFee(c *C) {
	// Store a previous fee
	err := s.client.temporalStorage.UpsertTransactionFee(0.001, 250)
	c.Assert(err, IsNil)

	tx := stypes.TxOutItem{GasRate: 0}
	gas := s.client.getGasCoin(tx, 100)
	c.Assert(gas.Asset, Equals, common.BTCAsset)
	c.Assert(gas.Amount.Uint64() > 0, Equals, true)
}

func (s *SignerInternalSuite) TestIsSelfTransactionWithBlockMeta(c *C) {
	// Save a block meta with self transactions
	bm := sutxo.NewBlockMeta("prev", 50, "hash")
	bm.AddSelfTransaction("selftxid123")
	err := s.client.temporalStorage.SaveBlockMeta(50, bm)
	c.Assert(err, IsNil)

	c.Assert(s.client.isSelfTransaction("selftxid123"), Equals, true)
	c.Assert(s.client.isSelfTransaction("othertxid"), Equals, false)
}

////////////////////////////////////////////////////////////////////////////////////////
// Additional tests for higher coverage
////////////////////////////////////////////////////////////////////////////////////////

func (s *CoverageBackfillSuite) TestFetchTxs(c *C) {
	txIn, err := s.client.FetchTxs(1696761, 1696770)
	c.Assert(err, IsNil)
	c.Assert(txIn.Chain, Equals, common.BTCChain)
}

func (s *CoverageBackfillSuite) TestGetBlock(c *C) {
	block, err := s.client.getBlock(1696761)
	c.Assert(err, IsNil)
	c.Assert(block, NotNil)
	c.Assert(block.Height > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestGetAccountFull(c *C) {
	acct, err := s.client.GetAccount(s.client.nodePubKey, nil)
	c.Assert(err, IsNil)
	c.Assert(acct.Coins, NotNil)
}

func (s *CoverageBackfillSuite) TestGetAccountEmptyPubKey(c *C) {
	_, err := s.client.GetAccount(common.PubKey(""), nil)
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestGetSourceScriptDOGE(c *C) {
	s.client.cfg.ChainID = common.DOGEChain
	tx := stypes.TxOutItem{VaultPubKey: s.client.nodePubKey}
	script, err := s.client.getSourceScript(tx)
	c.Assert(err, IsNil)
	c.Assert(len(script) > 0, Equals, true)
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetSourceScriptBCH(c *C) {
	s.client.cfg.ChainID = common.BCHChain
	tx := stypes.TxOutItem{VaultPubKey: s.client.nodePubKey}
	script, err := s.client.getSourceScript(tx)
	c.Assert(err, IsNil)
	c.Assert(len(script) > 0, Equals, true)
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetSourceScriptLTC(c *C) {
	s.client.cfg.ChainID = common.LTCChain
	tx := stypes.TxOutItem{VaultPubKey: s.client.nodePubKey}
	script, err := s.client.getSourceScript(tx)
	c.Assert(err, IsNil)
	c.Assert(len(script) > 0, Equals, true)
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetSourceScriptZEC(c *C) {
	s.client.cfg.ChainID = common.ZECChain
	tx := stypes.TxOutItem{VaultPubKey: s.client.nodePubKey}
	script, err := s.client.getSourceScript(tx)
	c.Assert(err, IsNil)
	c.Assert(len(script) > 0, Equals, true)
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestBroadcastTxBTC(c *C) {
	redeemTx := wire.NewMsgTx(wire.TxVersion)
	redeemTx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), nil, nil))
	redeemTx.AddTxOut(wire.NewTxOut(100000, []byte{
		0x76, 0xa9, 0x14,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x88, 0xac,
	}))

	var buf bytes.Buffer
	err := redeemTx.Serialize(&buf)
	c.Assert(err, IsNil)

	txOut := stypes.TxOutItem{Chain: common.BTCChain}
	txHash, err := s.client.BroadcastTx(txOut, buf.Bytes())
	c.Assert(err, IsNil)
	c.Assert(txHash, Equals, "1a7897481ef3aea8e41d45dbca70cffd283ebc95b4e61a2c75ae86a41ab0f423")
}

func (s *CoverageBackfillSuite) TestBroadcastTxDOGE(c *C) {
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.DOGEChain

	redeemTx := wire.NewMsgTx(wire.TxVersion)
	redeemTx.AddTxIn(wire.NewTxIn(makeTestOutPoint(), []byte{0x01}, nil))
	redeemTx.AddTxOut(wire.NewTxOut(100000, []byte{0x76, 0xa9}))

	var buf bytes.Buffer
	err := redeemTx.Serialize(&buf)
	c.Assert(err, IsNil)

	txOut := stypes.TxOutItem{Chain: common.DOGEChain}
	txHash, err := s.client.BroadcastTx(txOut, buf.Bytes())
	c.Assert(err, IsNil)
	c.Assert(txHash, Equals, "1a7897481ef3aea8e41d45dbca70cffd283ebc95b4e61a2c75ae86a41ab0f423")
	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestBroadcastTxInvalidPayload(c *C) {
	txOut := stypes.TxOutItem{Chain: common.BTCChain}
	_, err := s.client.BroadcastTx(txOut, []byte{0x01, 0x02, 0x03})
	c.Assert(err, NotNil)
	c.Assert(strings.Contains(err.Error(), "fail to deserialize payload"), Equals, true)
}

func (s *CoverageBackfillSuite) TestSignTxInvalidToAddress(c *C) {
	tx := stypes.TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   common.Address("invalid_address"),
		VaultPubKey: s.client.nodePubKey,
		Coins: common.Coins{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(100000)),
		},
		MaxGas: common.Gas{
			common.NewCoin(common.BTCAsset, cosmos.NewUint(5000)),
		},
		GasRate: 10,
		Memo:    "test",
	}
	_, _, _, err := s.client.SignTx(tx, 1)
	c.Assert(err, NotNil)
}

func (s *CoverageBackfillSuite) TestExtractTxsWithRealBlock(c *C) {
	block, err := s.client.getBlock(1696761)
	c.Assert(err, IsNil)
	c.Assert(block, NotNil)
	txIn, err := s.client.extractTxs(block)
	c.Assert(err, IsNil)
	_ = txIn.TxArray
}

func (s *CoverageBackfillSuite) TestGetAddressesFromScriptPubKeyChains(c *C) {
	spk := btcjson.ScriptPubKeyResult{
		Addresses: []string{"addr1"},
		Hex:       "76a914000000000000000000000000000000000000000088ac",
	}

	for _, chain := range []common.Chain{common.DOGEChain, common.BCHChain, common.LTCChain, common.ZECChain} {
		s.client.cfg.ChainID = chain
		addrs := s.client.getAddressesFromScriptPubKey(spk)
		c.Assert(len(addrs) > 0, Equals, true, Commentf("chain: %s", chain))
	}
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestGetTxInWithValidTx(c *C) {
	// Derive the asgard vault address for the current network so the output
	// is recognised as an inbound to asgard.
	var vaultPubKey common.PubKey
	var err error
	if common.CurrentChainNetwork == common.MainNet {
		vaultPubKey, err = common.NewPubKey("thorpub1addwnpepqwprh5vd0rrk78kd98qjruuazwvapnxft7f86w7hlf768whxytpn5quf2gs")
	} else {
		vaultPubKey, err = common.NewPubKey("tthorpub1addwnpepqflvfv08t6qt95lmttd6wpf3ss8wx63e9vf6fvyuj2yy6nnyna576rfzjks")
	}
	c.Assert(err, IsNil)
	vaultAddress, err := vaultPubKey.GetAddress(s.client.GetChain())
	c.Assert(err, IsNil)

	// Use a vin whose fixture (tx-54ef, vout 0) resolves to the asgard vault
	// address on mocknet. On mainnet the sender won't be asgard, but the
	// receiver will be, so getOutput still matches.
	tx := &btcjson.TxRawResult{
		Txid: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513",
		Vin: []btcjson.Vin{
			{Txid: "54ef2f4679fb90af42e8d963a5d85645d0fd86e5fe8ea4e69dbf2d444cb26528", Vout: 0, Sequence: 0xffffffff},
		},
		Vout: []btcjson.Vout{
			{
				Value: 0.01, N: 0,
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Type: "witness_v0_keyhash", Hex: "76a914000000000000000000000000000000000000000088ac",
					Addresses: []string{"tb1qkq7weysjn6ljc2ber7fmurp0lz2n9fhqm9hv3s"},
				},
			},
			{
				Value: 0.009, N: 1,
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Type: "witness_v0_keyhash", Hex: "76a914000000000000000000000000000000000000000088ac",
					Addresses: []string{vaultAddress.String()},
				},
			},
			{
				Value: 0, N: 2,
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Asm: "OP_RETURN 535741503a4554482e4554483a3078666f6f", Type: "nulldata",
					Hex: "6a13535741503a4554482e4554483a3078666f6f",
				},
			},
		},
	}
	txIn, err := s.client.getTxIn(tx, 100, false, nil)
	c.Assert(err, IsNil)
	c.Assert(txIn.Tx, Not(Equals), "")
}

func (s *CoverageBackfillSuite) TestGetSenderFromRPC(c *C) {
	tx := &btcjson.TxRawResult{
		Vin: []btcjson.Vin{
			{Txid: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513", Vout: 0},
		},
	}
	sender, err := s.client.getSender(tx, nil)
	c.Assert(err, IsNil)
	c.Assert(len(sender) > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestRegisterPublicKeyLTCCreateWallet(c *C) {
	oldChain := s.client.cfg.ChainID
	s.client.cfg.ChainID = common.LTCChain
	err := s.client.RegisterPublicKey(s.client.nodePubKey)
	c.Assert(err, IsNil)
	s.client.cfg.ChainID = oldChain
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeFromBlockDOGE(c *C) {
	block := &btcjson.GetBlockVerboseTxResult{
		Height: 100,
		Tx: []btcjson.TxRawResult{
			{
				Vin:  []btcjson.Vin{{Txid: "5b0876dcc027d2f0c671fc250460ee388df39697c3ff082007b6ddd9cb9a7513", Vout: 0}},
				Vout: []btcjson.Vout{{Value: 0.1}},
				Size: 250,
			},
		},
	}
	s.client.cfg.ChainID = common.DOGEChain
	s.client.lastFeeRate.Store(0)
	err := s.client.sendNetworkFeeFromBlock(block)
	c.Assert(err, IsNil)
	s.client.cfg.ChainID = common.BTCChain
}

func (s *CoverageBackfillSuite) TestReConfirmTxWithBlockMeta(c *C) {
	// Save a block meta, then try to reconfirm
	bm := sutxo.NewBlockMeta("prevhash", 998, "blockhash998")
	bm.AddCustomerTransaction("sometx123")
	err := s.client.temporalStorage.SaveBlockMeta(998, bm)
	c.Assert(err, IsNil)

	bm2 := sutxo.NewBlockMeta("blockhash998", 999, "blockhash999")
	err = s.client.temporalStorage.SaveBlockMeta(999, bm2)
	c.Assert(err, IsNil)

	// reConfirmTx from height 1000 (looks back at 999)
	s.client.cfg.BlockScanner.MaxReorgRescanBlocks = 2
	heights, err := s.client.reConfirmTx(1000)
	c.Assert(err, IsNil)
	// The hash won't match so it should detect reorg and return heights to rescan
	c.Assert(len(heights) > 0, Equals, true)
}

func (s *CoverageBackfillSuite) TestProcessReorgWithBlockMeta(c *C) {
	// Save a block meta with a different hash to trigger reorg detection.
	// Also add a customer transaction so the errata queue is exercised.
	bm := sutxo.NewBlockMeta("prevhash", 997, "different_hash")
	bm.AddCustomerTransaction("27de3e1865c098cd4fded71bae1e8236fd27ce5dce6e524a9ac5cd1a17b5c241")
	err := s.client.temporalStorage.SaveBlockMeta(997, bm)
	c.Assert(err, IsNil)

	block := &btcjson.GetBlockVerboseTxResult{
		Height:       998,
		PreviousHash: "actual_hash_not_matching",
	}
	errataQueue := make(chan stypes.ErrataBlock, 1)
	s.client.globalErrataQueue = errataQueue
	txIns, err := s.client.processReorg(block)
	c.Assert(err, IsNil)

	// Reorg is detected (previous hash doesn't match stored block meta),
	// and the rescanned block returns transactions.
	c.Assert(len(txIns), Not(Equals), 0)

	// The customer transaction does not exist in the mock chain (the fixture
	// returns error -5), so confirmTx returns false and an errata is queued.
	c.Assert(len(errataQueue), Equals, 1)
	errata := <-errataQueue
	c.Assert(errata.Height, Equals, int64(997))
	c.Assert(errata.Txs, HasLen, 1)
	c.Assert(errata.Txs[0].TxID.String(), Equals, "27de3e1865c098cd4fded71bae1e8236fd27ce5dce6e524a9ac5cd1a17b5c241")
}

func (s *CoverageBackfillSuite) TestMarketFeeRateGuards(c *C) {
	tests := []struct {
		name      string
		totalFee  int64
		totalSize int64
		vaultFee  uint64
		vaultSize int64
		scale     uint64
		wantRate  uint64
		wantOK    bool
	}{
		{"btc exact mixed", 50_000, 2000, 30_000, 1000, 4, 80, true},
		{"bch exact mixed", 12_500, 750, 7_500, 250, 1, 10, true},
		{"valid sub-1 sat/vB residual", 10_100, 1800, 10_000, 1000, 4, 0, true},
		{"zero remaining fee skipped", 10_000, 1800, 10_000, 1000, 4, 0, false},
		{"zero total fee zero vault fee skipped", 0, 1000, 0, 200, 4, 0, false},
		{"negative total fee", -1, 1000, 0, 200, 4, 0, false},
		{"zero total size", 1000, 0, 0, 0, 4, 0, false},
		{"negative total size", 1000, -10, 0, 0, 4, 0, false},
		{"negative vault size", 1000, 1000, 0, -1, 4, 0, false},
		{"vault fee exceeds total fee", 1000, 1000, 1001, 200, 4, 0, false},
		{"vault size equals total size", 1000, 1000, 500, 1000, 4, 0, false},
		{"vault size exceeds total size", 1000, 1000, 500, 1001, 4, 0, false},
		{"zero scale", 1000, 1000, 100, 200, 0, 0, false},
		{"multiplication overflow", math.MaxInt64, 1000, 0, 200, 4, 0, false},
	}
	for _, tc := range tests {
		rate, ok := marketFeeRate(tc.totalFee, tc.totalSize, tc.vaultFee, tc.vaultSize, tc.scale)
		c.Assert(ok, Equals, tc.wantOK, Commentf(tc.name))
		c.Assert(rate, Equals, tc.wantRate, Commentf(tc.name))
	}
}

type vaultGuardHarness struct {
	c         *C
	chain     common.Chain
	client    *Client
	server    *httptest.Server
	feeQueue  chan common.NetworkFee
	vaultPub  common.PubKey
	vaultAddr common.Address
	vaultHex  string

	mu                sync.Mutex
	pubkeysMode       string // "ok", "error", "empty"
	pubkeysCalls      atomic.Int64
	blockHashCalls    atomic.Int64
	blockStatsCalls   atomic.Int64
	blockStatsHashes  []string
	blockHashOverride func(height int64, callNum int64) string
	blocks            map[string]*btcjson.GetBlockVerboseTxResult
	blockHashes       map[int64]string
	blockStats        map[string]map[string]any
	rawTxs            map[string]*btcjson.TxRawResult
	rawTxErrors       map[string]bool
	rawTxBatchCalls   map[string]int
	rawTxSingleCalls  map[string]int
}

func (s *CoverageBackfillSuite) newVaultGuardHarness(c *C, chain common.Chain) *vaultGuardHarness {
	config.Init()
	cfg := config.GetBifrost().GetChains()[chain]
	cfg.UserName = bob
	cfg.Password = password
	cfg.DisableTLS = true
	cfg.HTTPostMode = true
	cfg.BlockScanner.HTTPRequestTimeout = 30 * time.Second
	cfg.BlockScanner.StartBlockHeight = 1
	cfg.BlockScanner.ObservationFlexibilityBlocks = 5
	cfg.BlockScanner.GasCacheBlocks = 0
	cfg.BlockScanner.DBPath = ""
	cfg.UTXO.TransactionBatchSize = 500
	cfg.UTXO.MinSatsPerVByte = 1
	if chain.Equals(common.DOGEChain) {
		cfg.BlockScanner.GasPriceResolution = 500_000
		cfg.UTXO.DefaultMinRelayFeeSats = 100_000
	}

	h := &vaultGuardHarness{
		c:                c,
		chain:            chain,
		feeQueue:         make(chan common.NetworkFee, 32),
		pubkeysMode:      "ok",
		blocks:           make(map[string]*btcjson.GetBlockVerboseTxResult),
		blockHashes:      make(map[int64]string),
		blockStats:       make(map[string]map[string]any),
		rawTxs:           make(map[string]*btcjson.TxRawResult),
		rawTxErrors:      make(map[string]bool),
		rawTxBatchCalls:  make(map[string]int),
		rawTxSingleCalls: make(map[string]int),
	}

	handleRPC := func(method string, params []json.RawMessage, isBatch bool) (any, any) {
		switch method {
		case "getnetworkinfo":
			return map[string]any{"relayfee": 0.00001}, nil
		case "getblockcount":
			return int64(500), nil
		case "getblockhash":
			n := h.blockHashCalls.Add(1)
			var height int64
			c.Assert(json.Unmarshal(params[0], &height), IsNil)
			h.mu.Lock()
			override := h.blockHashOverride
			hash, ok := h.blockHashes[height]
			h.mu.Unlock()
			if override != nil {
				return override(height, n), nil
			}
			if !ok {
				return nil, map[string]any{"code": -8, "message": "height not found"}
			}
			return hash, nil
		case "getblock":
			var hash string
			c.Assert(json.Unmarshal(params[0], &hash), IsNil)
			h.mu.Lock()
			blk, ok := h.blocks[hash]
			h.mu.Unlock()
			if !ok {
				return nil, map[string]any{"code": -5, "message": "block not found"}
			}
			return blk, nil
		case "getblockstats":
			h.blockStatsCalls.Add(1)
			var hash string
			c.Assert(json.Unmarshal(params[0], &hash), IsNil)
			h.mu.Lock()
			h.blockStatsHashes = append(h.blockStatsHashes, hash)
			stats, ok := h.blockStats[hash]
			h.mu.Unlock()
			if !ok {
				return nil, map[string]any{"code": -5, "message": "stats not found"}
			}
			return stats, nil
		case "getrawtransaction":
			var txid string
			c.Assert(json.Unmarshal(params[0], &txid), IsNil)
			h.mu.Lock()
			if isBatch {
				h.rawTxBatchCalls[txid]++
			} else {
				h.rawTxSingleCalls[txid]++
			}
			forceErr := h.rawTxErrors[txid]
			tx, ok := h.rawTxs[txid]
			h.mu.Unlock()
			if forceErr || !ok {
				return nil, map[string]any{"code": -5, "message": "tx not found"}
			}
			return tx, nil
		case "createwallet", "loadwallet", "importaddress", "importdescriptors", "getdescriptorinfo":
			return nil, nil
		default:
			return nil, map[string]any{"code": -32601, "message": "unsupported method: " + method}
		}
	}

	h.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet {
			if req.RequestURI == "/thorchain/vaults/pubkeys" {
				h.pubkeysCalls.Add(1)
				h.mu.Lock()
				mode := h.pubkeysMode
				vp := h.vaultPub.String()
				h.mu.Unlock()
				switch mode {
				case "error":
					http.Error(rw, "thorchain unavailable", http.StatusInternalServerError)
					return
				case "empty":
					_, _ = rw.Write([]byte(`{"asgard":[]}`))
					return
				default:
					buf, _ := json.Marshal(map[string]any{
						"asgard": []map[string]any{{"pub_key": vp}},
					})
					_, _ = rw.Write(buf)
					return
				}
			}
			_, _ = rw.Write([]byte("-1"))
			return
		}

		body, err := io.ReadAll(req.Body)
		c.Check(err, IsNil)
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var batch []struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			c.Check(json.Unmarshal(trimmed, &batch), IsNil)
			out := make([]map[string]any, len(batch))
			for i, item := range batch {
				res, rpcErr := handleRPC(item.Method, item.Params, true)
				out[i] = map[string]any{"jsonrpc": "2.0", "id": item.ID, "result": res, "error": rpcErr}
			}
			buf, _ := json.Marshal(out)
			_, _ = rw.Write(buf)
			return
		}
		var single struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		c.Check(json.Unmarshal(trimmed, &single), IsNil)
		res, rpcErr := handleRPC(single.Method, single.Params, false)
		buf, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": single.ID, "result": res, "error": rpcErr})
		_, _ = rw.Write(buf)
	}))

	cfg.RPCHost = h.server.Listener.Addr().String()
	m := GetMetricForTest(c, chain)
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:      "thorchain",
		ChainHost:    h.server.Listener.Addr().String(),
		SignerName:   bob,
		SignerPasswd: password,
	}, m, s.keys)
	c.Assert(err, IsNil)

	client, err := NewClient(s.keys, cfg, nil, bridge, m)
	c.Assert(err, IsNil)
	client.globalNetworkFeeQueue = h.feeQueue
	client.consolidateInProgress.Store(true)
	h.client = client
	h.vaultPub = client.nodePubKey
	h.vaultAddr, err = client.nodePubKey.GetAddress(chain)
	c.Assert(err, IsNil)
	pk, err := client.nodePubKey.Secp256K1()
	c.Assert(err, IsNil)
	h.vaultHex = strings.ToLower(hex.EncodeToString(pk.SerializeCompressed()))
	return h
}

func (h *vaultGuardHarness) close() {
	h.server.Close()
}

func (h *vaultGuardHarness) pubKeyScript(pub common.PubKey) (string, btcjson.ScriptPubKeyResult) {
	addr, err := pub.GetAddress(h.chain)
	h.c.Assert(err, IsNil)
	script, err := h.client.getSourceScript(stypes.TxOutItem{VaultPubKey: pub, Chain: h.chain})
	h.c.Assert(err, IsNil)
	scriptType := "pubkeyhash"
	if h.chain.Equals(common.BTCChain) || h.chain.Equals(common.LTCChain) {
		scriptType = "witness_v0_keyhash"
	}
	return addr.String(), btcjson.ScriptPubKeyResult{
		Type:      scriptType,
		Hex:       hex.EncodeToString(script),
		Addresses: []string{addr.String()},
	}
}

func (h *vaultGuardHarness) addParentTx(txid string, pub common.PubKey, sats int64) {
	_, spk := h.pubKeyScript(pub)
	h.mu.Lock()
	h.rawTxs[txid] = &btcjson.TxRawResult{
		Txid: txid,
		Hash: txid,
		Vout: []btcjson.Vout{{Value: btcutil.Amount(sats).ToBTC(), N: 0, ScriptPubKey: spk}},
	}
	h.mu.Unlock()
}

func (h *vaultGuardHarness) drainFees() []common.NetworkFee {
	var out []common.NetworkFee
	for {
		select {
		case nf := <-h.feeQueue:
			out = append(out, nf)
		default:
			return out
		}
	}
}

type pubkeysOverrideBridge struct {
	thorclient.ThorchainBridge
	mu     sync.Mutex
	mode   string // "ok", "error", "empty"
	vaults []thorclient.PubKeyContractAddressPair
}

func (b *pubkeysOverrideBridge) GetAsgardPubKeys() ([]thorclient.PubKeyContractAddressPair, error) {
	b.mu.Lock()
	mode := b.mode
	vaults := b.vaults
	b.mu.Unlock()
	switch mode {
	case "error":
		return nil, fmt.Errorf("thorchain pubkeys unavailable")
	case "empty":
		return nil, nil
	default:
		return vaults, nil
	}
}

func (s *CoverageBackfillSuite) TestVaultFeeStatsMultiInputAndIncompleteGuards(c *C) {
	h := s.newVaultGuardHarness(c, common.BTCChain)
	defer h.close()

	otherPub := ttypes.GetRandomPubKey()
	_, vaultSPK := h.pubKeyScript(h.vaultPub)
	_, otherSPK := h.pubKeyScript(otherPub)

	// 1. Multi-input vault outbound (3 inputs): vin[0] is reused from vinZeroTxs
	//    without a duplicate individual getrawtransaction call, and all 3 inputs sum.
	p0 := strings.Repeat("10", 32)
	p1 := strings.Repeat("11", 32)
	p2 := strings.Repeat("12", 32)
	h.addParentTx(p0, h.vaultPub, 50_000)
	h.addParentTx(p1, h.vaultPub, 50_000)
	h.addParentTx(p2, h.vaultPub, 50_000)
	// Total inputs = 150,000; output = 100,000 => exact vault fee = 50,000 sats, weight = 1000.
	multiVaultTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("20", 32),
		Hash:   strings.Repeat("20", 32),
		Size:   350,
		Vsize:  250,
		Weight: 1000,
		Vin: []btcjson.Vin{
			{Txid: p0, Vout: 0, Sequence: 0xffffffff},
			{Txid: p1, Vout: 0, Sequence: 0xffffffff},
			{Txid: p2, Vout: 0, Sequence: 0xffffffff},
		},
		Vout: []btcjson.Vout{
			{Value: btcutil.Amount(100_000).ToBTC(), N: 0, ScriptPubKey: otherSPK},
		},
	}

	// 2. Vault tx rejected by getOutput (self-payment without "consolidate" memo):
	//    must still be measured and subtracted cleanly.
	pSelf := strings.Repeat("13", 32)
	h.addParentTx(pSelf, h.vaultPub, 80_000)
	// Exact vault fee = 10,000 sats, weight = 400.
	rejectedOutVaultTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("21", 32),
		Hash:   strings.Repeat("21", 32),
		Size:   150,
		Vsize:  100,
		Weight: 400,
		Vin:    []btcjson.Vin{{Txid: pSelf, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(70_000).ToBTC(), N: 0, ScriptPubKey: vaultSPK}},
	}

	// 3. Dust market tx, oversized-memo market tx, and user below-dust deposit to
	//    the vault address: all skipped by getVinZeroTxsForFee with ZERO getrawtransaction RPCs.
	//    (BTCChain.DustThreshold() == 1000 sats.)
	pDustMkt := strings.Repeat("14", 32)
	pBigMemo := strings.Repeat("15", 32)
	pDustToVault := strings.Repeat("16", 32)
	h.addParentTx(pDustMkt, otherPub, 5_500)
	h.addParentTx(pBigMemo, otherPub, 200_000)
	h.addParentTx(pDustToVault, otherPub, 8_500)
	oversizedMemoScript, err := btctxscript.NewScriptBuilder().AddOp(btctxscript.OP_RETURN).AddData(bytes.Repeat([]byte("A"), 260)).Script()
	c.Assert(err, IsNil)
	dustMktTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("22", 32),
		Hash:   strings.Repeat("22", 32),
		Size:   200,
		Vsize:  200,
		Weight: 800,
		Vin:    []btcjson.Vin{{Txid: pDustMkt, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(500).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	bigMemoMktTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("23", 32),
		Hash:   strings.Repeat("23", 32),
		Size:   300,
		Vsize:  300,
		Weight: 1200,
		Vin:    []btcjson.Vin{{Txid: pBigMemo, Vout: 0, Sequence: 0xffffffff}},
		Vout: []btcjson.Vout{
			{Value: btcutil.Amount(180_000).ToBTC(), N: 0, ScriptPubKey: otherSPK},
			{Value: 0, N: 1, ScriptPubKey: btcjson.ScriptPubKeyResult{Type: "nulldata", Hex: hex.EncodeToString(oversizedMemoScript)}},
		},
	}
	dustDepositToVaultTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("24", 32),
		Hash:   strings.Repeat("24", 32),
		Size:   150,
		Vsize:  150,
		Weight: 600,
		Vin:    []btcjson.Vin{{Txid: pDustToVault, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(500).ToBTC(), N: 0, ScriptPubKey: vaultSPK}},
	}

	// Market totals: fee = 5000 + 20000 + 8000 = 33000; weight = 800 + 1200 + 600 = 2600.
	// Vault totals:  fee = 50000 + 10000 = 60000;       weight = 1000 + 400 = 1400.
	// Block totals:  fee = 93000;                       weight = 4000.
	// Expected market rate = (33000 * 4) / 2600 = 50 sat/vB.
	blockHash1 := strings.Repeat("a1", 32)
	h.blockHashes[500] = blockHash1
	h.blocks[blockHash1] = &btcjson.GetBlockVerboseTxResult{
		Hash:   blockHash1,
		Height: 500,
		Tx: []btcjson.TxRawResult{
			{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
			multiVaultTx,
			rejectedOutVaultTx,
			dustMktTx,
			bigMemoMktTx,
			dustDepositToVaultTx,
		},
	}
	h.blockStats[blockHash1] = map[string]any{
		"avgfeerate":   int64((93_000 * 4) / 4000),
		"totalfee":     int64(93_000),
		"total_weight": int64(4000),
	}

	_, err = h.client.FetchTxs(500, 500)
	c.Assert(err, IsNil)
	fees := h.drainFees()
	c.Assert(fees, HasLen, 1)
	c.Assert(fees[0].TransactionRate, Equals, uint64(50))

	// Verify vin[0] of multiVaultTx was fetched ONLY once in the batch (never re-fetched individually),
	// while vin[1] and vin[2] were each fetched once individually, and zero RPCs fired for the
	// dust market, oversized-memo market, and below-dust user deposit to vault.
	h.mu.Lock()
	c.Assert(h.rawTxBatchCalls[p0], Equals, 1)
	c.Assert(h.rawTxSingleCalls[p0], Equals, 0)
	c.Assert(h.rawTxSingleCalls[p1], Equals, 1)
	c.Assert(h.rawTxSingleCalls[p2], Equals, 1)
	c.Assert(h.rawTxBatchCalls[pDustMkt]+h.rawTxSingleCalls[pDustMkt], Equals, 0)
	c.Assert(h.rawTxBatchCalls[pBigMemo]+h.rawTxSingleCalls[pBigMemo], Equals, 0)
	c.Assert(h.rawTxBatchCalls[pDustToVault]+h.rawTxSingleCalls[pDustToVault], Equals, 0)
	h.mu.Unlock()

	// 4. feeOnly entry whose getSender lookup fails sets incomplete=true (never market),
	//    both in batch mode (exhausting batch retries / out-of-range vout) and fallback mode.
	pFailFeeOnly := strings.Repeat("17", 32)
	h.mu.Lock()
	h.rawTxErrors[pFailFeeOnly] = true
	h.mu.Unlock()
	feeOnlyFailTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("25", 32),
		Hash:   strings.Repeat("25", 32),
		Size:   150,
		Vsize:  150,
		Weight: 600,
		Vin: []btcjson.Vin{{
			Txid:     pFailFeeOnly,
			Vout:     0,
			Sequence: 0xffffffff,
			Witness:  []string{"3044", h.vaultHex},
		}},
		Vout: []btcjson.Vout{{Value: btcutil.Amount(500).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	// Keep batching enabled: batch fails after retries and falls back to per-tx getSender,
	// exercising the feeOnly[idx] branch directly with vinZeroTxs == nil.
	h.client.disableVinZeroBatch = false
	h.mu.Lock()
	batchBefore := h.rawTxBatchCalls[pFailFeeOnly]
	singleBefore := h.rawTxSingleCalls[pFailFeeOnly]
	h.mu.Unlock()
	_, vsFeeOnlyFail, err := h.client.extractTxsWithVaultFees(&btcjson.GetBlockVerboseTxResult{
		Height: 501,
		Tx:     []btcjson.TxRawResult{feeOnlyFailTx, dustMktTx},
	}, true)
	c.Assert(err, IsNil)
	c.Assert(vsFeeOnlyFail.incomplete, Equals, true)
	h.mu.Lock()
	c.Assert(h.rawTxBatchCalls[pFailFeeOnly] > batchBefore, Equals, true)
	c.Assert(h.rawTxSingleCalls[pFailFeeOnly] > singleBefore, Equals, true)
	h.mu.Unlock()

	// Also verify batch-mode feeOnly branch when the batch succeeds but vin.Vout is out of range.
	h.mu.Lock()
	h.rawTxErrors[pFailFeeOnly] = false
	h.rawTxs[pFailFeeOnly] = &btcjson.TxRawResult{Txid: pFailFeeOnly, Hash: pFailFeeOnly, Vout: nil}
	h.mu.Unlock()
	_, vsFeeOnlyBatchOOB, err := h.client.extractTxsWithVaultFees(&btcjson.GetBlockVerboseTxResult{
		Height: 502,
		Tx:     []btcjson.TxRawResult{feeOnlyFailTx, dustMktTx},
	}, true)
	c.Assert(err, IsNil)
	c.Assert(vsFeeOnlyBatchOOB.incomplete, Equals, true)

	// Missing Addresses metadata on a non-BTC chain (e.g. LTC) after isValidUTXO passes
	// must be treated as unresolved (errNoAddressInVout -> incomplete), not market.
	ltcH := s.newVaultGuardHarness(c, common.LTCChain)
	defer ltcH.close()
	_, ltcVaultSPK := ltcH.pubKeyScript(ltcH.vaultPub)
	_, ltcOtherSPK := ltcH.pubKeyScript(otherPub)
	ltcParentNoAddr := strings.Repeat("19", 32)
	ltcH.mu.Lock()
	ltcH.rawTxs[ltcParentNoAddr] = &btcjson.TxRawResult{
		Txid: ltcParentNoAddr,
		Hash: ltcParentNoAddr,
		Vout: []btcjson.Vout{{
			Value: 1.0,
			N:     0,
			ScriptPubKey: btcjson.ScriptPubKeyResult{
				Type: ltcVaultSPK.Type,
				Hex:  ltcVaultSPK.Hex,
				// Addresses intentionally omitted (partial RPC response).
			},
		}},
	}
	ltcH.mu.Unlock()
	ltcPartialTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("1a", 32),
		Hash:   strings.Repeat("1a", 32),
		Size:   200,
		Vsize:  200,
		Weight: 800,
		Vin:    []btcjson.Vin{{Txid: ltcParentNoAddr, Vout: 0, Sequence: 0xffffffff, Witness: []string{"3044", ltcH.vaultHex}}},
		Vout:   []btcjson.Vout{{Value: 0.999, N: 0, ScriptPubKey: ltcOtherSPK}},
	}
	_, vsNoAddr, err := ltcH.client.extractTxsWithVaultFees(&btcjson.GetBlockVerboseTxResult{
		Height: 503,
		Tx:     []btcjson.TxRawResult{ltcPartialTx},
	}, true)
	c.Assert(err, IsNil)
	c.Assert(vsNoAddr.incomplete, Equals, true)

	// By contrast, a legacy LTC P2PK (TxoutType::PUBKEY) spend where the daemon
	// omits Addresses must classify deterministically as market (incomplete=false)
	// and never fail checkFromAsgard.
	otherPK, err := otherPub.Secp256K1()
	c.Assert(err, IsNil)
	p2pkScript, err := btctxscript.NewScriptBuilder().
		AddData(otherPK.SerializeCompressed()).
		AddOp(btctxscript.OP_CHECKSIG).
		Script()
	c.Assert(err, IsNil)
	ltcParentP2PK := strings.Repeat("1b", 32)
	ltcP2PKTxID := strings.Repeat("1c", 32)
	ltcP2PKTx := btcjson.TxRawResult{
		Txid:   ltcP2PKTxID,
		Hash:   ltcP2PKTxID,
		Size:   200,
		Vsize:  200,
		Weight: 800,
		Vin:    []btcjson.Vin{{Txid: ltcParentP2PK, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: 0.999, N: 0, ScriptPubKey: ltcOtherSPK}},
	}
	ltcH.mu.Lock()
	ltcH.rawTxs[ltcParentP2PK] = &btcjson.TxRawResult{
		Txid: ltcParentP2PK,
		Hash: ltcParentP2PK,
		Vout: []btcjson.Vout{{
			Value: 1.0,
			N:     0,
			ScriptPubKey: btcjson.ScriptPubKeyResult{
				Type: "pubkey",
				Hex:  hex.EncodeToString(p2pkScript),
			},
		}},
	}
	ltcH.rawTxs[ltcP2PKTxID] = &ltcP2PKTx
	ltcH.mu.Unlock()
	_, vsP2PK, err := ltcH.client.extractTxsWithVaultFees(&btcjson.GetBlockVerboseTxResult{
		Height: 504,
		Tx:     []btcjson.TxRawResult{ltcP2PKTx},
	}, true)
	c.Assert(err, IsNil)
	c.Assert(vsP2PK.incomplete, Equals, false)
	c.Assert(vsP2PK.txCount, Equals, 0)
	fromAsgard, err := ltcH.client.checkFromAsgard(ltcP2PKTxID)
	c.Assert(err, IsNil)
	c.Assert(fromAsgard, Equals, false)

	// 5. Cold-cache FetchTxs startup regressions (failed refresh + empty refresh):
	//    must not panic, must skip fee report, and must resume cleanly once bridge recovers.
	for _, startupMode := range []string{"error", "empty"} {
		cold := s.newVaultGuardHarness(c, common.BTCChain)
		ovBridge := &pubkeysOverrideBridge{
			ThorchainBridge: cold.client.bridge,
			mode:            startupMode,
			vaults: []thorclient.PubKeyContractAddressPair{{
				PubKey: cold.vaultPub,
				Algo:   common.SigningAlgoSecp256k1,
			}},
		}
		cold.client.bridge = ovBridge
		_, cVaultSPK := cold.pubKeyScript(cold.vaultPub)
		_, cOtherSPK := cold.pubKeyScript(otherPub)
		pIn := strings.Repeat("31", 32)
		cold.addParentTx(pIn, otherPub, 100_000)
		inTx := btcjson.TxRawResult{
			Txid:   strings.Repeat("32", 32),
			Hash:   strings.Repeat("32", 32),
			Size:   200,
			Vsize:  200,
			Weight: 800,
			Vin:    []btcjson.Vin{{Txid: pIn, Vout: 0, Sequence: 0xffffffff}},
			Vout:   []btcjson.Vout{{Value: btcutil.Amount(80_000).ToBTC(), N: 0, ScriptPubKey: cVaultSPK}},
		}
		coldHash := strings.Repeat("c1", 32)
		cold.blockHashes[500] = coldHash
		cold.blocks[coldHash] = &btcjson.GetBlockVerboseTxResult{
			Hash:   coldHash,
			Height: 500,
			Tx: []btcjson.TxRawResult{
				{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
				inTx,
			},
		}
		cold.blockStats[coldHash] = map[string]any{"avgfeerate": int64(100), "totalfee": int64(20_000), "total_weight": int64(800)}

		c.Assert(cold.client.asgardCache.Load(), IsNil, Commentf("mode=%s", startupMode))
		_, err = cold.client.FetchTxs(500, 500)
		c.Assert(err, IsNil, Commentf("mode=%s", startupMode))
		c.Assert(cold.drainFees(), HasLen, 0, Commentf("mode=%s", startupMode))
		c.Assert(cold.blockStatsCalls.Load(), Equals, int64(0), Commentf("mode=%s", startupMode))

		// Once bridge recovers, observation and fee reporting both resume cleanly.
		ovBridge.mu.Lock()
		ovBridge.mode = "ok"
		ovBridge.mu.Unlock()
		pIn2 := strings.Repeat("33", 32)
		cold.addParentTx(pIn2, otherPub, 100_000)
		inTx2 := btcjson.TxRawResult{
			Txid:   strings.Repeat("34", 32),
			Hash:   strings.Repeat("34", 32),
			Size:   200,
			Vsize:  200,
			Weight: 800,
			Vin:    []btcjson.Vin{{Txid: pIn2, Vout: 0, Sequence: 0xffffffff}},
			Vout: []btcjson.Vout{
				{Value: btcutil.Amount(80_000).ToBTC(), N: 0, ScriptPubKey: cVaultSPK},
				{Value: btcutil.Amount(10_000).ToBTC(), N: 1, ScriptPubKey: cOtherSPK},
			},
		}
		coldHash2 := strings.Repeat("c2", 32)
		cold.blockHashes[501] = coldHash2
		cold.blocks[coldHash2] = &btcjson.GetBlockVerboseTxResult{
			Hash:         coldHash2,
			PreviousHash: coldHash,
			Height:       501,
			Tx: []btcjson.TxRawResult{
				{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
				inTx2,
			},
		}
		cold.blockStats[coldHash2] = map[string]any{"avgfeerate": int64(50), "totalfee": int64(10_000), "total_weight": int64(800)}
		txIn, fetchErr := cold.client.FetchTxs(501, 501)
		c.Assert(fetchErr, IsNil, Commentf("mode=%s", startupMode))
		c.Assert(txIn.TxArray, HasLen, 1, Commentf("mode=%s", startupMode))
		c.Assert(txIn.TxArray[0].Tx, Equals, inTx2.Txid, Commentf("mode=%s", startupMode))
		recoveredFees := cold.drainFees()
		c.Assert(recoveredFees, HasLen, 1, Commentf("mode=%s", startupMode))
		c.Assert(recoveredFees[0].TransactionRate, Equals, uint64(50), Commentf("mode=%s", startupMode))
		cold.close()
	}

	// 6. Stale non-empty asgardCache with failed or empty refresh: observation
	//    continues using cached addresses, while fee report skips (incomplete).
	for _, staleMode := range []string{"error", "empty"} {
		stale := s.newVaultGuardHarness(c, common.BTCChain)
		stale.client.bridge = &pubkeysOverrideBridge{
			ThorchainBridge: stale.client.bridge,
			mode:            staleMode,
			vaults: []thorclient.PubKeyContractAddressPair{{
				PubKey: stale.vaultPub,
				Algo:   common.SigningAlgoSecp256k1,
			}},
		}
		stale.client.asgardCache.Store(&sutxo.AsgardCache{
			Addresses: []common.Address{stale.vaultAddr},
			PubKeyHex: map[string]struct{}{stale.vaultHex: {}},
			FetchedAt: time.Now().Add(-time.Minute),
		})
		_, sVaultSPK := stale.pubKeyScript(stale.vaultPub)
		pStale := strings.Repeat("35", 32)
		stale.addParentTx(pStale, otherPub, 100_000)
		staleIn := btcjson.TxRawResult{
			Txid:   strings.Repeat("36", 32),
			Hash:   strings.Repeat("36", 32),
			Size:   200,
			Vsize:  200,
			Weight: 800,
			Vin:    []btcjson.Vin{{Txid: pStale, Vout: 0, Sequence: 0xffffffff}},
			Vout:   []btcjson.Vout{{Value: btcutil.Amount(80_000).ToBTC(), N: 0, ScriptPubKey: sVaultSPK}},
		}
		staleHash := strings.Repeat("d1", 32)
		stale.blockHashes[500] = staleHash
		stale.blocks[staleHash] = &btcjson.GetBlockVerboseTxResult{
			Hash:   staleHash,
			Height: 500,
			Tx: []btcjson.TxRawResult{
				{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
				staleIn,
			},
		}
		stale.blockStats[staleHash] = map[string]any{"avgfeerate": int64(100), "totalfee": int64(20_000), "total_weight": int64(800)}
		txIn, fetchErr := stale.client.FetchTxs(500, 500)
		c.Assert(fetchErr, IsNil, Commentf("staleMode=%s", staleMode))
		c.Assert(txIn.TxArray, HasLen, 1, Commentf("staleMode=%s", staleMode))
		c.Assert(stale.drainFees(), HasLen, 0, Commentf("staleMode=%s", staleMode))
		c.Assert(stale.blockStatsCalls.Load(), Equals, int64(0), Commentf("staleMode=%s", staleMode))
		stale.close()
	}

	// 7. Missing requested prevout in batch mode vs intentionally skipped non-requested tx.
	asgardSet := map[string]struct{}{strings.ToLower(h.vaultAddr.String()): {}}
	emptyBatch := map[string]*btcjson.TxRawResult{}
	_, _, incReq, _ := h.client.getTxInWithVaultFee(&multiVaultTx, 500, false, emptyBatch, true, asgardSet, true)
	c.Assert(incReq, Equals, true)
	_, _, incNotReq, _ := h.client.getTxInWithVaultFee(&dustMktTx, 500, false, emptyBatch, true, asgardSet, false)
	c.Assert(incNotReq, Equals, false)

	// 8. Out-of-range vin.Vout in BOTH batch and fallback modes => incomplete, no panic.
	oobTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("26", 32),
		Hash:   strings.Repeat("26", 32),
		Weight: 400,
		Vin:    []btcjson.Vin{{Txid: p0, Vout: 5, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(40_000).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	h.mu.Lock()
	batchWithP0 := map[string]*btcjson.TxRawResult{p0: h.rawTxs[p0]}
	h.mu.Unlock()
	_, _, incOOBBatch, _ := h.client.getTxInWithVaultFee(&oobTx, 500, false, batchWithP0, true, asgardSet, true)
	c.Assert(incOOBBatch, Equals, true)
	_, _, incOOBFallback, _ := h.client.getTxInWithVaultFee(&oobTx, 500, false, nil, true, asgardSet, false)
	c.Assert(incOOBFallback, Equals, true)

	// 9. getSender RPC error in fallback mode (vinZeroTxs == nil) => incomplete.
	pErrFallback := strings.Repeat("27", 32)
	h.mu.Lock()
	h.rawTxErrors[pErrFallback] = true
	h.mu.Unlock()
	fallbackErrTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("28", 32),
		Hash:   strings.Repeat("28", 32),
		Weight: 400,
		Vin:    []btcjson.Vin{{Txid: pErrFallback, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(40_000).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	_, _, incFallbackRPC, _ := h.client.getTxInWithVaultFee(&fallbackErrTx, 500, false, nil, true, asgardSet, false)
	c.Assert(incFallbackRPC, Equals, true)

	// 10. getGas RPC failure on vault tx's vin[1] => incomplete.
	gasFailTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("29", 32),
		Hash:   strings.Repeat("29", 32),
		Weight: 800,
		Vin: []btcjson.Vin{
			{Txid: p0, Vout: 0, Sequence: 0xffffffff},
			{Txid: pErrFallback, Vout: 0, Sequence: 0xffffffff},
		},
		Vout: []btcjson.Vout{{Value: btcutil.Amount(40_000).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	_, _, incGasFail, _ := h.client.getTxInWithVaultFee(&gasFailTx, 500, false, batchWithP0, true, asgardSet, true)
	c.Assert(incGasFail, Equals, true)

	// 11. sumVin < sumAllVout (!minerFeeValid) on vault tx => getGasWithMinerFee
	//     returns err=nil, minerFeeValid=false, and vaultStats marks incomplete.
	underflowTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("2a", 32),
		Hash:   strings.Repeat("2a", 32),
		Weight: 600,
		Vin:    []btcjson.Vin{{Txid: p0, Vout: 0, Sequence: 0xffffffff}}, // 50,000 sats
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(80_000).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	_, _, validFee, gasErr := h.client.getGasWithMinerFee(&underflowTx, false, batchWithP0)
	c.Assert(gasErr, IsNil)
	c.Assert(validFee, Equals, false)
	_, _, incUnderflow, _ := h.client.getTxInWithVaultFee(&underflowTx, 500, false, batchWithP0, true, asgardSet, true)
	c.Assert(incUnderflow, Equals, true)

	// 12. Missing tx.Weight on BTC vault tx => incomplete; empty block.Tx => skipped without getblockstats.
	noWeightTx := multiVaultTx
	noWeightTx.Weight = 0
	_, _, incNoWeight, _ := h.client.getTxInWithVaultFee(&noWeightTx, 500, false, batchWithP0, true, asgardSet, true)
	c.Assert(incNoWeight, Equals, true)

	statsBeforeEmpty := h.blockStatsCalls.Load()
	c.Assert(h.client.sendNetworkFeeWithVaultStats(&btcjson.GetBlockVerboseTxResult{Hash: blockHash1, Height: 503}, 503, vaultFeeStats{}), IsNil)
	c.Assert(h.blockStatsCalls.Load(), Equals, statsBeforeEmpty)

	// 13. BCH missing tx.Size => incomplete, and invalid BCH totalfee (btcutil.NewAmount error) => skipped.
	bchH := s.newVaultGuardHarness(c, common.BCHChain)
	defer bchH.close()
	_, bchOtherSPK := bchH.pubKeyScript(otherPub)
	bchP0 := strings.Repeat("41", 32)
	bchH.addParentTx(bchP0, bchH.vaultPub, 50_000)
	bchH.mu.Lock()
	bchBatch := map[string]*btcjson.TxRawResult{bchP0: bchH.rawTxs[bchP0]}
	bchH.mu.Unlock()
	bchNoSize := btcjson.TxRawResult{
		Txid: strings.Repeat("42", 32),
		Hash: strings.Repeat("42", 32),
		Size: 0,
		Vin:  []btcjson.Vin{{Txid: bchP0, Vout: 0, Sequence: 0xffffffff}},
		Vout: []btcjson.Vout{{Value: btcutil.Amount(40_000).ToBTC(), N: 0, ScriptPubKey: bchOtherSPK}},
	}
	bchAsgardSet := map[string]struct{}{strings.ToLower(bchH.vaultAddr.String()): {}}
	_, _, incBCHNoSize, _ := bchH.client.getTxInWithVaultFee(&bchNoSize, 500, false, bchBatch, true, bchAsgardSet, true)
	c.Assert(incBCHNoSize, Equals, true)

	// Verify parseBCHAmountSats rejects NaN, +/-Inf, negative, and out-of-range values
	// deterministically while converting fractional BCH rates like 3 sat/B without truncation.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.00000001, 1e18} {
		_, ok := parseBCHAmountSats(bad)
		c.Assert(ok, Equals, false, Commentf("bad BCH amount %v", bad))
	}
	sats3, ok := parseBCHAmountSats(0.00000003)
	c.Assert(ok, Equals, true)
	c.Assert(sats3, Equals, int64(3))
	sats12, ok := parseBCHAmountSats(0.00000012)
	c.Assert(ok, Equals, true)
	c.Assert(sats12, Equals, int64(12))

	// Both out-of-range totalfee and representable underflow (totalfee < vaultFee) skip cleanly.
	bchBadHash := strings.Repeat("b9", 32)
	bchH.blockStats[bchBadHash] = map[string]any{
		"avgfeerate": 0.00000010,
		"totalfee":   1e18, // explicitly rejected by parseBCHAmountSats before int64 conversion
		"total_size": int64(1000),
	}
	bchBadBlock := &btcjson.GetBlockVerboseTxResult{
		Hash:   bchBadHash,
		Height: 504,
		Tx: []btcjson.TxRawResult{
			{Vin: []btcjson.Vin{{Coinbase: "01"}}},
			{Txid: "v", Vin: []btcjson.Vin{{Txid: bchP0}}, Size: 250},
			{Txid: "m", Vin: []btcjson.Vin{{Txid: "other"}}, Size: 500},
		},
	}
	c.Assert(bchH.client.sendNetworkFeeWithVaultStats(bchBadBlock, 504, vaultFeeStats{txCount: 1, feeSats: 1000, totalSize: 250}), IsNil)
	c.Assert(bchH.drainFees(), HasLen, 0)

	bchUnderflowHash := strings.Repeat("ba", 32)
	bchH.blockStats[bchUnderflowHash] = map[string]any{
		"avgfeerate": 0.00000001,
		"totalfee":   0.00000500, // 500 sats < vaultFee 1000 sats
		"total_size": int64(1000),
	}
	bchUnderflowBlock := *bchBadBlock
	bchUnderflowBlock.Hash = bchUnderflowHash
	bchUnderflowBlock.Height = 505
	c.Assert(bchH.client.sendNetworkFeeWithVaultStats(&bchUnderflowBlock, 505, vaultFeeStats{txCount: 1, feeSats: 1000, totalSize: 250}), IsNil)
	c.Assert(bchH.drainFees(), HasLen, 0)

	// 14. DOGE: totalVSize excludes coinbase vsize; missing Vsize (zero-vault & mixed) skips;
	//     negative residual (zero-vault & mixed) skips without dropping to floor.
	dogeH := s.newVaultGuardHarness(c, common.DOGEChain)
	defer dogeH.close()

	// Coinbase has huge Vsize=10000; single market tx has Vsize=500 and pays 2.5 DOGE (250,000,000 sats).
	// True non-coinbase rate = 250,000,000 / 500 = 500,000 -> rounded up 1 step = 1,000,000.
	// If coinbase vsize were erroneously summed, rate would be 250,000,000 / 10500 = 23,809 -> 500,000.
	dogeCBBlock := &btcjson.GetBlockVerboseTxResult{
		Height: 600,
		Tx: []btcjson.TxRawResult{
			{
				Vin:   []btcjson.Vin{{Coinbase: "01"}},
				Vout:  []btcjson.Vout{{Value: common.DOGEChain.DefaultCoinbase() + 2.5}},
				Vsize: 10_000,
			},
			{
				Vin:   []btcjson.Vin{{Txid: strings.Repeat("51", 32)}},
				Vout:  []btcjson.Vout{{Value: 1.0}},
				Vsize: 500,
			},
		},
	}
	c.Assert(dogeH.client.sendNetworkFeeFromBlockWithVaultStats(dogeCBBlock, vaultFeeStats{}), IsNil)
	dogeFees := dogeH.drainFees()
	c.Assert(dogeFees, HasLen, 1)
	c.Assert(dogeFees[0].TransactionRate, Equals, uint64(1_000_000))

	// Mixed DOGE block with huge coinbase Vsize=10000, vault tx (Vsize=250, fee=2.5 DOGE),
	// market tx (Vsize=500, fee=5.0 DOGE) => exact residual 500,000,000 / 500 = 1,000,000 -> 1,500,000.
	// (Note delta from 1,000,000 is 500,000 == resolution, so seed lastFeeRate=0 first to verify exact rate.)
	dogeH.client.lastFeeRate.Store(0)
	dogeMixedBlock := &btcjson.GetBlockVerboseTxResult{
		Height: 601,
		Tx: []btcjson.TxRawResult{
			{
				Vin:   []btcjson.Vin{{Coinbase: "01"}},
				Vout:  []btcjson.Vout{{Value: common.DOGEChain.DefaultCoinbase() + 7.5}},
				Vsize: 10_000,
			},
			{Vin: []btcjson.Vin{{Txid: "v"}}, Vsize: 250},
			{Vin: []btcjson.Vin{{Txid: "m"}}, Vsize: 500},
		},
	}
	c.Assert(dogeH.client.sendNetworkFeeFromBlockWithVaultStats(dogeMixedBlock, vaultFeeStats{txCount: 1, feeSats: 250_000_000, totalSize: 250}), IsNil)
	dogeFees = dogeH.drainFees()
	c.Assert(dogeFees, HasLen, 1)
	c.Assert(dogeFees[0].TransactionRate, Equals, uint64(1_500_000))

	// Zero-vault DOGE block with missing Vsize (totalVSize == 0) skips cleanly without div-by-zero.
	c.Assert(dogeH.client.sendNetworkFeeFromBlockWithVaultStats(&btcjson.GetBlockVerboseTxResult{
		Height: 602,
		Tx: []btcjson.TxRawResult{
			{Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: common.DOGEChain.DefaultCoinbase() + 1.0}}},
			{Vin: []btcjson.Vin{{Txid: "m"}}, Vsize: 0},
		},
	}, vaultFeeStats{}), IsNil)
	c.Assert(dogeH.drainFees(), HasLen, 0)
	c.Assert(dogeH.client.lastFeeRate.Load(), Equals, uint64(1_500_000))

	// Mixed DOGE block where one market tx has Vsize == 0 skips cleanly.
	// Use 3.5 DOGE excess so removing the per-tx Vsize guard would compute (1.0 DOGE / 500 = 200_000 -> 500_000),
	// crossing the 500_000 resolution deadband from lastFeeRate=1_500_000 and failing the assertion.
	c.Assert(dogeH.client.sendNetworkFeeFromBlockWithVaultStats(&btcjson.GetBlockVerboseTxResult{
		Height: 603,
		Tx: []btcjson.TxRawResult{
			{Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: common.DOGEChain.DefaultCoinbase() + 3.5}}},
			{Vin: []btcjson.Vin{{Txid: "v"}}, Vsize: 250},
			{Vin: []btcjson.Vin{{Txid: "m1"}}, Vsize: 500},
			{Vin: []btcjson.Vin{{Txid: "m2"}}, Vsize: 0},
		},
	}, vaultFeeStats{txCount: 1, feeSats: 250_000_000, totalSize: 250}), IsNil)
	c.Assert(dogeH.drainFees(), HasLen, 0)
	c.Assert(dogeH.client.lastFeeRate.Load(), Equals, uint64(1_500_000))

	// Negative DOGE residual on zero-vault block (miner under-claim) skips without dropping to floor.
	c.Assert(dogeH.client.sendNetworkFeeFromBlockWithVaultStats(&btcjson.GetBlockVerboseTxResult{
		Height: 604,
		Tx: []btcjson.TxRawResult{
			{Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: common.DOGEChain.DefaultCoinbase() - 1.0}}},
			{Vin: []btcjson.Vin{{Txid: "m"}}, Vsize: 500},
		},
	}, vaultFeeStats{}), IsNil)
	c.Assert(dogeH.drainFees(), HasLen, 0)
	c.Assert(dogeH.client.lastFeeRate.Load(), Equals, uint64(1_500_000))

	// Negative DOGE residual on mixed block (coinbase < DefaultCoinbase + vaultFee) skips without dropping to floor.
	c.Assert(dogeH.client.sendNetworkFeeFromBlockWithVaultStats(&btcjson.GetBlockVerboseTxResult{
		Height: 605,
		Tx: []btcjson.TxRawResult{
			{Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: common.DOGEChain.DefaultCoinbase() + 1.0}}},
			{Vin: []btcjson.Vin{{Txid: "v"}}, Vsize: 250},
			{Vin: []btcjson.Vin{{Txid: "m"}}, Vsize: 500},
		},
	}, vaultFeeStats{txCount: 1, feeSats: 250_000_000, totalSize: 250}), IsNil)
	c.Assert(dogeH.drainFees(), HasLen, 0)
	c.Assert(dogeH.client.lastFeeRate.Load(), Equals, uint64(1_500_000))
}

func (s *CoverageBackfillSuite) TestVaultFeeStatsBareMultisigSenderIsMarket(c *C) {
	h := s.newVaultGuardHarness(c, common.BTCChain)
	defer h.close()

	vaultPK, err := h.vaultPub.Secp256K1()
	c.Assert(err, IsNil)
	attackerPriv, err := btcec.NewPrivateKey(btcec.S256())
	c.Assert(err, IsNil)

	// Build a bare 1-of-2 multisig output naming the Asgard vault pubkey first.
	multisigScript, err := btctxscript.NewScriptBuilder().
		AddOp(btctxscript.OP_1).
		AddData(vaultPK.SerializeCompressed()).
		AddData(attackerPriv.PubKey().SerializeCompressed()).
		AddOp(btctxscript.OP_2).
		AddOp(btctxscript.OP_CHECKMULTISIG).
		Script()
	c.Assert(err, IsNil)
	multisigHex := hex.EncodeToString(multisigScript)
	c.Assert(h.client.isValidUTXO(multisigHex), Equals, false)

	parentID := strings.Repeat("71", 32)
	h.mu.Lock()
	h.rawTxs[parentID] = &btcjson.TxRawResult{
		Txid: parentID,
		Hash: parentID,
		Vout: []btcjson.Vout{{
			Value: 1.0,
			N:     0,
			ScriptPubKey: btcjson.ScriptPubKeyResult{
				Type:      "multisig",
				Hex:       multisigHex,
				Addresses: []string{h.vaultAddr.String()},
			},
		}},
	}
	h.mu.Unlock()

	_, destSPK := h.pubKeyScript(ttypes.GetRandomPubKey())
	spoofTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("72", 32),
		Hash:   strings.Repeat("72", 32),
		Size:   250,
		Vsize:  250,
		Weight: 1000,
		Vin:    []btcjson.Vin{{Txid: parentID, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: 0.9999, N: 0, ScriptPubKey: destSPK}},
	}

	blkHash := strings.Repeat("73", 32)
	blk := &btcjson.GetBlockVerboseTxResult{
		Hash:   blkHash,
		Height: 500,
		Tx: []btcjson.TxRawResult{
			{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
			spoofTx,
		},
	}
	h.blockHashes[500] = blkHash
	h.blocks[blkHash] = blk
	h.blockStats[blkHash] = map[string]any{
		"avgfeerate":   int64(40),
		"totalfee":     int64(10_000),
		"total_weight": int64(1000),
	}

	_, vs, err := h.client.extractTxsWithVaultFees(blk, true)
	c.Assert(err, IsNil)
	c.Assert(vs.incomplete, Equals, false)
	c.Assert(vs.txCount, Equals, 0)

	_, err = h.client.FetchTxs(500, 500)
	c.Assert(err, IsNil)
	got := h.drainFees()
	c.Assert(got, HasLen, 1)
	c.Assert(got[0].TransactionRate, Equals, uint64(40))
}

func (s *CoverageBackfillSuite) TestSendNetworkFeeUsesScannedBlockHash(c *C) {
	// 1. FetchTxs must query getblockstats by scanned block.Hash without a second getblockhash RPC.
	h := s.newVaultGuardHarness(c, common.BTCChain)
	defer h.close()

	hashA := strings.Repeat("81", 32)
	hashB := strings.Repeat("82", 32)
	otherPub := ttypes.GetRandomPubKey()
	_, otherSPK := h.pubKeyScript(otherPub)
	pMkt := strings.Repeat("83", 32)
	h.addParentTx(pMkt, otherPub, 100_000)

	mktTx := btcjson.TxRawResult{
		Txid:   strings.Repeat("84", 32),
		Hash:   strings.Repeat("84", 32),
		Size:   250,
		Vsize:  250,
		Weight: 1000,
		Vin:    []btcjson.Vin{{Txid: pMkt, Vout: 0, Sequence: 0xffffffff}},
		Vout:   []btcjson.Vout{{Value: btcutil.Amount(80_000).ToBTC(), N: 0, ScriptPubKey: otherSPK}},
	}
	h.blocks[hashA] = &btcjson.GetBlockVerboseTxResult{
		Hash:   hashA,
		Height: 500,
		Tx: []btcjson.TxRawResult{
			{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
			mktTx,
		},
	}
	h.blockStats[hashA] = map[string]any{"avgfeerate": int64(80), "totalfee": int64(20_000), "total_weight": int64(1000)}
	h.blockStats[hashB] = map[string]any{"avgfeerate": int64(999), "totalfee": int64(250_000), "total_weight": int64(1000)}
	h.blockHashOverride = func(_ int64, callNum int64) string {
		if callNum == 1 {
			return hashA
		}
		return hashB
	}

	_, err := h.client.FetchTxs(500, 500)
	c.Assert(err, IsNil)
	c.Assert(h.blockHashCalls.Load(), Equals, int64(1))
	h.mu.Lock()
	c.Assert(h.blockStatsHashes, DeepEquals, []string{hashA})
	h.mu.Unlock()
	fees := h.drainFees()
	c.Assert(fees, HasLen, 1)
	c.Assert(fees[0].TransactionRate, Equals, uint64(80))

	// 2. Catch-up block outside ObservationFlexibilityBlocks skips both Asgard lookup and getblockstats.
	catchup := s.newVaultGuardHarness(c, common.BTCChain)
	defer catchup.close()
	catchupHash := strings.Repeat("85", 32)
	catchup.blockHashes[100] = catchupHash
	catchup.blocks[catchupHash] = &btcjson.GetBlockVerboseTxResult{
		Hash:   catchupHash,
		Height: 100,
		Tx: []btcjson.TxRawResult{
			{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
		},
	}
	_, err = catchup.client.FetchTxs(100, 200)
	c.Assert(err, IsNil)
	c.Assert(catchup.pubkeysCalls.Load(), Equals, int64(0))
	c.Assert(catchup.blockStatsCalls.Load(), Equals, int64(0))
	c.Assert(catchup.drainFees(), HasLen, 0)

	// 3. BCH mixed block decodes BCHN decimal totalfee / total_size via btcutil.NewAmount.
	bch := s.newVaultGuardHarness(c, common.BCHChain)
	defer bch.close()
	_, bchOtherSPK := bch.pubKeyScript(otherPub)
	pVaultBCH := strings.Repeat("86", 32)
	pMktBCH := strings.Repeat("87", 32)
	bch.addParentTx(pVaultBCH, bch.vaultPub, 50_000)
	bch.addParentTx(pMktBCH, otherPub, 50_000)
	// Vault fee = 7,500 sats, size = 250 B; market fee = 5,000 sats, size = 500 B => exact 10 sat/B.
	bchHash := strings.Repeat("88", 32)
	bch.blockHashes[500] = bchHash
	bch.blocks[bchHash] = &btcjson.GetBlockVerboseTxResult{
		Hash:   bchHash,
		Height: 500,
		Tx: []btcjson.TxRawResult{
			{Txid: strings.Repeat("00", 32), Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: 6.25}}},
			{
				Txid: strings.Repeat("89", 32),
				Hash: strings.Repeat("89", 32),
				Size: 250,
				Vin:  []btcjson.Vin{{Txid: pVaultBCH, Vout: 0, Sequence: 0xffffffff}},
				Vout: []btcjson.Vout{{Value: btcutil.Amount(42_500).ToBTC(), N: 0, ScriptPubKey: bchOtherSPK}},
			},
			{
				Txid: strings.Repeat("8a", 32),
				Hash: strings.Repeat("8a", 32),
				Size: 500,
				Vin:  []btcjson.Vin{{Txid: pMktBCH, Vout: 0, Sequence: 0xffffffff}},
				Vout: []btcjson.Vout{{Value: btcutil.Amount(45_000).ToBTC(), N: 0, ScriptPubKey: bchOtherSPK}},
			},
		},
	}
	bch.blockStats[bchHash] = map[string]any{
		"avgfeerate": 0.00000016, // 16 sat/B raw average before subtracting 30 sat/B vault tx
		"totalfee":   0.00012500, // 12,500 sats in BCHN decimal BCH
		"total_size": int64(750),
	}
	_, err = bch.client.FetchTxs(500, 500)
	c.Assert(err, IsNil)
	bchFees := bch.drainFees()
	c.Assert(bchFees, HasLen, 1)
	c.Assert(bchFees[0].TransactionRate, Equals, uint64(10))
}
