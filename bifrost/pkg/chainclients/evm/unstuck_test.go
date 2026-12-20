package evm

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	ctypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	ttypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	openapi "gitlab.com/thorchain/thornode/v3/openapi/gen"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
	. "gopkg.in/check.v1"
)

type UnstuckTestSuite struct {
	thorKeys *thorclient.Keys
	bridge   thorclient.ThorchainBridge
	m        *metrics.Metrics
	server   *httptest.Server
	// haltOutbound, when set, is served for the HaltOutbound<Chain> mimir.
	haltOutbound string
	// rawSent counts eth_sendRawTransaction calls (cancel broadcasts).
	rawSent         int
	lastBroadcastTx string
	refuseSend      bool
}

var _ = Suite(&UnstuckTestSuite{})

// unstuckNotFoundTxID is served as not found by the mock RPC.
const unstuckNotFoundTxID = "0x5a1e5c0f3e6b1d2c4a7f8e9d0b1c2a3f4e5d6c7b8a9f0e1d2c3b4a5f6e7d8c9b"

func (s *UnstuckTestSuite) SetUpTest(c *C) {
	s.haltOutbound = ""
	s.rawSent = 0
	s.refuseSend = false
	s.lastBroadcastTx = ""
	s.m = GetMetricForTest(c)
	c.Assert(s.m, NotNil)
	setupMocknetThorConfig()
	c.Assert(os.Setenv("NET", "mocknet"), IsNil)

	cfg := config.BifrostClientConfiguration{
		ChainID:      "thorchain",
		SignerName:   "bob",
		SignerPasswd: "password",
	}

	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	kb := cKeys.NewInMemory(cdc)

	// Use static test mnemonic for deterministic test addresses
	// This mnemonic derives to ETH/AVAX address: 0xd58610F89265a2fB637Ac40EDf59141Ff873b266
	testMnemonic := "dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog fossil"
	_, err := kb.NewAccount(cfg.SignerName, testMnemonic, "", cmd.THORChainHDPath, hd.Secp256k1)
	c.Assert(err, IsNil)
	s.thorKeys = thorclient.NewKeysWithKeybase(kb, cfg.SignerName, cfg.SignerPasswd)

	// get public key
	priv, err := s.thorKeys.GetPrivateKey()
	c.Assert(err, IsNil)
	temp, err := cryptocodec.ToCmtPubKeyInterface(priv.PubKey())
	c.Assert(err, IsNil)
	pubkey, err := common.NewPubKeyFromCrypto(temp)
	c.Assert(err, IsNil)

	var vaultAddr common.Address
	vaultAddr, err = pubkey.GetAddress(common.ETHChain)
	c.Assert(err, IsNil)

	var lastBroadcastTxJSON []byte

	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.RequestURI {
		case thorclient.ThorchainConstants:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/constants/constants.json")
		case thorclient.PubKeysEndpoint:
			var content []byte
			content, err = os.ReadFile("../../../../test/fixtures/endpoints/vaults/pubKeys.json")
			c.Assert(err, IsNil)
			var pubKeysVault openapi.VaultPubkeysResponse
			c.Assert(json.Unmarshal(content, &pubKeysVault), IsNil)
			var buf []byte
			buf, err = json.MarshalIndent(pubKeysVault, "", "	")
			c.Assert(err, IsNil)
			_, err = rw.Write(buf)
			c.Assert(err, IsNil)
		case thorclient.LastBlockEndpoint:
			httpTestHandler(c, rw, "../../../../test/fixtures/eth/last_block_height.json")
		case thorclient.InboundAddressesEndpoint:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/inbound_addresses/inbound_addresses.json")
		case thorclient.AsgardVault:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/vaults/asgard.json")
		case thorclient.NodeAccountEndpoint:
			httpTestHandler(c, rw, "../../../../test/fixtures/endpoints/nodeaccount/template.json")
		case thorclient.ChainVersionEndpoint:
			_, err = rw.Write([]byte(`{"current":"` + types2.GetCurrentVersion().String() + `"}`))
			c.Assert(err, IsNil)
		default:
			if s.haltOutbound != "" && req.RequestURI == thorclient.MimirEndpoint+"/key/HaltOutboundAVAX" {
				_, err = rw.Write([]byte(s.haltOutbound))
				c.Assert(err, IsNil)
				return
			}
			// return -1 for all unset mimirs
			if strings.HasPrefix(req.RequestURI, thorclient.MimirEndpoint+"/key") {
				_, err = rw.Write([]byte(`-1`))
				c.Assert(err, IsNil)
				return
			}

			var body []byte
			body, err = io.ReadAll(req.Body)
			c.Assert(err, IsNil)

			type RPCRequest struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}

			// the only thing in this test that uses batching is fetch transaction receipts
			if body[0] == '[' {
				var rpcRequests []RPCRequest
				err = json.Unmarshal(body, &rpcRequests)
				c.Assert(err, IsNil)
				c.Assert(len(rpcRequests), Equals, 1)
				rpcRequest := rpcRequests[0]
				c.Assert(rpcRequest.Method, Equals, "eth_getTransactionReceipt")
				var params []string
				err = json.Unmarshal(rpcRequest.Params, &params)
				c.Assert(err, IsNil)
				c.Assert(params[0], Equals, s.lastBroadcastTx)
				_, err = rw.Write([]byte(`[{
						"jsonrpc": "2.0",
						"id": ` + string(rpcRequest.ID) + `,
						"result": {
							"blockHash": "0x96395fbdb39e33293999dc1a0a3b87c8a9e51185e177760d1482c2155bb35b87",
							"blockNumber": "0x1",
							"contractAddress": null,
							"cumulativeGasUsed": "0x1",
							"from": "` + vaultAddr.String() + `",
							"gasUsed": "0x1",
							"logs": [],
							"logsBloom": "0x` + strings.Repeat("00", 256) + `",
							"status": "0x1",
							"to": "` + vaultAddr.String() + `",
							"transactionHash": "` + s.lastBroadcastTx + `",
							"transactionIndex": "0x1"
						}
					}]`))
				c.Assert(err, IsNil)
				return
			}

			var rpcRequest RPCRequest
			err = json.Unmarshal(body, &rpcRequest)
			c.Assert(err, IsNil)

			switch rpcRequest.Method {
			case "eth_chainId":
				_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x539"}`))
				c.Assert(err, IsNil)
				return
			case "eth_getTransactionByHash":
				var hashes []string
				c.Assert(json.Unmarshal(rpcRequest.Params, &hashes), IsNil)
				switch hashes[0] {
				case unstuckNotFoundTxID:
					// Dropped from the mempool: the client forgets it without signing.
					_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
					c.Assert(err, IsNil)
				case "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b":
					_, err = rw.Write([]byte(`{
    "jsonrpc": "2.0",
    "id": 1,
    "result": {
        "nonce": "0x2",
        "gasPrice": "0x1",
        "gas": "0x13990",
        "to": "0xe65e9d372f8cacc7b6dfcd4af6507851ed31bb44",
        "value": "0x22b1c8c1227a00000",
        "input": "0x1fece7b4000000000000000000000000f6da288748ec4c77642f6c5543717539b3ae001b00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000008000000000000000000000000000000000000000000000000000000000000000045345454400000000000000000000000000000000000000000000000000000000",
        "v": "0xa96",
        "r": "0x4fed375d064158c79dd0ee1e35cbfbe6e19ed7c0005763ca1edc10121124d1fd",
        "s": "0x56d194669c9188176ed87e96b4bd2e2b3869cdb959c1153a557e3d8d8d48c12c",
        "hash": "0x81604fe8c8df8b5e32daafa00acd06ec97281ed3056ab368cf57e2dcacd7e2d1"
    }
}`))
					c.Assert(err, IsNil)
				case "0x96395fbdb39e33293999dc1a0a3b87c8a9e51185e177760d1482c2155bb35b87":
					_, err = rw.Write([]byte(`{
    "jsonrpc": "2.0",
    "id": 1,
    "result": {
        "blockHash": "0x96395fbdb39e33293999dc1a0a3b87c8a9e51185e177760d1482c2155bb35b87",
        "blockNumber": "0x32",
        "from": "0xfabb9cc6ec839b1214bb11c53377a56a6ed81762",
        "gas": "0x26fca",
        "gasPrice": "0x1",
        "hash": "0xc416a0332b4346f8090818981d1b2bf491d67b22cfec44ed8ec9a897b3631db2",
        "input": "0x1fece7b40000000000000000000000008d8f3199e684c76f25eeb9c0ce922d15bf72dfa200000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000008000000000000000000000000000000000000000000000000000000000000000384144443a4554482e4554483a7474686f7231777a3738716d726b706c726468793337747730746e766e30746b6d35707164367a64703235370000000000000000",
        "nonce": "0x0",
        "to": "0xe65e9d372f8cacc7b6dfcd4af6507851ed31bb44",
        "transactionIndex": "0x0",
        "value": "0x58d15e176280000",
        "v": "0xa96",
        "r": "0x3c5e5945cadf1429bdb3e45a74003d86d62dd4091d9664f0c8163a951fe6f10e",
        "s": "0x1b86c85a84b0a76ea5d75ff08ea667f7f1e1883245b70deb4d4c347de3585ece"
    }
}`))
					c.Assert(err, IsNil)
				}
				return
			case "eth_gasPrice":
				_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
				c.Assert(err, IsNil)
				return
			case "eth_sendRawTransaction":
				s.rawSent++
				if s.refuseSend {
					_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"replacement transaction underpriced"}}`))
					c.Assert(err, IsNil)
					return
				}
				// read tx data from the request
				var params []string
				err = json.Unmarshal(rpcRequest.Params, &params)
				c.Assert(err, IsNil)
				tx := params[0]

				// decode tx
				var data []byte
				data, err = hex.DecodeString(tx[2:])
				c.Assert(err, IsNil)
				var txData ctypes.Transaction
				err = rlp.DecodeBytes(data, &txData)
				c.Assert(err, IsNil)
				lastBroadcastTxJSON, err = json.MarshalIndent(&txData, "", "  ")
				c.Assert(err, IsNil)
				s.lastBroadcastTx = txData.Hash().Hex()

				_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"}`))
				c.Assert(err, IsNil)
				return
			case "eth_call":
				if string(rpcRequest.Params) == `[{"data":"0x03b6a6730000000000000000000000009f4aab49a9cd8fc54dcb3701846f608a6f2c44da0000000000000000000000003b7fa4dd21c6f9ba3ca375217ead7cab9d6bf483","from":"0x9f4aab49a9cd8fc54dcb3701846f608a6f2c44da","to":"0xe65e9d372f8cacc7b6dfcd4af6507851ed31bb44"},"latest"]` {
					_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x0000000000000000000000000000000000000000000000000000000000000012"}`))
					c.Assert(err, IsNil)
				} else if string(rpcRequest.Params) == `[{"data":"0x95d89b41","from":"0x0000000000000000000000000000000000000000","to":"0x3b7fa4dd21c6f9ba3ca375217ead7cab9d6bf483"},"latest"]` {
					_, err = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x00000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000003544b4e0000000000000000000000000000000000000000000000000000000000"}`))
					c.Assert(err, IsNil)
				}
			case "eth_getBlockByNumber":
				_, err = rw.Write([]byte(`{
						"jsonrpc": "2.0",
						"id": 1,
						"result": {
							"difficulty": "0x2",
							"extraData": "0xd88301091a846765746888676f312e31352e36856c696e757800000000000000e86d9af8b427b780cd1e6f7cabd2f9231ccac25d313ed475351ed64ac19f21491461ed1fae732d3bbf73a5866112aec23b0ca436185685b9baee4f477a950f9400",
							"gasLimit": "0x9e0f54",
							"gasUsed": "0xabd3",
							"hash": "0xb273789207ce61a1ec0314fdb88efe6c6b554a9505a97ff3dff05aa691e220ac",
							"logsBloom": "0x00010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000040000000000000000010000200020000000000000000000000000000000000008000000000000000000000000000000000000000000000000000000000000000000000000000040000020000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001000000000000010000000000000000000000000000000000000000000000020000000000000",
							"miner": "0x0000000000000000000000000000000000000000",
							"mixHash": "0x0000000000000000000000000000000000000000000000000000000000000000",
							"nonce": "0x0000000000000000",
							"number": "0x6b",
							"parentHash": "0xf18470c54efec284fb5ad57c0ee4afe2774d61393bd5224ac5484b39a0a07556",
							"receiptsRoot": "0x794a74d56ec50769a1400f7ae0887061b0ec3ea6702589a0b45b9102df2c9954",
							"sha3Uncles": "0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347",
							"size": "0x30a",
							"stateRoot": "0x1c84090d7f5dc8137d6762e3d4babe10b30bf61fa827618346ae1ba8600a9629",
							"timestamp": "0x6008f03a",
							"totalDifficulty": "0xd7",
							"transactions": [` + string(lastBroadcastTxJSON) + `],
							"transactionsRoot": "0x4247bb112edbe20ee8cf406864b335f4a3aa215f65ea686c9820f056c637aca6",
							"uncles": []
						}
					}
					`))
				c.Assert(err, IsNil)
			}
		}
	}))
	s.server = server

	cfg.ChainHost = server.Listener.Addr().String()
	s.bridge, err = thorclient.NewThorchainBridge(cfg, s.m, s.thorKeys)
	c.Assert(err, IsNil)
}

