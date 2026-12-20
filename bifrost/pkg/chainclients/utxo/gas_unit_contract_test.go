package utxo

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/btcec"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcutil"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/gascontract"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss"
	bchtxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/bchd-txscript"
	dogetxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/dogd-txscript"
	ltctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/ltcd-txscript"
	btctxscript "gitlab.com/thorchain/thornode/v3/bifrost/txscript/txscript"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	mem "gitlab.com/thorchain/thornode/v3/x/thorchain/memo"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// GasUnitContractSuite runs market fee rates through the whole THORNode <->
// bifrost gas-unit contract with the real code on both sides: the network fee
// the scanner posts, THORNode's GasMgr, and buildTx. Each side's unit tests
// use hand-set values in its own units; !3925 shipped THORNode reading
// TransactionFeeRate in GetGasUnits units while bifrost still posted 1e8 units.
type GasUnitContractSuite struct {
	keys *thorclient.Keys
}

var _ = Suite(&GasUnitContractSuite{})

func (s *GasUnitContractSuite) SetUpSuite(c *C) {
	types2.SetupConfigForTest()
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	kb := cKeys.NewInMemory(codec.NewProtoCodec(registry))
	_, _, err := kb.NewMnemonic(bob, cKeys.English, cmd.THORChainHDPath, password, hd.Secp256k1)
	c.Assert(err, IsNil)
	s.keys = thorclient.NewKeysWithKeybase(kb, bob, password)
}

// TestGasUnitContract checks the scanner's sats/vbyte comes back as the fee
// rate buildTx pays: at least the observed rate and at most THORNode's 1.5x
// buffer on it, within the MaxGas THORNode reserved.
func (s *GasUnitContractSuite) TestGasUnitContract(c *C) {
	config.Init()
	chains := config.GetBifrost().GetChains()

	// Market fee rates in sats/vbyte, high enough that 1.5x of them clears the
	// 1,000 sat minimum relay fee buildTx floors at. DOGE posts from the block
	// and always rounds up to its next 500,000 sats/vbyte resolution step, so
	// its rate sits one below a step and may be posted one sat high; the next
	// step up is already clamped by max_sats_per_vbyte.
	for _, tc := range []struct {
		chain   common.Chain
		satsPer uint64
		roundUp uint64
	}{
		{common.BTCChain, 10, 0},
		{common.BTCChain, 120, 0},
		{common.LTCChain, 35, 0},
		{common.LTCChain, 400, 0},
		{common.BCHChain, 5, 0},
		{common.BCHChain, 40, 0},
		{common.DOGEChain, 499_999, 1},
	} {
		comment := Commentf("%s at %d sats/vbyte", tc.chain, tc.satsPer)
		client, server, utxo, script := s.newClient(c, chains[tc.chain], tc.satsPer)

		// 1. bifrost scanner: post the network fee for a block at this rate
		feeQueue := make(chan common.NetworkFee, 1)
		client.globalNetworkFeeQueue = feeQueue
		if tc.chain.Equals(common.DOGEChain) {
			c.Assert(client.sendNetworkFeeFromBlock(blockAtFeeRate(tc.chain, tc.satsPer)), IsNil, comment)
		} else {
			c.Assert(client.sendNetworkFee(100), IsNil, comment)
		}
		c.Assert(feeQueue, HasLen, 1, comment)
		networkFee := <-feeQueue

		// 2. THORNode: GasMgr turns the stored network fee into MaxGas and GasRate
		maxGas, gasRate, err := gascontract.GasDetails(networkFee)
		c.Assert(err, IsNil, comment)

		// 3. bifrost client: build the outbound THORNode scheduled with them
		to, err := types2.GetRandomPubKey().GetAddress(tc.chain)
		c.Assert(err, IsNil)
		inHash := types2.GetRandomTxHash()
		redeemTx, _, err := client.buildTx(stypes.TxOutItem{
			Chain:       tc.chain,
			ToAddress:   to,
			VaultPubKey: client.nodePubKey,
			Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(common.One))),
			MaxGas:      common.Gas{maxGas},
			GasRate:     gasRate,
			InHash:      inHash,
			Memo:        mem.NewOutboundMemo(inHash).String(),
		}, script, 0)
		server.Close()
		c.Assert(err, IsNil, comment)

		// 4. the fee pays about the observed rate, within what THORNode reserved
		var out int64
		for _, o := range redeemTx.TxOut {
			out += o.Value
		}
		inbound, err := btcutil.NewAmount(utxo.Amount)
		c.Assert(err, IsNil)
		fee := int64(inbound) - out
		// customer, change back to the vault, memo
		c.Assert(redeemTx.TxOut, HasLen, 3, comment)
		size := client.estimateTxSize([]btcjson.ListUnspentResult{utxo}, [][]byte{redeemTx.TxOut[2].PkScript}, redeemTx.TxOut[0].PkScript, script)
		rate := uint64(fee / size)
		detail := fmt.Sprintf("%s at %d sats/vbyte: posted rate %d (size %d), THORNode GasRate %d MaxGas %s",
			tc.chain, tc.satsPer, networkFee.TransactionRate, networkFee.TransactionSize, gasRate, maxGas)
		maxRate := (tc.satsPer + tc.roundUp) * 3 / 2
		c.Check(rate >= tc.satsPer && rate <= maxRate, Equals, true,
			Commentf("fee %d sats for %d vbytes is %d sats/vbyte, want [%d, %d]: %s", fee, size, rate, tc.satsPer, maxRate, detail))
		c.Check(uint64(fee) <= maxGas.Amount.Uint64(), Equals, true,
			Commentf("fee %d sats exceeds MaxGas: %s", fee, detail))
	}
}

// TestZECGasUnitContract checks ZEC, whose signer ignores GasRate and pays the
// ZIP-317 conventional fee: the MaxGas THORNode derives from the static fee
// the scanner posts must cover the fee of the largest outbound buildTx makes.
func (s *GasUnitContractSuite) TestZECGasUnitContract(c *C) {
	config.Init()
	client, server, _, _ := s.newClient(c, config.GetBifrost().GetChains()[common.ZECChain], 0)
	defer server.Close()

	// 1. bifrost scanner: ZEC posts its static fee from any block
	feeQueue := make(chan common.NetworkFee, 1)
	client.globalNetworkFeeQueue = feeQueue
	c.Assert(client.sendNetworkFeeFromBlock(&btcjson.GetBlockVerboseTxResult{Height: 1201}), IsNil)
	c.Assert(feeQueue, HasLen, 1)
	networkFee := <-feeQueue

	// 2. THORNode: GasMgr turns the stored network fee into MaxGas
	maxGas, gasRate, err := gascontract.GasDetails(networkFee)
	c.Assert(err, IsNil)

	// 3. bifrost client: the largest outbound spends the most inputs with the longest
	// memo the signer carries (14 actions) and locks value in its 9 continuation
	// outputs. THORNode reserves MaxGas in the vault beyond the payment, so MaxGas
	// must fund both.
	inputs := int(client.getMaximumUtxosToSpend())
	memo := mem.NewOutboundMemo(types2.GetRandomTxHash()).String()
	long := memo + "|" + strings.Repeat("x", constants.MaxMemoSize-len(memo)-1)
	longScripts, err := zecMemoScripts(long)
	c.Assert(err, IsNil)
	fee := uint64(zecFee(inputs, longScripts))
	cost := fee + uint64(len(longScripts)-1)*uint64(common.ZECChain.P2WPKHOutputValue())
	detail := fmt.Sprintf("ZEC: posted rate %d (size %d), THORNode GasRate %d MaxGas %s, %d inputs and a %d-byte memo: fee %d, with continuation value %d",
		networkFee.TransactionRate, networkFee.TransactionSize, gasRate, maxGas, inputs, len(long), fee, cost)
	c.Check(fee, Equals, uint64(1000*max(inputs, 14)), Commentf("%s", detail))
	c.Check(cost <= maxGas.Amount.Uint64() && maxGas.Amount.Uint64() <= 2*cost, Equals, true,
		Commentf("MaxGas should fund the fee and continuation value without reserving 2x: %s", detail))

	// 4. a plain outbound memo fits too
	memoScripts, err := zecMemoScripts(memo)
	c.Assert(err, IsNil)
	plain := uint64(zecFee(inputs, memoScripts))
	c.Check(plain <= maxGas.Amount.Uint64(), Equals, true, Commentf("fee %d for %q: %s", plain, memo, detail))
}