func (s *UnstuckTestSuite) TearDownTest(c *C) {
	c.Assert(os.Unsetenv("NET"), IsNil)
}

func (s *UnstuckTestSuite) newUnstuckClient(c *C) (*EVMClient, func()) {
	config.Init()
	pubkeyMgr, err := pubkeymanager.NewPubKeyManager(s.bridge, s.m)
	c.Assert(err, IsNil)
	poolMgr := thorclient.NewPoolMgr(s.bridge)
	e, err := NewEVMClient(s.thorKeys, config.BifrostChainConfiguration{
		ChainID:        common.AVAXChain,
		RPCHost:        "http://" + s.server.Listener.Addr().String(),
		SolvencyBlocks: 10,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			ChainID:            common.AVAXChain,
			StartBlockHeight:   1, // avoids querying thorchain for block height
			HTTPRequestTimeout: time.Second * 10,
			GasCacheBlocks:     40,
			Concurrency:        1,
		},
	}, nil, s.bridge, s.m, pubkeyMgr, poolMgr)
	c.Assert(err, IsNil)
	c.Assert(e, NotNil)
	c.Assert(pubkeyMgr.Start(), IsNil)

	pubkeyMgr.AddPubKey(e.kw.GetPubKey(), false, common.SigningAlgoSecp256k1)
	return e, func() { c.Assert(pubkeyMgr.Stop(), IsNil) }
}

func (s *UnstuckTestSuite) TestUnstuckProcess(c *C) {
	e, stop := s.newUnstuckClient(c)
	defer stop()
	pubkey := e.kw.GetPubKey().String()

	txID1 := types2.GetRandomTxHash().String()
	txID2 := types2.GetRandomTxHash().String()
	// add some thing here
	c.Assert(e.evmScanner.blockMetaAccessor.AddSignedTxItem(types.SignedTxItem{
		Hash:        txID1,
		Height:      1022,
		VaultPubKey: pubkey,
	}), IsNil)
	c.Assert(e.evmScanner.blockMetaAccessor.AddSignedTxItem(types.SignedTxItem{
		Hash:        txID2,
		Height:      1024,
		VaultPubKey: pubkey,
	}), IsNil)
	// this should not do anything , because because all the tx has not been
	e.unstuckAction()
	items, err := e.evmScanner.blockMetaAccessor.GetSignedTxItems()
	c.Assert(err, IsNil)
	c.Assert(items, HasLen, 2)
	c.Assert(e.evmScanner.blockMetaAccessor.RemoveSignedTxItem(txID1), IsNil)
	c.Assert(e.evmScanner.blockMetaAccessor.RemoveSignedTxItem(txID2), IsNil)

	inHash := types2.GetRandomTxHash()
	pKey := types2.GetRandomPubKey()
	toAddr, _ := pKey.GetAddress(e.GetChain())
	toi := ttypes.TxOutItem{
		Chain:       e.GetChain(),
		ToAddress:   toAddr,
		VaultPubKey: e.kw.GetPubKey(),
		Coins:       common.Coins{common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000))},
		Memo:        "OUT:" + inHash.String(),
		MaxGas:      common.Gas(common.NewCoins(common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000)))),
		GasRate:     5,
		InHash:      inHash,
		Height:      800,
	}
	stuckTxID := "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"
	err = e.signerCacheManager.SetSigned(toi.CacheHash(), toi.CacheVault(e.GetChain()), stuckTxID)
	c.Assert(err, IsNil)

	c.Assert(e.evmScanner.blockMetaAccessor.AddSignedTxItem(types.SignedTxItem{
		Hash:        stuckTxID,
		Height:      800,
		VaultPubKey: pubkey,
		TxOutItem:   &toi,
	}), IsNil)
	c.Assert(e.evmScanner.blockMetaAccessor.AddSignedTxItem(types.SignedTxItem{
		Hash:        "0x96395fbdb39e33293999dc1a0a3b87c8a9e51185e177760d1482c2155bb35b87",
		Height:      800,
		VaultPubKey: pubkey,
	}), IsNil)
	// this should try to check 0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b
	e.unstuckAction()
	items, err = e.evmScanner.blockMetaAccessor.GetSignedTxItems()
	c.Assert(err, IsNil)

	// the stuck tx should be removed
	c.Assert(items, HasLen, 0)

	// signer cache item should not have been removed yet
	c.Assert(e.signerCacheManager.HasSigned(toi.CacheHash()), Equals, true)

	// removal should occur after the block containing the cancel transaction is scanned
	txIn, err := e.evmScanner.FetchTxs(int64(1), int64(1))
	c.Assert(err, IsNil)
	c.Check(len(txIn.TxArray), Equals, 1)

	// after one block the goroutine should remove from signer cache
	c.Assert(e.signerCacheManager.HasSigned(toi.CacheHash()), Equals, false)
}