// newClient starts a mock daemon and THORNode serving a block at satsPer
// sats/vbyte and one 10-coin vault UTXO, and returns a client for cfg's chain
// with that UTXO and the vault script.
func (s *GasUnitContractSuite) newClient(c *C, cfg config.BifrostChainConfiguration, satsPer uint64) (*Client, *httptest.Server, btcjson.ListUnspentResult, []byte) {
	chain := cfg.ChainID
	m := GetMetricForTest(c, chain)
	var utxo btcjson.ListUnspentResult
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet { // THORNode: no mimir overrides
			_, err := rw.Write([]byte("-1"))
			c.Check(err, IsNil)
			return
		}
		body, err := io.ReadAll(req.Body)
		c.Check(err, IsNil)
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		c.Check(json.Unmarshal(body, &r), IsNil)
		var result any
		switch r.Method {
		case "getnetworkinfo":
			result = map[string]any{"relayfee": 0.00001}
		case "getblockhash":
			result = strings.Repeat("0", 63) + "1"
		case "getblockstats":
			if chain.Equals(common.BCHChain) {
				result = map[string]any{"avgfeerate": float64(satsPer) / common.One} // BCH per byte
			} else {
				result = map[string]any{"avgfeerate": satsPer}
			}
		case "listunspent":
			result = []btcjson.ListUnspentResult{utxo}
		}
		buf, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": result})
		c.Check(err, IsNil)
		_, err = rw.Write(buf)
		c.Check(err, IsNil)
	}))

	cfg.RPCHost = server.Listener.Addr().String()
	cfg.UserName = bob
	cfg.Password = password
	cfg.BlockScanner.StartBlockHeight = 1
	cfg.BlockScanner.DBPath = "" // in-memory scanner storage
	bridge, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:      "thorchain",
		ChainHost:    server.Listener.Addr().String(),
		SignerName:   bob,
		SignerPasswd: password,
	}, m, s.keys)
	c.Assert(err, IsNil)
	client, err := NewClient(s.keys, cfg, nil, bridge, m)
	c.Assert(err, IsNil)

	addr, err := client.nodePubKey.GetAddress(chain)
	c.Assert(err, IsNil)
	script, err := client.getSourceScript(stypes.TxOutItem{VaultPubKey: client.nodePubKey, Chain: chain})
	c.Assert(err, IsNil)
	utxo = btcjson.ListUnspentResult{
		TxID: strings.Repeat("ab", 32), Address: addr.String(), ScriptPubKey: hex.EncodeToString(script),
		Amount: 10, Confirmations: 10, Spendable: true,
	}
	return client, server, utxo, script
}

// blockAtFeeRate is a block whose one transaction paid satsPer sats/vbyte.
func blockAtFeeRate(chain common.Chain, satsPer uint64) *btcjson.GetBlockVerboseTxResult {
	const vsize = 1_000
	fees := btcutil.Amount(satsPer * vsize).ToBTC()
	return &btcjson.GetBlockVerboseTxResult{
		Height: 1201,
		Tx: []btcjson.TxRawResult{
			{Vin: []btcjson.Vin{{Coinbase: "01"}}, Vout: []btcjson.Vout{{Value: chain.DefaultCoinbase() + fees}}},
			{Vin: []btcjson.Vin{{Txid: strings.Repeat("cd", 32)}}, Vsize: vsize},
		},
	}
}

type localTssKeyManager struct {
	tss.ThorchainKeyManager
	keys map[common.PubKey]*btcec.PrivateKey
}

func (m localTssKeyManager) RemoteSign(msg []byte, _ common.SigningAlgo, poolPubKey string, _ int64) ([]byte, []byte, error) {
	priv, ok := m.keys[common.PubKey(poolPubKey)]
	if !ok {
		return nil, nil, fmt.Errorf("unknown local tss key %s", poolPubKey)
	}
	sig, err := priv.Sign(msg)
	if err != nil {
		return nil, nil, err
	}
	raw := make([]byte, 64)
	sig.R.FillBytes(raw[:32])
	sig.S.FillBytes(raw[32:])
	return raw, nil, nil
}

type minedBlockRecord struct {
	block       *btcjson.GetBlockVerboseTxResult
	totalFee    int64
	totalSize   int64
	totalWeight int64
}

type feeContractHarness struct {
	c          *C
	chain      common.Chain
	client     *Client
	server     *httptest.Server
	feeQueue   chan common.NetworkFee
	vaultPub   common.PubKey
	vaultAddr  common.Address
	retirePub  common.PubKey
	retireAddr common.Address

	mu                 sync.Mutex
	tipHeight          int64
	utxos              []btcjson.ListUnspentResult
	rawTxs             map[string]*btcjson.TxRawResult
	blockHashes        map[int64]string
	blocksByHash       map[string]*minedBlockRecord
	getBlockStatsCalls atomic.Int64
	nextID             int
}