// Under HaltOutbound<Chain> a cancel is still signed for every stuck outbound
// that has its TxOutItem: it is a zero-value self-send, so it moves no value.
// Cancelling a stuck external payment removes a live copy of it and frees the
// nonce for later migrations; cancelling a stuck migration keeps the churn
// moving. Only an entry without its TxOutItem is held back (fail closed).
func (s *UnstuckTestSuite) TestUnstuckUnderHaltOutbound(c *C) {
	s.haltOutbound = "1"
	config.Init()
	pubkeyMgr, err := pubkeymanager.NewPubKeyManager(s.bridge, s.m)
	c.Assert(err, IsNil)
	poolMgr := thorclient.NewPoolMgr(s.bridge)
	e, err := NewEVMClient(s.thorKeys, config.BifrostChainConfiguration{
		ChainID:        common.AVAXChain,
		RPCHost:        "http://" + s.server.Listener.Addr().String(),
		SolvencyBlocks: 10,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			ChainID:            common.AVAXChain,
			StartBlockHeight:   1, // avoids querying thorchain for block height
			HTTPRequestTimeout: time.Second * 10,
			GasCacheBlocks:     40,
			Concurrency:        1,
		},
	}, nil, s.bridge, s.m, pubkeyMgr, poolMgr)
	c.Assert(err, IsNil)
	c.Assert(pubkeyMgr.Start(), IsNil)
	defer func() { c.Assert(pubkeyMgr.Stop(), IsNil) }()
	pubkeyMgr.AddPubKey(e.kw.GetPubKey(), false, common.SigningAlgoSecp256k1)
	pubkey := e.kw.GetPubKey().String()

	asgards, err := s.bridge.GetAsgards()
	c.Assert(err, IsNil)
	c.Assert(len(asgards) > 0, Equals, true)
	migrateTo, err := asgards[0].GetAddress(e.GetChain())
	c.Assert(err, IsNil)

	gas := common.Gas(common.NewCoins(common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000))))
	coins := common.Coins{common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000))}
	externalTo, err := types2.GetRandomPubKey().GetAddress(e.GetChain())
	c.Assert(err, IsNil)
	inHash := types2.GetRandomTxHash()
	external := ttypes.TxOutItem{
		Chain: e.GetChain(), ToAddress: externalTo, VaultPubKey: e.kw.GetPubKey(), Coins: coins,
		Memo: "OUT:" + inHash.String(), MaxGas: gas, GasRate: 5, InHash: inHash, Height: 800,
	}
	migrate := ttypes.TxOutItem{
		Chain: e.GetChain(), ToAddress: migrateTo, VaultPubKey: e.kw.GetPubKey(), Coins: coins,
		Memo: "MIGRATE:1", MaxGas: gas, GasRate: 5, Height: 800,
	}

	// The external payment is the pending tx the mock RPC serves, so its cancel
	// is signed and broadcast; the migration's tx is gone from the mempool.
	externalID := "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"
	noItemID := "0x96395fbdb39e33293999dc1a0a3b87c8a9e51185e177760d1482c2155bb35b87"
	migrateID := unstuckNotFoundTxID
	for _, item := range []types.SignedTxItem{
		{Hash: externalID, Height: 800, VaultPubKey: pubkey, TxOutItem: &external},
		{Hash: noItemID, Height: 800, VaultPubKey: pubkey},
		{Hash: migrateID, Height: 800, VaultPubKey: pubkey, TxOutItem: &migrate},
	} {
		c.Assert(e.evmScanner.blockMetaAccessor.AddSignedTxItem(item), IsNil)
	}

	e.unstuckAction()

	items, err := e.evmScanner.blockMetaAccessor.GetSignedTxItems()
	c.Assert(err, IsNil)
	remaining := map[string]bool{}
	for _, item := range items {
		remaining[item.Hash] = true
	}
	c.Check(remaining, DeepEquals, map[string]bool{noItemID: true},
		Commentf("under HaltOutbound only the entry without its TxOutItem is held back"))
	c.Check(s.rawSent, Equals, 1, Commentf("the stuck external payment must be cancelled"))

	// Without the halt, the same item without a TxOutItem is processed and
	// dropped (TestUnstuckProcess), so the halt is what held it back here.
}

// halvingBridge serves THORChain halving its block time (to half the
// reference at height 1000) between unstuck's reads: the first constants read
// returns the old SigningTransactionPeriod (300), and from then on the block
// time, its history and the constants are the new ones (600 blocks at half
// the block time), as when the bridge cache refreshes between two requests.
type halvingBridge struct {
	thorclient.ThorchainBridge
	armed, halved bool
}

func (b *halvingBridge) GetConstants() (map[string]int64, error) {
	values, err := b.ThorchainBridge.GetConstants()
	if err != nil || !b.armed {
		return values, err
	}
	period := int64(300)
	if b.halved {
		period = 600
	}
	b.halved = true
	values[constants.SigningTransactionPeriod.String()] = period
	return values, nil
}

func (b *halvingBridge) GetBlockTime() (int64, constants.BlockTimeHistory, error) {
	if !b.halved {
		return b.ThorchainBridge.GetBlockTime()
	}
	half := constants.ThorchainBlockTime.Milliseconds() / 2
	return half, constants.BlockTimeHistory{{Height: 1000, Ms: half}}, nil
}

// An outbound signed one block ago is inside its signing period. Unstuck must
// pair the constants with the block time they are scaled to: the old period
// with the new, halved block time opens the window at once and would cancel
// the outbound while the signer can still re-sign it.
func (s *UnstuckTestSuite) TestUnstuckReadsConstantsWithBlockTime(c *C) {
	config.Init()
	pubkeyMgr, err := pubkeymanager.NewPubKeyManager(s.bridge, s.m)
	c.Assert(err, IsNil)
	poolMgr := thorclient.NewPoolMgr(s.bridge)
	bridge := &halvingBridge{ThorchainBridge: s.bridge}
	e, err := NewEVMClient(s.thorKeys, config.BifrostChainConfiguration{
		ChainID:        common.AVAXChain,
		RPCHost:        "http://" + s.server.Listener.Addr().String(),
		SolvencyBlocks: 10,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			ChainID:            common.AVAXChain,
			StartBlockHeight:   1, // avoids querying thorchain for block height
			HTTPRequestTimeout: time.Second * 10,
			GasCacheBlocks:     40,
			Concurrency:        1,
		},
	}, nil, bridge, s.m, pubkeyMgr, poolMgr)
	c.Assert(err, IsNil)
	c.Assert(pubkeyMgr.Start(), IsNil)
	defer func() { c.Assert(pubkeyMgr.Stop(), IsNil) }()

	inHash := types2.GetRandomTxHash()
	toi := ttypes.TxOutItem{
		Chain:       e.GetChain(),
		ToAddress:   types2.GetRandomETHAddress(),
		VaultPubKey: e.kw.GetPubKey(),
		Coins:       common.Coins{common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000))},
		Memo:        "OUT:" + inHash.String(),
		MaxGas:      common.Gas(common.NewCoins(common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000)))),
		GasRate:     5,
		InHash:      inHash,
		Height:      1023,
	}
	stuckTxID := "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"
	c.Assert(e.signerCacheManager.SetSigned(toi.CacheHash(), toi.CacheVault(e.GetChain()), stuckTxID), IsNil)
	c.Assert(e.evmScanner.blockMetaAccessor.AddSignedTxItem(types.SignedTxItem{
		Hash:        stuckTxID,
		Height:      1023,
		VaultPubKey: e.kw.GetPubKey().String(),
		TxOutItem:   &toi,
	}), IsNil)

	bridge.armed = true
	e.unstuckAction()
	c.Assert(bridge.halved, Equals, true)
	items, err := e.evmScanner.blockMetaAccessor.GetSignedTxItems()
	c.Assert(err, IsNil)
	c.Check(items, HasLen, 1)
	c.Check(e.signerCacheManager.HasSigned(toi.CacheHash()), Equals, true)
}