func (s *GasUnitContractSuite) newFeeContractHarness(c *C, chain common.Chain) *feeContractHarness {
	config.Init()
	cfg := config.GetBifrost().GetChains()[chain]
	m := GetMetricForTest(c, chain)

	retirePriv, err := btcec.NewPrivateKey(btcec.S256())
	c.Assert(err, IsNil)
	retirePub, err := bech32AccountPubKey(retirePriv)
	c.Assert(err, IsNil)
	retireAddr, err := retirePub.GetAddress(chain)
	c.Assert(err, IsNil)

	h := &feeContractHarness{
		c:            c,
		chain:        chain,
		feeQueue:     make(chan common.NetworkFee, 32),
		retirePub:    retirePub,
		retireAddr:   retireAddr,
		tipHeight:    100,
		rawTxs:       make(map[string]*btcjson.TxRawResult),
		blockHashes:  make(map[int64]string),
		blocksByHash: make(map[string]*minedBlockRecord),
	}

	handleOneRPC := func(method string, params []json.RawMessage) (any, any) {
		switch method {
		case "getnetworkinfo":
			return map[string]any{"relayfee": 0.00001}, nil
		case "getblockcount":
			h.mu.Lock()
			tip := h.tipHeight
			h.mu.Unlock()
			return tip, nil
		case "getblockhash":
			var height int64
			c.Assert(json.Unmarshal(params[0], &height), IsNil)
			h.mu.Lock()
			hash, ok := h.blockHashes[height]
			h.mu.Unlock()
			if !ok {
				return nil, map[string]any{"code": -8, "message": fmt.Sprintf("block height %d not found", height)}
			}
			return hash, nil
		case "getblock":
			var hash string
			c.Assert(json.Unmarshal(params[0], &hash), IsNil)
			h.mu.Lock()
			rec, ok := h.blocksByHash[hash]
			h.mu.Unlock()
			if !ok {
				return nil, map[string]any{"code": -5, "message": fmt.Sprintf("block %s not found", hash)}
			}
			return rec.block, nil
		case "getblockstats":
			h.getBlockStatsCalls.Add(1)
			var hash string
			c.Assert(json.Unmarshal(params[0], &hash), IsNil)
			h.mu.Lock()
			rec, ok := h.blocksByHash[hash]
			h.mu.Unlock()
			if !ok {
				return nil, map[string]any{"code": -5, "message": fmt.Sprintf("blockstats %s not found", hash)}
			}
			if chain.Equals(common.BCHChain) {
				var avgRate int64
				if rec.totalSize > 0 {
					avgRate = rec.totalFee / rec.totalSize
				}
				return map[string]any{
					"avgfeerate": float64(avgRate) / common.One,
					"totalfee":   float64(rec.totalFee) / common.One,
					"total_size": rec.totalSize,
				}, nil
			}
			var avgRate int64
			if rec.totalWeight > 0 {
				avgRate = (rec.totalFee * 4) / rec.totalWeight
			}
			return map[string]any{
				"avgfeerate":   avgRate,
				"totalfee":     rec.totalFee,
				"total_weight": rec.totalWeight,
			}, nil
		case "getrawtransaction":
			var txid string
			c.Assert(json.Unmarshal(params[0], &txid), IsNil)
			h.mu.Lock()
			tx, ok := h.rawTxs[txid]
			h.mu.Unlock()
			if !ok {
				return nil, map[string]any{"code": -5, "message": fmt.Sprintf("tx %s not found", txid)}
			}
			return tx, nil
		case "listunspent":
			h.mu.Lock()
			out := append([]btcjson.ListUnspentResult(nil), h.utxos...)
			h.mu.Unlock()
			return out, nil
		case "createwallet", "loadwallet", "importaddress", "importdescriptors", "getdescriptorinfo":
			return nil, nil
		default:
			return nil, map[string]any{"code": -32601, "message": "unsupported method: " + method}
		}
	}

	h.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet {
			switch {
			case req.RequestURI == "/thorchain/vaults/pubkeys":
				resp := map[string]any{
					"asgard": []map[string]any{
						{"pub_key": h.vaultPub.String()},
					},
					"inactive": []map[string]any{
						{"pub_key": h.retirePub.String()},
					},
				}
				buf, marshalErr := json.Marshal(resp)
				c.Check(marshalErr, IsNil)
				_, writeErr := rw.Write(buf)
				c.Check(writeErr, IsNil)
			default:
				_, writeErr := rw.Write([]byte("-1"))
				c.Check(writeErr, IsNil)
			}
			return
		}

		body, readErr := io.ReadAll(req.Body)
		c.Check(readErr, IsNil)
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var batch []struct {
				ID     json.RawMessage   `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			c.Check(json.Unmarshal(trimmed, &batch), IsNil)
			responses := make([]map[string]any, len(batch))
			for i, item := range batch {
				res, rpcErr := handleOneRPC(item.Method, item.Params)
				responses[i] = map[string]any{"jsonrpc": "2.0", "id": item.ID, "result": res, "error": rpcErr}
			}
			buf, marshalErr := json.Marshal(responses)
			c.Check(marshalErr, IsNil)
			_, writeErr := rw.Write(buf)
			c.Check(writeErr, IsNil)
			return
		}

		var single struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		c.Check(json.Unmarshal(trimmed, &single), IsNil)
		res, rpcErr := handleOneRPC(single.Method, single.Params)
		buf, marshalErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": single.ID, "result": res, "error": rpcErr})
		c.Check(marshalErr, IsNil)
		_, writeErr := rw.Write(buf)
		c.Check(writeErr, IsNil)
	}))

	cfg.RPCHost = h.server.Listener.Addr().String()
	cfg.UserName = bob
	cfg.Password = password
	cfg.BlockScanner.StartBlockHeight = 1
	cfg.BlockScanner.ObservationFlexibilityBlocks = 5
	cfg.BlockScanner.DBPath = ""
	cfg.UTXO.TransactionBatchSize = 500
	cfg.UTXO.MinUTXOConfirmations = 1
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
	client.tssKeySigner = localTssKeyManager{
		keys: map[common.PubKey]*btcec.PrivateKey{
			retirePub: retirePriv,
		},
	}
	// Prevent background consolidateUTXOs goroutines from racing with mock RPCs.
	client.consolidateInProgress.Store(true)

	h.client = client
	h.vaultPub = client.nodePubKey
	h.vaultAddr, err = client.nodePubKey.GetAddress(chain)
	c.Assert(err, IsNil)
	return h
}

func (h *feeContractHarness) close() {
	h.server.Close()
}

func (h *feeContractHarness) nextTxID(prefix byte) string {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.mu.Unlock()
	return fmt.Sprintf("%02x%062x", prefix, id)
}

func (h *feeContractHarness) scriptPubKeyResult(pkScript []byte) btcjson.ScriptPubKeyResult {
	scriptHex := hex.EncodeToString(pkScript)
	if len(pkScript) > 0 && pkScript[0] == 0x6a {
		return btcjson.ScriptPubKeyResult{
			Type: "nulldata",
			Hex:  scriptHex,
		}
	}
	var scriptType string
	var addrs []string
	switch h.chain {
	case common.BTCChain:
		sc, extracted, _, err := btctxscript.ExtractPkScriptAddrs(pkScript, h.client.getChainCfgBTC())
		h.c.Assert(err, IsNil)
		switch sc {
		case btctxscript.WitnessV0PubKeyHashTy:
			scriptType = "witness_v0_keyhash"
		case btctxscript.PubKeyHashTy:
			scriptType = "pubkeyhash"
		default:
			scriptType = sc.String()
		}
		for _, a := range extracted {
			addrs = append(addrs, a.String())
		}
	case common.LTCChain:
		sc, extracted, _, err := ltctxscript.ExtractPkScriptAddrs(pkScript, h.client.getChainCfgLTC())
		h.c.Assert(err, IsNil)
		switch sc {
		case ltctxscript.WitnessV0PubKeyHashTy:
			scriptType = "witness_v0_keyhash"
		case ltctxscript.PubKeyHashTy:
			scriptType = "pubkeyhash"
		default:
			scriptType = sc.String()
		}
		for _, a := range extracted {
			addrs = append(addrs, a.String())
		}
	case common.BCHChain:
		sc, extracted, _, err := bchtxscript.ExtractPkScriptAddrs(pkScript, h.client.getChainCfgBCH())
		h.c.Assert(err, IsNil)
		switch sc {
		case bchtxscript.PubKeyHashTy:
			scriptType = "pubkeyhash"
		default:
			scriptType = sc.String()
		}
		for _, a := range extracted {
			addrs = append(addrs, a.String())
		}
	case common.DOGEChain:
		sc, extracted, _, err := dogetxscript.ExtractPkScriptAddrs(pkScript, h.client.getChainCfgDOGE())
		h.c.Assert(err, IsNil)
		switch sc {
		case dogetxscript.PubKeyHashTy:
			scriptType = "pubkeyhash"
		default:
			scriptType = sc.String()
		}
		for _, a := range extracted {
			addrs = append(addrs, a.String())
		}
	default:
		h.c.Fatalf("unsupported test chain: %s", h.chain)
	}
	return btcjson.ScriptPubKeyResult{
		Type:      scriptType,
		Hex:       scriptHex,
		Addresses: addrs,
	}
}

func (h *feeContractHarness) registerVaultUTXO(vaultPub common.PubKey, amountSats int64) btcjson.ListUnspentResult {
	addr, err := vaultPub.GetAddress(h.chain)
	h.c.Assert(err, IsNil)
	script, err := h.client.getSourceScript(stypes.TxOutItem{VaultPubKey: vaultPub, Chain: h.chain})
	h.c.Assert(err, IsNil)
	txid := h.nextTxID(0xaa)
	parent := &btcjson.TxRawResult{
		Txid: txid,
		Hash: txid,
		Vout: []btcjson.Vout{
			{
				Value:        btcutil.Amount(amountSats).ToBTC(),
				N:            0,
				ScriptPubKey: h.scriptPubKeyResult(script),
			},
		},
	}
	h.mu.Lock()
	h.rawTxs[txid] = parent
	h.mu.Unlock()
	return btcjson.ListUnspentResult{
		TxID:          txid,
		Vout:          0,
		Address:       addr.String(),
		ScriptPubKey:  hex.EncodeToString(script),
		Amount:        btcutil.Amount(amountSats).ToBTC(),
		Confirmations: 10,
		Spendable:     true,
	}
}

func (h *feeContractHarness) signVaultTx(txOut stypes.TxOutItem, utxos []btcjson.ListUnspentResult) (btcjson.TxRawResult, int64) {
	h.mu.Lock()
	h.utxos = append([]btcjson.ListUnspentResult(nil), utxos...)
	h.mu.Unlock()

	raw, _, _, err := h.client.SignTx(txOut, 100)
	h.c.Assert(err, IsNil)
	h.c.Assert(len(raw) > 0, Equals, true)

	msgTx := wire.NewMsgTx(wire.TxVersion)
	h.c.Assert(msgTx.Deserialize(bytes.NewReader(raw)), IsNil)

	txid := msgTx.TxHash().String()
	size := msgTx.SerializeSize()
	stripped := msgTx.SerializeSizeStripped()
	weight := 3*stripped + size
	vsize := (weight + 3) / 4

	var sumVin int64
	vins := make([]btcjson.Vin, len(msgTx.TxIn))
	for i, in := range msgTx.TxIn {
		vin := btcjson.Vin{
			Txid:     in.PreviousOutPoint.Hash.String(),
			Vout:     in.PreviousOutPoint.Index,
			Sequence: in.Sequence,
		}
		if len(in.SignatureScript) > 0 {
			vin.ScriptSig = &btcjson.ScriptSig{Hex: hex.EncodeToString(in.SignatureScript)}
		}
		if len(in.Witness) > 0 {
			vin.Witness = make([]string, len(in.Witness))
			for j, w := range in.Witness {
				vin.Witness[j] = hex.EncodeToString(w)
			}
		}
		vins[i] = vin

		h.mu.Lock()
		parent := h.rawTxs[vin.Txid]
		h.mu.Unlock()
		h.c.Assert(parent, NotNil)
		amt, amtErr := btcutil.NewAmount(parent.Vout[vin.Vout].Value)
		h.c.Assert(amtErr, IsNil)
		sumVin += int64(amt)
	}

	var sumVout int64
	vouts := make([]btcjson.Vout, len(msgTx.TxOut))
	for i, o := range msgTx.TxOut {
		sumVout += o.Value
		vouts[i] = btcjson.Vout{
			Value:        btcutil.Amount(o.Value).ToBTC(),
			N:            uint32(i),
			ScriptPubKey: h.scriptPubKeyResult(o.PkScript),
		}
	}

	txRaw := btcjson.TxRawResult{
		Txid:   txid,
		Hash:   txid,
		Size:   int32(size),
		Vsize:  int32(vsize),
		Weight: int32(weight),
		Vin:    vins,
		Vout:   vouts,
	}
	return txRaw, sumVin - sumVout
}

func (h *feeContractHarness) makeMarketTx(feeSats, size, weight, vsize int64) (btcjson.TxRawResult, int64) {
	senderPub := types2.GetRandomPubKey()
	senderScript, err := h.client.getSourceScript(stypes.TxOutItem{VaultPubKey: senderPub, Chain: h.chain})
	h.c.Assert(err, IsNil)
	recipientPub := types2.GetRandomPubKey()
	recipientScript, err := h.client.getSourceScript(stypes.TxOutItem{VaultPubKey: recipientPub, Chain: h.chain})
	h.c.Assert(err, IsNil)

	parentID := h.nextTxID(0xbb)
	inVal := int64(common.One) + feeSats
	h.mu.Lock()
	h.rawTxs[parentID] = &btcjson.TxRawResult{
		Txid: parentID,
		Hash: parentID,
		Vout: []btcjson.Vout{
			{
				Value:        btcutil.Amount(inVal).ToBTC(),
				N:            0,
				ScriptPubKey: h.scriptPubKeyResult(senderScript),
			},
		},
	}
	h.mu.Unlock()

	txid := h.nextTxID(0xcc)
	return btcjson.TxRawResult{
		Txid:   txid,
		Hash:   txid,
		Size:   int32(size),
		Vsize:  int32(vsize),
		Weight: int32(weight),
		Vin:    []btcjson.Vin{{Txid: parentID, Vout: 0, Sequence: 0xffffffff}},
		Vout: []btcjson.Vout{
			{
				Value:        btcutil.Amount(common.One).ToBTC(),
				N:            0,
				ScriptPubKey: h.scriptPubKeyResult(recipientScript),
			},
		},
	}, feeSats
}

func (h *feeContractHarness) mineBlock(height int64, txs []btcjson.TxRawResult, fees []int64) string {
	h.c.Assert(len(txs), Equals, len(fees))
	var totalFee, totalSize, totalWeight int64
	for i := range txs {
		totalFee += fees[i]
		totalSize += int64(txs[i].Size)
		totalWeight += int64(txs[i].Weight)
	}
	hash := fmt.Sprintf("%064x", height*1000+int64(len(txs))+1)
	coinbase := btcjson.TxRawResult{
		Txid:  h.nextTxID(0x00),
		Hash:  h.nextTxID(0x00),
		Size:  180,
		Vsize: 180,
		Vin:   []btcjson.Vin{{Coinbase: "01"}},
		Vout:  []btcjson.Vout{{Value: h.chain.DefaultCoinbase() + btcutil.Amount(totalFee).ToBTC()}},
	}
	blockTxs := make([]btcjson.TxRawResult, 0, len(txs)+1)
	blockTxs = append(blockTxs, coinbase)
	blockTxs = append(blockTxs, txs...)

	h.mu.Lock()
	prevHash := h.blockHashes[height-1]
	h.mu.Unlock()
	rec := &minedBlockRecord{
		block: &btcjson.GetBlockVerboseTxResult{
			Hash:         hash,
			PreviousHash: prevHash,
			Height:       height,
			Tx:           blockTxs,
		},
		totalFee:    totalFee,
		totalSize:   totalSize,
		totalWeight: totalWeight,
	}
	h.mu.Lock()
	h.tipHeight = height
	h.blockHashes[height] = hash
	h.blocksByHash[hash] = rec
	h.mu.Unlock()
	return hash
}

func (h *feeContractHarness) drainFeeQueue() []common.NetworkFee {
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

func (s *GasUnitContractSuite) TestVaultOnlyOutboundsDoNotTriggerFeeSpiral(c *C) {
	for _, tc := range []struct {
		chain           common.Chain
		seedRate        uint64
		wantInitialRate uint64
		dropRate        uint64
		wantDropRate    uint64
		cacheBlocks     int
	}{
		{common.BTCChain, 48, 48, 20, 20, 0},
		{common.LTCChain, 35, 35, 20, 20, 10},
		{common.BCHChain, 5, 5, 2, 2, 0},
		{common.DOGEChain, 1_499_999, 1_500_000, 499_999, 500_000, 0},
	} {
		comment := Commentf("chain=%s", tc.chain)
		h := s.newFeeContractHarness(c, tc.chain)

		// 1. Seed initial market fee via a genuine market-only block.
		height := int64(200)
		mktTx, mktFee := h.makeMarketTx(int64(tc.seedRate*1000), 1000, 4000, 1000)
		h.mineBlock(height, []btcjson.TxRawResult{mktTx}, []int64{mktFee})
		_, err := h.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)

		seeded := h.drainFeeQueue()
		c.Assert(seeded, HasLen, 1, comment)
		currentNF := seeded[0]
		c.Assert(currentNF.TransactionRate, Equals, tc.wantInitialRate, comment)
		c.Assert(h.client.lastFeeRate.Load(), Equals, tc.wantInitialRate, comment)

		initialCache := append([]uint64(nil), h.client.feeRateCache...)
		statsBefore := h.getBlockStatsCalls.Load()
		dust := tc.chain.DustThreshold().Uint64()

		// 2. Run 12 consecutive vault-only hops at THORNode's 1.5x outbound rate:
		//    hops 0..8: standard outbounds
		//    hop 9:     real signed below-DustThreshold consolidation
		//    hop 10:    real signed below-DustThreshold no-change customer payment
		//    hop 11:    real signed outbound from retiring/inactive vault
		for hop := 0; hop < 12; hop++ {
			height++
			maxGas, gasRate, gasErr := gascontract.GasDetails(currentNF)
			c.Assert(gasErr, IsNil, comment)

			var txRaw btcjson.TxRawResult
			var txFee int64
			switch hop {
			case 9:
				// Below-DustThreshold consolidation: applyFeeLimits deducts fee from
				// self-payment, leaving a relayable output strictly below DustThreshold.
				utxoAmt := int64(dust/2) + int64(maxGas.Amount.Uint64())
				// Size a consolidation fee so sumVout falls cleanly below DustThreshold.
				u := h.registerVaultUTXO(h.vaultPub, utxoAmt)
				script, sErr := h.client.getSourceScript(stypes.TxOutItem{VaultPubKey: h.vaultPub, Chain: tc.chain})
				c.Assert(sErr, IsNil, comment)
				nullScripts, mErr := MemoToScripts("consolidate", btctxscript.MaxDataCarrierSize, btctxscript.NullDataScript, btctxscript.PayToWitnessScript)
				c.Assert(mErr, IsNil, comment)
				estSize := h.client.estimateTxSize([]btcjson.ListUnspentResult{u}, nullScripts, script, script)
				consolRate := uint64(gasRate)
				estFee := consolRate * uint64(estSize)
				if estFee <= dust {
					consolRate = (dust + uint64(estSize)) / uint64(estSize)
					estFee = consolRate * uint64(estSize)
				}
				if maxCap := uint64(h.client.maxFeeSats([]btcjson.ListUnspentResult{u}, nullScripts, script, nil)); estFee > maxCap {
					estFee = maxCap
				}
				u = h.registerVaultUTXO(h.vaultPub, int64(estFee+dust/2))
				txRaw, txFee = h.signVaultTx(stypes.TxOutItem{
					Chain:       tc.chain,
					ToAddress:   h.vaultAddr,
					VaultPubKey: h.vaultPub,
					Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(estFee+dust/2))),
					GasRate:     int64(consolRate),
					Memo:        "consolidate",
				}, []btcjson.ListUnspentResult{u})
				sumOut, sumErr := sumVoutSats(&txRaw)
				c.Assert(sumErr, IsNil, comment)
				c.Assert(sumOut > 0 && sumOut < dust, Equals, true, Commentf("%s hop 9 sumOut=%d dust=%d", tc.chain, sumOut, dust))
			case 10:
				// Below-DustThreshold no-change customer payment: zero outputs pay Asgard,
				// single customer output is below DustThreshold, signed with real witness/scriptSig.
				toCust, addrErr := types2.GetRandomPubKey().GetAddress(tc.chain)
				c.Assert(addrErr, IsNil, comment)
				inHash := types2.GetRandomTxHash()
				toCustomer := dust / 2
				feeCap := dust * 2
				u := h.registerVaultUTXO(h.vaultPub, int64(toCustomer+feeCap))
				highRate := uint64(gasRate)
				if highRate*100 < feeCap {
					highRate = feeCap/100 + 1
				}
				txRaw, txFee = h.signVaultTx(stypes.TxOutItem{
					Chain:       tc.chain,
					ToAddress:   toCust,
					VaultPubKey: h.vaultPub,
					Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(toCustomer))),
					MaxGas:      common.Gas{common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(feeCap))},
					GasRate:     int64(highRate),
					InHash:      inHash,
					Memo:        mem.NewOutboundMemo(inHash).String(),
				}, []btcjson.ListUnspentResult{u})
				sumOut, sumErr := sumVoutSats(&txRaw)
				c.Assert(sumErr, IsNil, comment)
				c.Assert(sumOut > 0 && sumOut < dust, Equals, true, Commentf("%s hop 10 sumOut=%d dust=%d", tc.chain, sumOut, dust))
				// Verify no output pays the vault (no-change customer payment).
				for _, vout := range txRaw.Vout {
					for _, a := range vout.ScriptPubKey.Addresses {
						c.Assert(strings.EqualFold(h.client.stripBCHAddress(a), h.vaultAddr.String()), Equals, false, comment)
					}
				}
			case 11:
				// Outbound signed by a retiring/inactive vault key served by /thorchain/vaults/pubkeys.
				toCust, addrErr := types2.GetRandomPubKey().GetAddress(tc.chain)
				c.Assert(addrErr, IsNil, comment)
				inHash := types2.GetRandomTxHash()
				u := h.registerVaultUTXO(h.retirePub, 10*common.One)
				txRaw, txFee = h.signVaultTx(stypes.TxOutItem{
					Chain:       tc.chain,
					ToAddress:   toCust,
					VaultPubKey: h.retirePub,
					Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(common.One))),
					MaxGas:      common.Gas{maxGas},
					GasRate:     gasRate,
					InHash:      inHash,
					Memo:        mem.NewOutboundMemo(inHash).String(),
				}, []btcjson.ListUnspentResult{u})
			default:
				toCust, addrErr := types2.GetRandomPubKey().GetAddress(tc.chain)
				c.Assert(addrErr, IsNil, comment)
				inHash := types2.GetRandomTxHash()
				u := h.registerVaultUTXO(h.vaultPub, 10*common.One)
				txRaw, txFee = h.signVaultTx(stypes.TxOutItem{
					Chain:       tc.chain,
					ToAddress:   toCust,
					VaultPubKey: h.vaultPub,
					Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(common.One))),
					MaxGas:      common.Gas{maxGas},
					GasRate:     gasRate,
					InHash:      inHash,
					Memo:        mem.NewOutboundMemo(inHash).String(),
				}, []btcjson.ListUnspentResult{u})
			}

			// Verify real signed witness/scriptSig payload was produced.
			if tc.chain.Equals(common.BTCChain) || tc.chain.Equals(common.LTCChain) {
				c.Assert(txRaw.Vin[0].Witness, HasLen, 2, Commentf("%s hop %d", tc.chain, hop))
			} else {
				c.Assert(txRaw.Vin[0].ScriptSig, NotNil, Commentf("%s hop %d", tc.chain, hop))
				c.Assert(len(txRaw.Vin[0].ScriptSig.Hex) >= 68, Equals, true, Commentf("%s hop %d", tc.chain, hop))
			}

			h.mineBlock(height, []btcjson.TxRawResult{txRaw}, []int64{txFee})
			_, err = h.client.FetchTxs(height, height)
			c.Assert(err, IsNil, Commentf("%s hop %d", tc.chain, hop))

			c.Assert(h.drainFeeQueue(), HasLen, 0, Commentf("%s hop %d should not queue network fee", tc.chain, hop))
			c.Assert(h.client.lastFeeRate.Load(), Equals, tc.wantInitialRate, Commentf("%s hop %d lastFeeRate drifted", tc.chain, hop))
			c.Assert(h.client.feeRateCache, DeepEquals, initialCache, Commentf("%s hop %d feeRateCache mutated", tc.chain, hop))
		}

		// Vault-only blocks must never query getblockstats on BTC/LTC/BCH.
		c.Assert(h.getBlockStatsCalls.Load(), Equals, statsBefore, comment)

		// 3. Subsequent lower-rate market block(s) drop cleanly.
		if tc.cacheBlocks > 0 {
			for i := 0; i < tc.cacheBlocks-1; i++ {
				height++
				dropTx, dropFee := h.makeMarketTx(int64(tc.dropRate*1000), 1000, 4000, 1000)
				h.mineBlock(height, []btcjson.TxRawResult{dropTx}, []int64{dropFee})
				_, err = h.client.FetchTxs(height, height)
				c.Assert(err, IsNil, comment)
				c.Assert(h.drainFeeQueue(), HasLen, 0, Commentf("%s cache fill %d", tc.chain, i))
				c.Assert(h.client.lastFeeRate.Load(), Equals, tc.wantInitialRate, comment)
			}
		}
		height++
		dropTx, dropFee := h.makeMarketTx(int64(tc.dropRate*1000), 1000, 4000, 1000)
		h.mineBlock(height, []btcjson.TxRawResult{dropTx}, []int64{dropFee})
		_, err = h.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)
		dropped := h.drainFeeQueue()
		c.Assert(dropped, HasLen, 1, comment)
		c.Assert(dropped[0].TransactionRate, Equals, tc.wantDropRate, comment)

		h.close()
	}
}

func (s *GasUnitContractSuite) TestMixedBlockExcludesVaultOutboundsAndTracksMarketMoves(c *C) {
	for _, tc := range []struct {
		chain        common.Chain
		seedRate     uint64
		wantSeed     uint64
		lowRate      uint64
		wantLow      uint64
		spikeRate    uint64
		wantSpike    uint64
		dropRate     uint64
		wantDrop     uint64
		cleanRate    uint64
		wantClean    uint64
		cacheBlocks  int
		testSub1Drop bool
	}{
		{common.BTCChain, 48, 48, 20, 20, 480, 480, 25, 25, 60, 60, 0, true},
		{common.LTCChain, 35, 35, 20, 20, 350, 350, 25, 25, 60, 60, 10, false},
		{common.BCHChain, 5, 5, 3, 3, 50, 50, 4, 4, 20, 20, 0, false},
		{common.DOGEChain, 1_499_999, 1_500_000, 499_999, 500_000, 4_999_999, 5_000_000, 499_999, 500_000, 2_499_999, 2_500_000, 0, false},
	} {
		comment := Commentf("chain=%s", tc.chain)
		h := s.newFeeContractHarness(c, tc.chain)
		dust := tc.chain.DustThreshold().Uint64()

		// 1. Seed initial rate via market block.
		height := int64(300)
		mktTx, mktFee := h.makeMarketTx(int64(tc.seedRate*1000), 1000, 4000, 1000)
		h.mineBlock(height, []btcjson.TxRawResult{mktTx}, []int64{mktFee})
		_, err := h.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)
		seeded := h.drainFeeQueue()
		c.Assert(seeded, HasLen, 1, comment)
		currentNF := seeded[0]
		c.Assert(currentNF.TransactionRate, Equals, tc.wantSeed, comment)

		// Helper to sign a standard vault outbound at the current 1.5x GasDetails rate.
		signStdOutbound := func(nf common.NetworkFee) (btcjson.TxRawResult, int64) {
			maxGas, gasRate, gErr := gascontract.GasDetails(nf)
			c.Assert(gErr, IsNil, comment)
			toCust, aErr := types2.GetRandomPubKey().GetAddress(tc.chain)
			c.Assert(aErr, IsNil, comment)
			inHash := types2.GetRandomTxHash()
			u := h.registerVaultUTXO(h.vaultPub, 10*common.One)
			return h.signVaultTx(stypes.TxOutItem{
				Chain:       tc.chain,
				ToAddress:   toCust,
				VaultPubKey: h.vaultPub,
				Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(common.One))),
				MaxGas:      common.Gas{maxGas},
				GasRate:     gasRate,
				InHash:      inHash,
				Memo:        mem.NewOutboundMemo(inHash).String(),
			}, []btcjson.ListUnspentResult{u})
		}

		// 2. Heavy vault-dominated mixed block (>75% vault weight/size, including a
		//    below-dust no-change customer payment) + small market tx at lowRate.
		height++
		v1, f1 := signStdOutbound(currentNF)
		v2, f2 := signStdOutbound(currentNF)
		v3, f3 := signStdOutbound(currentNF)
		toCust, aErr := types2.GetRandomPubKey().GetAddress(tc.chain)
		c.Assert(aErr, IsNil, comment)
		inHash := types2.GetRandomTxHash()
		toCustomer := dust / 2
		feeCap := dust * 2
		uDust := h.registerVaultUTXO(h.vaultPub, int64(toCustomer+feeCap))
		_, gasRateNow, gErr := gascontract.GasDetails(currentNF)
		c.Assert(gErr, IsNil, comment)
		highRate := uint64(gasRateNow)
		if highRate*100 < feeCap {
			highRate = feeCap/100 + 1
		}
		vDust, fDust := h.signVaultTx(stypes.TxOutItem{
			Chain:       tc.chain,
			ToAddress:   toCust,
			VaultPubKey: h.vaultPub,
			Coins:       common.NewCoins(common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(toCustomer))),
			MaxGas:      common.Gas{common.NewCoin(tc.chain.GetGasAsset(), cosmos.NewUint(feeCap))},
			GasRate:     int64(highRate),
			InHash:      inHash,
			Memo:        mem.NewOutboundMemo(inHash).String(),
		}, []btcjson.ListUnspentResult{uDust})

		// Small market tx (200 bytes / 800 weight) so vault txs exceed 75% of block.
		smallMkt, smallFee := h.makeMarketTx(int64(tc.lowRate*200), 200, 800, 200)
		vaultWeight := int64(v1.Weight + v2.Weight + v3.Weight + vDust.Weight)
		c.Assert(vaultWeight*4 > (vaultWeight+int64(smallMkt.Weight))*3, Equals, true, comment)

		h.mineBlock(height, []btcjson.TxRawResult{v1, v2, v3, vDust, smallMkt}, []int64{f1, f2, f3, fDust, smallFee})
		_, err = h.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)
		if tc.cacheBlocks > 0 {
			// LTC appends exact market rate (20) to cache while keeping window max (35).
			c.Assert(h.client.feeRateCache[len(h.client.feeRateCache)-1], Equals, tc.wantLow, comment)
			c.Assert(h.drainFeeQueue(), HasLen, 0, comment)
		} else {
			got := h.drainFeeQueue()
			c.Assert(got, HasLen, 1, comment)
			c.Assert(got[0].TransactionRate, Equals, tc.wantLow, comment)
			currentNF = got[0]
		}

		// 3. Genuine 10x market fee spike alongside a vault outbound reports immediately.
		height++
		vSpike, fSpike := signStdOutbound(currentNF)
		mktSpike, mktSpikeFee := h.makeMarketTx(int64(tc.spikeRate*1000), 1000, 4000, 1000)
		h.mineBlock(height, []btcjson.TxRawResult{vSpike, mktSpike}, []int64{fSpike, mktSpikeFee})
		_, err = h.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)
		spiked := h.drainFeeQueue()
		c.Assert(spiked, HasLen, 1, comment)
		c.Assert(spiked[0].TransactionRate, Equals, tc.wantSpike, comment)
		currentNF = spiked[0]

		// 4. Market fee drop alongside high-fee (1.5x of spike) vault outbound.
		dropBlocks := 1
		if tc.cacheBlocks > 0 {
			dropBlocks = tc.cacheBlocks
		}
		for i := 0; i < dropBlocks; i++ {
			height++
			vHigh, fHigh := signStdOutbound(currentNF)
			mktDrop, mktDropFee := h.makeMarketTx(int64(tc.dropRate*1000), 1000, 4000, 1000)
			h.mineBlock(height, []btcjson.TxRawResult{vHigh, mktDrop}, []int64{fHigh, mktDropFee})
			_, err = h.client.FetchTxs(height, height)
			c.Assert(err, IsNil, comment)
			if i < dropBlocks-1 {
				c.Assert(h.drainFeeQueue(), HasLen, 0, Commentf("%s drop eviction block %d", tc.chain, i))
				c.Assert(h.client.lastFeeRate.Load(), Equals, tc.wantSpike, comment)
			} else {
				dropped := h.drainFeeQueue()
				c.Assert(dropped, HasLen, 1, comment)
				c.Assert(dropped[0].TransactionRate, Equals, tc.wantDrop, comment)
				currentNF = dropped[0]
			}
		}

		// 5. Zero-fee companion tx (remainingFee == 0) in a mixed block skips without
		//    dropping to the floor, whereas a valid 0 < residual < 1 sat/vB market tx
		//    recovers cleanly to the min-relay/min-sats floor.
		if tc.testSub1Drop {
			height++
			vZero, fZero := signStdOutbound(currentNF)
			zeroFeeMkt, zeroFee := h.makeMarketTx(0, 200, 800, 200)
			h.mineBlock(height, []btcjson.TxRawResult{vZero, zeroFeeMkt}, []int64{fZero, zeroFee})
			_, err = h.client.FetchTxs(height, height)
			c.Assert(err, IsNil, comment)
			c.Assert(h.drainFeeQueue(), HasLen, 0, comment)
			c.Assert(h.client.lastFeeRate.Load(), Equals, tc.wantDrop, comment)

			height++
			vSub, fSub := signStdOutbound(currentNF)
			// 100 sats / 200 vbytes (800 WU) => integer marketFeeRate = 0, ok = true.
			subMkt, subFee := h.makeMarketTx(100, 200, 800, 200)
			h.mineBlock(height, []btcjson.TxRawResult{vSub, subMkt}, []int64{fSub, subFee})
			_, err = h.client.FetchTxs(height, height)
			c.Assert(err, IsNil, comment)
			subGot := h.drainFeeQueue()
			c.Assert(subGot, HasLen, 1, comment)
			wantFloor := h.client.minRelayFeeSats.Load() / h.client.cfg.UTXO.EstimatedAverageTxSize
			if wantFloor*h.client.cfg.UTXO.EstimatedAverageTxSize < h.client.minRelayFeeSats.Load() {
				wantFloor++
			}
			if wantFloor < uint64(h.client.cfg.UTXO.MinSatsPerVByte) {
				wantFloor = uint64(h.client.cfg.UTXO.MinSatsPerVByte)
			}
			c.Assert(subGot[0].TransactionRate, Equals, wantFloor, comment)
		}

		// 6. Clean zero-vault market block immediately after divergence reports exact rate.
		height++
		cleanTx, cleanFee := h.makeMarketTx(int64(tc.cleanRate*1000), 1000, 4000, 1000)
		h.mineBlock(height, []btcjson.TxRawResult{cleanTx}, []int64{cleanFee})
		_, err = h.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)
		cleanGot := h.drainFeeQueue()
		c.Assert(cleanGot, HasLen, 1, comment)
		c.Assert(cleanGot[0].TransactionRate, Equals, tc.wantClean, comment)

		h.close()
	}
}

func (s *GasUnitContractSuite) TestPreObservedAndExtendedMemoVaultOutboundsExcluded(c *C) {
	h := s.newFeeContractHarness(c, common.BTCChain)
	defer h.close()

	// Seed initial BTC fee rate at 48 sat/vB.
	height := int64(400)
	mktSeed, mktSeedFee := h.makeMarketTx(48*1000, 1000, 4000, 1000)
	h.mineBlock(height, []btcjson.TxRawResult{mktSeed}, []int64{mktSeedFee})
	_, err := h.client.FetchTxs(height, height)
	c.Assert(err, IsNil)
	seeded := h.drainFeeQueue()
	c.Assert(seeded, HasLen, 1)
	c.Assert(seeded[0].TransactionRate, Equals, uint64(48))

	// Build and sign a real BTC outbound with an extended >80B memo that produces
	// P2WPKH continuation dust outputs (294 sats each).
	maxGas, gasRate, err := gascontract.GasDetails(seeded[0])
	c.Assert(err, IsNil)
	toCust, err := types2.GetRandomPubKey().GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	inHash := types2.GetRandomTxHash()
	extendedMemo := fmt.Sprintf("OUT:%s:%s", inHash, strings.Repeat("M", 35))
	c.Assert(len(extendedMemo) > 80, Equals, true)

	u1 := h.registerVaultUTXO(h.vaultPub, 10*common.One)
	extTx, exactMinerFee := h.signVaultTx(stypes.TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   toCust,
		VaultPubKey: h.vaultPub,
		Coins:       common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(common.One))),
		MaxGas:      common.Gas{maxGas},
		GasRate:     gasRate,
		InHash:      inHash,
		Memo:        extendedMemo,
	}, []btcjson.ListUnspentResult{u1})

	// Verify legacy getGas counts continuation P2WPKH outputs as gas, strictly
	// exceeding the exact on-chain miner fee.
	legacyGas, err := h.client.getGas(&extTx, false)
	c.Assert(err, IsNil)
	c.Assert(legacyGas, HasLen, 1)
	c.Assert(legacyGas[0].Amount.Uint64() > uint64(exactMinerFee), Equals, true)
	_, gotMinerFee, minerFeeValid, err := h.client.getGasWithMinerFee(&extTx, false, nil)
	c.Assert(err, IsNil)
	c.Assert(minerFeeValid, Equals, true)
	c.Assert(gotMinerFee, Equals, uint64(exactMinerFee))

	// Pre-track the outbound so observation skips re-emitting it, then mine it
	// alongside a 30 sat/vB market tx.
	added, err := h.client.temporalStorage.TrackObservedTx(extTx.Txid)
	c.Assert(err, IsNil)
	c.Assert(added, Equals, true)

	height++
	mktTx, mktFee := h.makeMarketTx(30*1000, 1000, 4000, 1000)
	h.mineBlock(height, []btcjson.TxRawResult{extTx, mktTx}, []int64{exactMinerFee, mktFee})
	txIn, err := h.client.FetchTxs(height, height)
	c.Assert(err, IsNil)
	// Pre-observed outbound must not be re-observed.
	for _, item := range txIn.TxArray {
		c.Assert(item.Tx, Not(Equals), extTx.Txid)
	}
	// Exact on-chain miner fee subtracted without underflow => reports exact 30 sat/vB.
	got := h.drainFeeQueue()
	c.Assert(got, HasLen, 1)
	c.Assert(got[0].TransactionRate, Equals, uint64(30))

	// Pre-observed extended-memo outbound alone in a block must be skipped (no 1.5x echo).
	height++
	u2 := h.registerVaultUTXO(h.vaultPub, 10*common.One)
	inHash2 := types2.GetRandomTxHash()
	extTx2, exactMinerFee2 := h.signVaultTx(stypes.TxOutItem{
		Chain:       common.BTCChain,
		ToAddress:   toCust,
		VaultPubKey: h.vaultPub,
		Coins:       common.NewCoins(common.NewCoin(common.BTCAsset, cosmos.NewUint(common.One))),
		MaxGas:      common.Gas{maxGas},
		GasRate:     gasRate,
		InHash:      inHash2,
		Memo:        fmt.Sprintf("OUT:%s:%s", inHash2, strings.Repeat("N", 35)),
	}, []btcjson.ListUnspentResult{u2})
	added, err = h.client.temporalStorage.TrackObservedTx(extTx2.Txid)
	c.Assert(err, IsNil)
	c.Assert(added, Equals, true)

	statsBefore := h.getBlockStatsCalls.Load()
	h.mineBlock(height, []btcjson.TxRawResult{extTx2}, []int64{exactMinerFee2})
	_, err = h.client.FetchTxs(height, height)
	c.Assert(err, IsNil)
	c.Assert(h.drainFeeQueue(), HasLen, 0)
	c.Assert(h.client.lastFeeRate.Load(), Equals, uint64(30))
	c.Assert(h.getBlockStatsCalls.Load(), Equals, statsBefore)
}

// TestFeeReportInvariantToVaultPresence verifies that identical market transactions
// produce identical fee reports, lastFeeRate, and feeRateCache whether mined alone
// (zero-vault) or alongside a THORChain vault outbound (mixed), including positive
// BTC/LTC rates below 1 sat/vB, genuinely zero market fees, and BCH decimal rates
// like 3 sat/B and 12 sat/B.
func (s *GasUnitContractSuite) TestFeeReportInvariantToVaultPresence(c *C) {
	runPair := func(chain common.Chain, initialRate uint64, mktFee, mktSize, mktWeight, mktVSize int64, wantQueued int, wantRate uint64) {
		comment := Commentf("chain=%s initial=%d mktFee=%d mktSize=%d mktWeight=%d", chain, initialRate, mktFee, mktSize, mktWeight)
		cleanH := s.newFeeContractHarness(c, chain)
		mixedH := s.newFeeContractHarness(c, chain)
		defer cleanH.close()
		defer mixedH.close()

		// Seed identical initial scanner state on both harnesses.
		cleanH.client.lastFeeRate.Store(initialRate)
		mixedH.client.lastFeeRate.Store(initialRate)
		if cleanH.client.cfg.BlockScanner.GasCacheBlocks > 0 {
			cleanH.client.feeRateCache = []uint64{initialRate}
			mixedH.client.feeRateCache = []uint64{initialRate}
		}

		const height = int64(500)
		cleanMkt, cleanFee := cleanH.makeMarketTx(mktFee, mktSize, mktWeight, mktVSize)
		cleanH.mineBlock(height, []btcjson.TxRawResult{cleanMkt}, []int64{cleanFee})
		_, err := cleanH.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)

		// Sign a real vault outbound at 1.5x initialRate to share the mixed block.
		vaultNF := common.NetworkFee{
			Chain:           chain,
			Height:          height - 1,
			TransactionSize: mixedH.client.cfg.UTXO.EstimatedAverageTxSize,
			TransactionRate: initialRate,
		}
		maxGas, gasRate, err := gascontract.GasDetails(vaultNF)
		c.Assert(err, IsNil, comment)
		toCust, err := types2.GetRandomPubKey().GetAddress(chain)
		c.Assert(err, IsNil, comment)
		inHash := types2.GetRandomTxHash()
		u := mixedH.registerVaultUTXO(mixedH.vaultPub, 10*common.One)
		vaultTx, vaultFee := mixedH.signVaultTx(stypes.TxOutItem{
			Chain:       chain,
			ToAddress:   toCust,
			VaultPubKey: mixedH.vaultPub,
			Coins:       common.NewCoins(common.NewCoin(chain.GetGasAsset(), cosmos.NewUint(common.One))),
			MaxGas:      common.Gas{maxGas},
			GasRate:     gasRate,
			InHash:      inHash,
			Memo:        mem.NewOutboundMemo(inHash).String(),
		}, []btcjson.ListUnspentResult{u})
		mixedMkt, mixedFee := mixedH.makeMarketTx(mktFee, mktSize, mktWeight, mktVSize)
		mixedH.mineBlock(height, []btcjson.TxRawResult{vaultTx, mixedMkt}, []int64{vaultFee, mixedFee})
		_, err = mixedH.client.FetchTxs(height, height)
		c.Assert(err, IsNil, comment)

		cleanQ := cleanH.drainFeeQueue()
		mixedQ := mixedH.drainFeeQueue()
		c.Assert(cleanQ, HasLen, wantQueued, comment)
		c.Assert(mixedQ, HasLen, wantQueued, comment)
		c.Assert(cleanH.client.lastFeeRate.Load(), Equals, wantRate, comment)
		c.Assert(mixedH.client.lastFeeRate.Load(), Equals, wantRate, comment)
		c.Assert(mixedH.client.feeRateCache, DeepEquals, cleanH.client.feeRateCache, comment)
		if wantQueued == 1 {
			c.Assert(cleanQ[0].TransactionRate, Equals, wantRate, comment)
			c.Assert(mixedQ[0].TransactionRate, Equals, wantRate, comment)
		}
	}

	// 1. Positive BTC market rate below 1 sat/vB (10,000 sats / 80,000 WU = 0.5 sat/vB, avgfeerate=0):
	//    both zero-vault and mixed floor identically to minRelayFeeSats/EstimatedAverageTxSize (2 sat/vB).
	btcRef := s.newFeeContractHarness(c, common.BTCChain)
	btcFloor := btcRef.client.minRelayFeeSats.Load() / btcRef.client.cfg.UTXO.EstimatedAverageTxSize
	if btcFloor*btcRef.client.cfg.UTXO.EstimatedAverageTxSize < btcRef.client.minRelayFeeSats.Load() {
		btcFloor++
	}
	if btcFloor < uint64(btcRef.client.cfg.UTXO.MinSatsPerVByte) {
		btcFloor = uint64(btcRef.client.cfg.UTXO.MinSatsPerVByte)
	}
	btcRef.close()
	runPair(common.BTCChain, 25, 10_000, 20_000, 80_000, 20_000, 1, btcFloor)

	// 2. Positive LTC market rate below 1 sat/vB: both append the same floored value to feeRateCache
	//    and retain the 10-block cache max (25) with 0 queued updates.
	runPair(common.LTCChain, 25, 10_000, 20_000, 80_000, 20_000, 0, 25)

	// 3. Genuinely zero-fee BTC market transaction: both skip identically and retain 25.
	runPair(common.BTCChain, 25, 0, 200, 800, 200, 0, 25)

	// 4. BCH 3 sat/B (0.00000003 * 1e8 = 2.9999999999999996) and 12 sat/B: both zero-vault
	//    and mixed report exact 3 and exact 12 without floating-point truncation drift.
	runPair(common.BCHChain, 20, 600, 200, 800, 200, 1, 3)
	runPair(common.BCHChain, 20, 2_400, 200, 800, 200, 1, 12)
}

type consolidateDigestCaptureSigner struct {
	tss.ThorchainKeyManager
	mu      sync.Mutex
	digests [][]byte
	heights []int64
}

func (s *consolidateDigestCaptureSigner) RemoteSign(msg []byte, _ common.SigningAlgo, _ string, height int64) ([]byte, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.digests = append(s.digests, append([]byte(nil), msg...))
	s.heights = append(s.heights, height)
	return nil, nil, fmt.Errorf("captured signing digest")
}

func (s *consolidateDigestCaptureSigner) sortedDigests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.digests))
	for i, d := range s.digests {
		out[i] = hex.EncodeToString(d)
	}
	sort.Strings(out)
	return out
}

type consolidateFeeBridge struct {
	thorclient.ThorchainBridge
	mu             sync.Mutex
	tipHeight      int64
	agreedRate     uint64
	feeErr         error
	queriedHeights []int64
}

func (b *consolidateFeeBridge) GetBlockHeight() (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tipHeight, nil
}

func (b *consolidateFeeBridge) GetNetworkFeeAtHeight(_ common.Chain, height int64) (uint64, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queriedHeights = append(b.queriedHeights, height)
	if b.feeErr != nil {
		return 0, 0, b.feeErr
	}
	return 1000, b.agreedRate, nil
}

// TestConsolidateVaultUTXOsUsesAgreedFeeAndDefersWhenUnavailable verifies two vault
// members with divergent local lastFeeRate histories (after an asymmetric skip or a
// restart with stale local temporalStorage fee) construct byte-identical consolidation
// signing digests from THORChain's agreed fee at anchorConsolidateHeight, and defer
// consolidation cleanly when no agreed fee is available.
func (s *GasUnitContractSuite) TestConsolidateVaultUTXOsUsesAgreedFeeAndDefersWhenUnavailable(c *C) {
	hA := s.newFeeContractHarness(c, common.BTCChain)
	hB := s.newFeeContractHarness(c, common.BTCChain)
	defer hA.close()
	defer hB.close()

	vaultPub := hA.retirePub
	vault := types2.Vault{PubKey: vaultPub}
	addr, err := vaultPub.GetAddress(common.BTCChain)
	c.Assert(err, IsNil)
	script, err := hA.client.getSourceScript(stypes.TxOutItem{VaultPubKey: vaultPub, Chain: common.BTCChain})
	c.Assert(err, IsNil)
	sharedUTXOs := []btcjson.ListUnspentResult{
		{TxID: strings.Repeat("11", 32), Vout: 0, Address: addr.String(), ScriptPubKey: hex.EncodeToString(script), Amount: 1.0, Confirmations: 10, Spendable: true},
		{TxID: strings.Repeat("22", 32), Vout: 0, Address: addr.String(), ScriptPubKey: hex.EncodeToString(script), Amount: 2.0, Confirmations: 10, Spendable: true},
	}
	hA.mu.Lock()
	hA.utxos = sharedUTXOs
	hA.mu.Unlock()
	hB.mu.Lock()
	hB.utxos = sharedUTXOs
	hB.mu.Unlock()

	signerA := &consolidateDigestCaptureSigner{}
	signerB := &consolidateDigestCaptureSigner{}
	hA.client.tssKeySigner = signerA
	hB.client.tssKeySigner = signerB
	hA.client.cfg.UTXO.MaxUTXOsToSpend = 2
	hB.client.cfg.UTXO.MaxUTXOsToSpend = 2

	// Tips 1015 and 1042 both anchor to shared signing height 1000.
	bridgeA := &consolidateFeeBridge{ThorchainBridge: hA.client.bridge, tipHeight: 1015, agreedRate: 48}
	bridgeB := &consolidateFeeBridge{ThorchainBridge: hB.client.bridge, tipHeight: 1042, agreedRate: 48}
	hA.client.bridge = bridgeA
	hB.client.bridge = bridgeB

	// Case 1: asymmetric local skip (A updated to 48, B retained 20).
	hA.client.lastFeeRate.Store(48)
	hB.client.lastFeeRate.Store(20)
	errA := hA.client.consolidateVaultUTXOs(vault, 2, 0)
	errB := hB.client.consolidateVaultUTXOs(vault, 2, 0)
	c.Assert(errA, ErrorMatches, "(?s).*captured signing digest.*")
	c.Assert(errB, ErrorMatches, "(?s).*captured signing digest.*")
	c.Assert(bridgeA.queriedHeights, DeepEquals, []int64{1000})
	c.Assert(bridgeB.queriedHeights, DeepEquals, []int64{1000})
	c.Assert(signerA.heights, DeepEquals, []int64{1000, 1000})
	c.Assert(signerB.heights, DeepEquals, []int64{1000, 1000})
	c.Assert(signerA.sortedDigests(), HasLen, 2)
	c.Assert(signerB.sortedDigests(), DeepEquals, signerA.sortedDigests())

	// Case 2: B restarted with lastFeeRate=0 and a stale high fee persisted in temporalStorage.
	signerB.digests = nil
	signerB.heights = nil
	hB.client.lastFeeRate.Store(0)
	c.Assert(hB.client.temporalStorage.UpsertTransactionFee(0.005, 100), IsNil)
	errB = hB.client.consolidateVaultUTXOs(vault, 2, 0)
	c.Assert(errB, ErrorMatches, "(?s).*captured signing digest.*")
	c.Assert(signerB.sortedDigests(), DeepEquals, signerA.sortedDigests())

	// Case 3: no agreed fee at height (observed_fee_rate == 0) defers without signing.
	signerB.digests = nil
	bridgeB.agreedRate = 0
	c.Assert(hB.client.consolidateVaultUTXOs(vault, 2, 0), IsNil)
	c.Assert(signerB.digests, HasLen, 0)

	// Case 4: bridge error at signing height fails closed without signing.
	bridgeB.feeErr = fmt.Errorf("historical state pruned")
	errB = hB.client.consolidateVaultUTXOs(vault, 2, 0)
	c.Assert(errB, ErrorMatches, "get network fee at height 1000: .*historical state pruned")
	c.Assert(signerB.digests, HasLen, 0)
}