func (s *UnstuckTestSuite) TestUnstuckCacheOwnership(c *C) {
	e, stop := s.newUnstuckClient(c)
	defer stop()
	toi := ttypes.TxOutItem{Chain: e.GetChain(), VaultPubKey: e.kw.GetPubKey(), Height: 800}
	item := types.SignedTxItem{
		Hash:        "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b",
		VaultPubKey: toi.VaultPubKey.String(), TxOutItem: &toi,
	}
	key, vault := toi.CacheHash(), toi.CacheVault(e.GetChain())
	cache := e.signerCacheManager
	c.Assert(cache.SetSigned(key, vault, "o"), IsNil)
	c.Assert(e.unstuckTx(e.logger, item), IsNil)
	c.Assert(s.rawSent, Equals, 1)
	c.Assert(s.lastBroadcastTx, Not(Equals), "")
	c.Assert(cache.MayHaveSignedTx(s.lastBroadcastTx), Equals, false)
	latest, err := cache.GetLatestRecordedTx(vault)
	c.Assert(err, IsNil)
	c.Assert(latest, Equals, "o")
	txIn, err := e.evmScanner.FetchTxs(1, 1)
	c.Assert(err, IsNil)
	c.Assert(txIn.TxArray, HasLen, 1)
	owner, err := cache.GetTransactionHash(key)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, "o")
	c.Assert(cache.HasSigned(key), Equals, true)
}

func (s *UnstuckTestSuite) TestMinedCancelReleasesObservedOriginal(c *C) {
	e, stop := s.newUnstuckClient(c)
	defer stop()
	inHash := types2.GetRandomTxHash()
	toi := ttypes.TxOutItem{
		Chain:       e.GetChain(),
		ToAddress:   types2.GetRandomETHAddress(),
		VaultPubKey: e.kw.GetPubKey(),
		Coins:       common.NewCoins(common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000))),
		Memo:        "OUT:" + inHash.String(),
		InHash:      inHash,
		Height:      800,
	}
	item := types.SignedTxItem{
		Hash:        "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b",
		VaultPubKey: toi.VaultPubKey.String(), TxOutItem: &toi,
	}
	key := toi.CacheHash()
	cache := e.signerCacheManager
	c.Assert(cache.SetSignedWithExpiry(key, toi.CacheVault(e.GetChain()), item.Hash, 1), IsNil)
	c.Assert(e.unstuckTx(e.logger, item), IsNil)
	c.Assert(s.rawSent, Equals, 1)
	cancelHash := s.lastBroadcastTx
	c.Assert(cancelHash, Not(Equals), "")
	owner, err := cache.GetTransactionHash(key)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, cancelHash)
	// The first cancel can win the nonce after a second cancel is recorded.
	recorded, err := cache.RecordCancelIfCurrent(key, toi.CacheVault(e.GetChain()), item.Hash, "cancel-2", 1)
	c.Assert(err, IsNil)
	c.Assert(recorded, Equals, true)

	observation := ttypes.TxInItem{
		Tx:                  strings.TrimPrefix(item.Hash, "0x"),
		Memo:                toi.Memo,
		To:                  toi.ToAddress.String(),
		Coins:               toi.Coins,
		ObservedVaultPubKey: toi.VaultPubKey,
	}
	c.Assert(observation.CacheHash(e.GetChain(), inHash.String()), Equals, key)
	e.OnObservedTxIn(observation, 1)
	latest, err := cache.GetLatestRecordedTx(observation.CacheVault(e.GetChain()))
	c.Assert(err, IsNil)
	c.Assert(latest, Equals, observation.Tx)
	c.Assert(cache.HasSigned(key), Equals, true)

	txIn, err := e.evmScanner.FetchTxs(1, 1)
	c.Assert(err, IsNil)
	c.Assert(txIn.TxArray, HasLen, 1)
	c.Assert(cache.HasSigned(key), Equals, false)
}

func (s *UnstuckTestSuite) TestUnstuckCacheOutcomes(c *C) {
	e, stop := s.newUnstuckClient(c)
	defer stop()
	toi := ttypes.TxOutItem{Chain: e.GetChain(), VaultPubKey: e.kw.GetPubKey(), Height: 800}
	item := types.SignedTxItem{Hash: unstuckNotFoundTxID, VaultPubKey: toi.VaultPubKey.String(), TxOutItem: &toi}
	key, vault := toi.CacheHash(), toi.CacheVault(e.GetChain())
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	c.Assert(err, IsNil)
	cache, err := signercache.NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	e.signerCacheManager = cache

	c.Assert(cache.SetSignedWithExpiry(key, vault, item.Hash, 1), IsNil)
	// Confirming an earlier cancel releases the item but retains the
	// reverse mapping of the original for late receipts.
	registered, registerErr := cache.RecordCancelIfCurrent(key, vault, item.Hash, "first", 1)
	c.Assert(registerErr, IsNil)
	c.Assert(registered, Equals, true)
	cache.RemoveSigned("first")
	c.Assert(cache.MayHaveSignedTx(item.Hash), Equals, true)
	c.Assert(cache.SetSignedWithExpiry(key, vault, "b", 1), IsNil)
	c.Assert(e.unstuckTx(e.logger, item), IsNil)
	owner, err := cache.GetTransactionHash(key)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, "b")
	cache.RemoveSigned("b")
	c.Assert(cache.SetSignedWithExpiry(key, vault, item.Hash, 1), IsNil)
	recorded, err := cache.RecordCancelIfCurrent(key, vault, item.Hash, "c", 1)
	c.Assert(err, IsNil)
	c.Assert(recorded, Equals, true)
	c.Assert(e.unstuckTx(e.logger, item), IsNil)
	owner, err = cache.GetTransactionHash(key)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, "c")
	c.Assert(cache.SetSignedWithExpiry(key, vault, item.Hash, 1), IsNil)
	c.Assert(e.unstuckTx(e.logger, item), IsNil)
	c.Assert(cache.HasSigned(key), Equals, true)
	cache.RemoveSigned("c")
	c.Assert(cache.HasSigned(key), Equals, false)

	item.Hash = "0x88df016429689c079f3b2f6ad39fa052532c56795b733da78a91ebe6a713944b"
	c.Assert(cache.SetSignedWithExpiry(key, vault, item.Hash, 1), IsNil)
	s.refuseSend = true
	c.Assert(e.unstuckTx(e.logger, item), ErrorMatches, ".*replacement transaction underpriced.*")
	owner, err = cache.GetTransactionHash(key)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, item.Hash)
	s.refuseSend = false

	c.Assert(cache.SetSignedWithExpiry("dropped", vault, unstuckNotFoundTxID, 1), IsNil)
	c.Assert(db.SetReadOnly(), IsNil)
	c.Assert(e.unstuckTx(e.logger, item), IsNil)
	c.Assert(s.rawSent, Equals, 2)
	owner, err = cache.GetTransactionHash(key)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, item.Hash)
	c.Assert(cache.MayHaveSignedTx(s.lastBroadcastTx), Equals, false)
	item.Hash = unstuckNotFoundTxID
	c.Assert(e.unstuckTx(e.logger, item), ErrorMatches, ".*failed to release dropped transaction:.*")
	c.Assert(cache.HasSigned("dropped"), Equals, true)

	// A failed cache must only delay observations that need a guard.
	for _, memo := range []string{"not-a-memo", "MIGRATE:123"} {
		c.Assert(e.OnObservedTxInDurable(ttypes.TxInItem{Memo: memo}, 1), IsNil)
	}
	outbound := ttypes.TxInItem{Tx: item.Hash, Memo: "OUT:" + types2.GetRandomTxHash().String()}
	c.Assert(errors.Is(e.OnObservedTxInDurable(outbound, 1), leveldb.ErrReadOnly), Equals, true)
	c.Assert(db.Close(), IsNil)
	e.signingReady.Store(true)
	payload, checkpoint, observation, err := e.SignTx(toi, 1)
	c.Assert(errors.Is(err, signercache.ErrSignerCacheUnavailable), Equals, true)
	c.Assert(payload, IsNil)
	c.Assert(checkpoint, IsNil)
	c.Assert(observation, IsNil)
}

func (s *UnstuckTestSuite) TestFinalObservationCannotResolveConflict(c *C) {
	e, stop := s.newUnstuckClient(c)
	defer stop()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	c.Assert(err, IsNil)
	defer db.Close()
	cache, err := signercache.NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	e.signerCacheManager = cache
	inHash := types2.GetRandomTxHash()
	obs := ttypes.TxInItem{
		Tx: types2.GetRandomTxHash().String(), Memo: "OUT:" + inHash.String(),
		To: types2.GetRandomETHAddress().String(), ObservedVaultPubKey: e.kw.GetPubKey(),
		Coins:                common.NewCoins(common.NewCoin(e.GetChain().GetGasAsset(), cosmos.NewUint(100000000))),
		CommittedUnFinalised: true,
	}
	key, vault := obs.CacheHash(e.GetChain(), inHash.String()), obs.CacheVault(e.GetChain())
	c.Assert(cache.SetSigned(key, vault, "other"), IsNil)
	c.Assert(cache.SetSignedWithExpiry(key, vault, obs.Tx, 1), IsNil)
	c.Assert(e.OnObservedTxInDurable(obs, 1), IsNil)
	_, err = cache.GetTransactionHash(key)
	c.Assert(err, Equals, signercache.ErrSignerCacheConflict)
	cache.RemoveSigned(obs.Tx)
	c.Assert(cache.HasSigned(key), Equals, true)
	obs.CommittedUnFinalised = false
	c.Assert(e.OnObservedTxInDurable(obs, 1), IsNil)
	owner, err := cache.GetTransactionHash(key)
	c.Assert(err, Equals, signercache.ErrSignerCacheConflict)
	c.Assert(owner, Equals, "")
	c.Assert(db.SetReadOnly(), IsNil)
	c.Assert(errors.Is(e.OnObservedTxInDurable(obs, 1), leveldb.ErrReadOnly), Equals, true)
}
