package utxo

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/gascontract"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/mock"
	utxorpcc "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/zcash"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type ZcashSignerSuite struct {
	client   *Client
	chainRpc *httptest.Server
	thorApi  *httptest.Server
	bridge   thorclient.ThorchainBridge
	cfg      config.BifrostChainConfiguration
	m        *metrics.Metrics
	db       *leveldb.DB
	keys     *thorclient.Keys
}

var _ = Suite(&ZcashSignerSuite{})

func zecFixtureVaultPubKey(c *C) common.PubKey {
	raw := "thorpub1addwnpepqt7qug8vk9r3saw8n4r803ydj2g3dqwx0mvq5akhnze86fc536xcy2cr8a2"
	if common.CurrentChainNetwork == common.MockNet {
		raw = "tthorpub1zcjduepqrcthx0ke3r2z39rp42xrr777af7qfcs6wcxtxck6tj9j0ap8cl0q0msnrn"
	}

	pubKey, err := common.NewPubKey(raw)
	c.Assert(err, IsNil)
	return pubKey
}

func (s *ZcashSignerSuite) SetUpSuite(c *C) {
	types2.SetupConfigForTest()
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	kb := cKeys.NewInMemory(cdc)
	_, _, err := kb.NewMnemonic(bob, cKeys.English, cmd.THORChainHDPath, password, hd.Secp256k1)
	c.Assert(err, IsNil)
	s.keys = thorclient.NewKeysWithKeybase(kb, bob, password)
}

func (s *ZcashSignerSuite) SetUpTest(c *C) {
	s.m = GetMetricForTest(c, common.ZECChain)
	s.cfg = config.BifrostChainConfiguration{
		ChainID:     "ZEC",
		UserName:    bob,
		Password:    password,
		DisableTLS:  true,
		HTTPostMode: true,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			StartBlockHeight: 1, // avoids querying thorchain for block height
		},
	}

	ns := strconv.Itoa(time.Now().Nanosecond())
	thordir := filepath.Join(os.TempDir(), ns, ".thorcli")
	cfg := config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       "localhost",
		SignerName:      bob,
		SignerPasswd:    password,
		ChainHomeFolder: thordir,
	}

	s.chainRpc = mock.NewChainRpc(common.ZECChain)
	s.thorApi = mock.NewThornodeApi()

	var err error
	s.cfg.RPCHost = s.chainRpc.Listener.Addr().String()
	cfg.ChainHost = s.thorApi.Listener.Addr().String()
	s.bridge, err = thorclient.NewThorchainBridge(cfg, s.m, s.keys)
	c.Assert(err, IsNil)
	s.client, err = NewClient(s.keys, s.cfg, nil, s.bridge, s.m)
	c.Assert(err, IsNil)
	memStorage := storage.NewMemStorage()
	db, err := leveldb.Open(memStorage, nil)
	c.Assert(err, IsNil)
	s.db = db
	s.client.temporalStorage, err = utxo.NewTemporalStorage(db, 0)
	c.Assert(err, IsNil)
	c.Assert(s.client, NotNil)
}

func (s *ZcashSignerSuite) TearDownTest(c *C) {
	s.chainRpc.Close()
	s.thorApi.Close()
	c.Assert(s.db.Close(), IsNil)
}

// TestSignTx tests transaction signing with various error cases.
// Tests: wrong chain, invalid pubkey, invalid address, and insufficient UTXOs.
func (s *ZcashSignerSuite) TestSignTx(c *C) {
	testCases := []struct {
		Name        string
		TxOutItem   stypes.TxOutItem
		ExpectError bool
		ExpectNil   bool
		Reason      string
	}{
		{
			Name: "Wrong chain returns error",
			TxOutItem: stypes.TxOutItem{
				Chain:       common.ETHChain, // Wrong chain
				ToAddress:   types2.GetRandomETHAddress(),
				VaultPubKey: types2.GetRandomPubKey(),
				Coins: common.Coins{
					common.NewCoin(common.ZECAsset, cosmos.NewUint(10000000000)),
				},
				MaxGas: common.Gas{
					common.NewCoin(common.ZECAsset, cosmos.NewUint(1001)),
				},
			},
			ExpectError: true,
			ExpectNil:   true,
			Reason:      "ETH chain tx should not be signed by ZEC client",
		},
		{
			Name: "Invalid pubkey returns error",
			TxOutItem: stypes.TxOutItem{
				Chain:       common.ZECChain,
				ToAddress:   "t1RMxNfN8Q7iwZw7UJB4CqzatxsBmGeYMe2",
				VaultPubKey: common.PubKey("invalidpubkey"), // Invalid
				Coins: common.Coins{
					common.NewCoin(common.ZECAsset, cosmos.NewUint(10000000000)),
				},
				MaxGas: common.Gas{
					common.NewCoin(common.ZECAsset, cosmos.NewUint(1001)),
				},
			},
			ExpectError: true,
			ExpectNil:   true,
			Reason:      "Invalid pubkey cannot derive signing key",
		},
		{
			Name: "Invalid to address returns error",
			TxOutItem: stypes.TxOutItem{
				Chain:       common.ZECChain,
				ToAddress:   "invalidaddress", // Invalid ZEC address
				VaultPubKey: types2.GetRandomPubKey(),
				Coins: common.Coins{
					common.NewCoin(common.ZECAsset, cosmos.NewUint(10000000000)),
				},
				MaxGas: common.Gas{
					common.NewCoin(common.ZECAsset, cosmos.NewUint(1001)),
				},
			},
			ExpectError: true,
			ExpectNil:   true,
			Reason:      "Invalid destination address cannot create output script",
		},
	}

	for i, tc := range testCases {
		result, _, _, err := s.client.SignTx(tc.TxOutItem, int64(i+1))
		if tc.ExpectError {
			c.Assert(err, NotNil, Commentf("Test case: %s - %s", tc.Name, tc.Reason))
		} else {
			c.Assert(err, IsNil, Commentf("Test case: %s - %s", tc.Name, tc.Reason))
		}
		if tc.ExpectNil {
			c.Assert(result, IsNil, Commentf("Test case: %s - %s", tc.Name, tc.Reason))
		}
	}
}

// TestSignTxInsufficientUTXOs tests that signing fails when there are no UTXOs available.
// This verifies the UTXO selection logic properly reports insufficient funds.
func (s *ZcashSignerSuite) TestSignTxInsufficientUTXOs(c *C) {
	addr, err := types2.GetRandomPubKey().GetAddress(common.ZECChain)
	c.Assert(err, IsNil)
	inHash := thorchain.GetRandomTxHash()
	memo := "OUT:" + inHash.String() // Memo must be parsable

	txOutItem := stypes.TxOutItem{
		Chain:       common.ZECChain,
		ToAddress:   addr,
		VaultPubKey: "tthorpub1addwnpepqw2k68efthm08f0f5akhjs6fk5j2pze4wkwt4fmnymf9yd463puruhh0lyz",
		Coins: common.Coins{
			common.NewCoin(common.ZECAsset, cosmos.NewUint(10)),
		},
		MaxGas: common.Gas{
			common.NewCoin(common.ZECAsset, cosmos.NewUint(1000)),
		},
		InHash:  inHash,
		OutHash: "",
		Memo:    memo,
	}

	// Add a block meta with customer transaction
	txHash := "500468e8f504eaeee3c53f826dac132dbff2abf824b5361d10d712a199917d65"
	blockMeta := utxo.NewBlockMeta("0000000000d2c231aea395dfd756cbc15adf86ef95b8229aabb2609f12d35555",
		100,
		"0000000000873c222527135b3817b3be88bb0569d8a58fb7860260c22ce823bb")
	blockMeta.AddCustomerTransaction(txHash)
	c.Assert(s.client.temporalStorage.SaveBlockMeta(blockMeta.Height, blockMeta), IsNil)

	// Set up private key for signing - but listunspent will return 0 UTXOs
	// for this address because the fixture doesn't match the derived vault address
	priKeyBuf, err := hex.DecodeString("b404c5ec58116b5f0fe13464a92e46626fc5db130e418cbce98df86ffe9317c5")
	c.Assert(err, IsNil)
	pkey, _ := btcec.PrivKeyFromBytes(btcec.S256(), priKeyBuf)
	c.Assert(pkey, NotNil)
	c.Assert(pkey.PubKey(), NotNil)
	s.client.nodePrivKey = pkey
	s.client.nodePubKey, err = bech32AccountPubKey(pkey)
	c.Assert(err, IsNil)
	txOutItem.VaultPubKey = s.client.nodePubKey

	// Signing should fail due to insufficient UTXOs
	buf, _, _, err := s.client.SignTx(txOutItem, 1)
	c.Assert(err, NotNil, Commentf("Expected error due to insufficient UTXOs"))
	c.Assert(buf, IsNil)
}

func (s *ZcashSignerSuite) TestVinsUnspentRejectsSpentCachedZECInput(c *C) {
	const txID = "500468e8f504eaeee3c53f826dac132dbff2abf824b5361d10d712a199917d65"
	hash, err := chainhash.NewHashFromStr(txID)
	c.Assert(err, IsNil)

	tx := stypes.TxOutItem{
		Chain:       common.ZECChain,
		VaultPubKey: zecFixtureVaultPubKey(c),
	}
	vin := wire.NewTxIn(wire.NewOutPoint(hash, 0), nil, nil)

	unspent, err := s.client.vinsUnspent(tx, []*wire.TxIn{vin})
	c.Assert(err, IsNil)
	c.Assert(unspent, Equals, true)

	c.Assert(s.client.temporalStorage.SetSpentUtxos([]string{formatUtxoKey(txID, 0)}, 123), IsNil)

	unspent, err = s.client.vinsUnspent(tx, []*wire.TxIn{vin})
	c.Assert(err, IsNil)
	c.Assert(unspent, Equals, false)
}

// TestBroadcastTx tests transaction broadcasting behavior.
// Empty and malformed payloads must fail before submission.
func (s *ZcashSignerSuite) TestBroadcastTx(c *C) {
	txOutItem := stypes.TxOutItem{
		Chain:       common.ZECChain,
		ToAddress:   "t1RMxNfN8Q7iwZw7UJB4CqzatxsBmGeYMe2",
		VaultPubKey: types2.GetRandomPubKey(),
		Coins: common.Coins{
			common.NewCoin(common.ZECAsset, cosmos.NewUint(10)),
		},
		MaxGas: common.Gas{
			common.NewCoin(common.ZECAsset, cosmos.NewUint(1)),
		},
	}

	// Empty payload should return error
	emptyInput := []byte{}
	_, err := s.client.BroadcastTx(txOutItem, emptyInput)
	c.Assert(err, NotNil, Commentf("Empty payload should fail"))
	c.Assert(strings.Contains(err.Error(), "empty"), Equals, true,
		Commentf("Error should mention empty payload: %v", err))

	// Malformed payloads cannot bypass the expiry check.
	_, err = s.client.BroadcastTx(txOutItem, []byte("invalid payload"))
	c.Assert(err, ErrorMatches, "invalid ZEC payload: .*")
}

// zecPayloadTxID computes the native ID used by retry and cache assertions.
func zecPayloadTxID(payload []byte) string {
	tx, err := zcash.ParseTx(payload)
	if err != nil {
		panic(err)
	}
	id, err := tx.ID()
	if err != nil {
		panic(err)
	}
	return id.String()
}

// TestBroadcastTxAlreadyInBlockChainMarksSignerCache verifies that the
// "already in block chain" path is treated as success and recorded in signer cache.
func (s *ZcashSignerSuite) TestBroadcastTxAlreadyInBlockChainMarksSignerCache(c *C) {
	txOutItem := stypes.TxOutItem{
		Chain:       common.ZECChain,
		ToAddress:   "t1RMxNfN8Q7iwZw7UJB4CqzatxsBmGeYMe2",
		VaultPubKey: types2.GetRandomPubKey(),
		Coins: common.Coins{
			common.NewCoin(common.ZECAsset, cosmos.NewUint(10)),
		},
		MaxGas: common.Gas{
			common.NewCoin(common.ZECAsset, cosmos.NewUint(1)),
		},
		InHash: thorchain.GetRandomTxHash(),
		Memo:   "OUT:" + thorchain.GetRandomTxHash().String(),
	}
	payload := zecExpiryPayload(c, 6, 20000)

	rpcServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		c.Assert(err, IsNil)
		c.Assert(req.Body.Close(), IsNil)

		var resp string
		switch {
		case strings.Contains(string(body), `"method":"getblockcount"`):
			resp = `{"result":12345,"error":null,"id":1}`
		case strings.Contains(string(body), `"method":"sendrawtransaction"`):
			resp = `{"result":null,"error":{"code":-27,"message":"already in block chain"},"id":1}`
		default:
			c.Fatalf("unexpected RPC request body: %s", body)
		}

		_, err = rw.Write([]byte(resp))
		c.Assert(err, IsNil)
	}))
	defer rpcServer.Close()

	testRPC, err := utxorpcc.NewClient(
		rpcServer.Listener.Addr().String(),
		s.cfg.UserName,
		s.cfg.Password,
		0,
		time.Second,
		common.ZECChain,
		s.client.log,
	)
	c.Assert(err, IsNil)

	originalRPC := s.client.rpc
	s.client.rpc = testRPC
	defer func() {
		s.client.rpc = originalRPC
	}()

	c.Assert(s.client.signerCacheManager.HasSigned(txOutItem.CacheHash()), Equals, false)

	txid, err := s.client.BroadcastTx(txOutItem, payload)
	c.Assert(err, IsNil)
	c.Assert(txid, Equals, zecPayloadTxID(payload))
	c.Assert(s.client.signerCacheManager.HasSigned(txOutItem.CacheHash()), Equals, true)

	latestTx, err := s.client.signerCacheManager.GetLatestRecordedTx(txOutItem.CacheVault(common.ZECChain))
	c.Assert(err, IsNil)
	c.Assert(latestTx, Equals, txid)
}

// TestIsSelfTransaction tests detection of transactions originated by this node.
// Transactions stored in block meta as "self" should be recognized.
func (s *ZcashSignerSuite) TestIsSelfTransaction(c *C) {
	testHash := "500468e8f504eaeee3c53f826dac132dbff2abf824b5361d10d712a199917d65"

	// Initially, transaction should not be recognized as self
	c.Check(s.client.isSelfTransaction(testHash), Equals, false,
		Commentf("Unknown transaction should not be self"))

	// Add to block meta as self transaction
	bm := utxo.NewBlockMeta("", 1024, "")
	bm.AddSelfTransaction(testHash)
	c.Assert(s.client.temporalStorage.SaveBlockMeta(1024, bm), IsNil)

	// Now it should be recognized
	c.Check(s.client.isSelfTransaction(testHash), Equals, true,
		Commentf("Transaction in self meta should be recognized"))
}

func (s *ZcashSignerSuite) TestGetGasCoinZEC(c *C) {
	testCases := []struct {
		Vin         int
		Memo        string
		Info        string
		ExpectedGas uint64
	}{
		{
			Info:        "no memo: the 2 grace actions cover 1 vin and 2 vout",
			Vin:         1,
			Memo:        "",
			ExpectedGas: 2_000,
		},
		{
			Info:        "short memo: 3 logical actions (68+15=83 byte) == 3 vin",
			Vin:         3,
			Memo:        "TEST",
			ExpectedGas: 3_000,
		},
		{
			Info:        "more logical actions from vin than memo",
			Vin:         6,
			Memo:        "TEST",
			ExpectedGas: 6_000,
		},
		{
			Info:        "196-byte memo is an OP_RETURN and 6 continuation outputs: 11 logical actions (68+92+6*34=364 byte)",
			Vin:         4,
			Memo:        "OUT:2180B871F2DEA2546E1403DBFE9C26B062ABAFFD979CF3A65F2B4D2230105CF12180B871F2DEA2546E1403DBFE9C26B062ABAFFD979CF3A65F2B4D2230105CF12180B871F2DEA2546E1403DBFE9C26B062ABAFFD979CF3A65F2B4D2230105CF1",
			ExpectedGas: 11_000,
		},
		{
			Info:        "68-byte memo: 5 logical actions (68+79=147 byte)",
			Vin:         4,
			Memo:        "OUT:2180B871F2DEA2546E1403DBFE9C26B062ABAFFD979CF3A65F2B4D2230105CF1",
			ExpectedGas: 5_000,
		},
	}

	for _, tc := range testCases {
		tx := wire.NewMsgTx(wire.TxVersion)
		for i := 0; i < tc.Vin; i++ {
			tx.AddTxIn(&wire.TxIn{})
		}

		memoScripts, err := zecMemoScripts(tc.Memo)
		c.Assert(err, IsNil)
		gas := s.client.getGasCoinZEC(tx, memoScripts)
		c.Assert(gas.Amount.Uint64(), Equals, tc.ExpectedGas, Commentf("vin=%d, memo=%d => %s, got: %d", len(tx.TxIn), len(tc.Memo), tc.Info, gas.Amount.Uint64()))
	}
}

// The outbound data budget must stay within the signer's ZIP-317 fee estimate. Check actual output sizes and miner fees, not just memo round trips.
func (s *ZcashSignerSuite) TestZECOutboundMemoBudgetFee(c *C) {
	const solID = "665AC1Eykegia919xTjKPY42J9dzVBadaEVZ2mMm3YTPjumRUVGPxZwmNae8r1QHF9QWF1N564Qsob8PdbnpaKfe"
	for _, id := range []string{strings.Repeat("A", 64), solID} {
		for _, prefix := range []string{"OUT:", "REFUND:"} {
			fixture := s.newZecExpiryFixture(c)
			tx := fixture.tx
			tx.InHash = common.TxID(id)
			tx.Memo = prefix + id
			// Fill the allowed data budget, preserving an oversized reference.
			if remaining := common.ZECChain.MaxOutboundMemoLength() - len(tx.Memo) - 1; remaining >= 0 {
				tx.Memo += "|" + strings.Repeat("x", remaining)
			}
			_, checkpoint, _, err := s.client.SignTx(tx, 1237)
			fixture.rpcServer.Close()
			// A deliberate signing failure exposes the real transaction plan.
			c.Assert(err, ErrorMatches, "(?s).*injected signing failure.*")
			var plan utxo.SignCheckpoint
			c.Assert(json.Unmarshal(checkpoint, &plan), IsNil)
			var unsigned wire.MsgTx
			c.Assert(unsigned.Deserialize(bytes.NewReader(plan.UnsignedTx)), IsNil)
			var inputs, outputs int64
			for _, amount := range plan.IndividualAmounts {
				inputs += amount
			}
			outputBytes := 0
			for _, output := range unsigned.TxOut {
				outputs += output.Value
				outputBytes += output.SerializeSize()
			}
			c.Assert(len(unsigned.TxIn), Equals, 1)
			c.Assert(inputs, Equals, int64(150000000))
			// One standard P2PKH input; ZIP-317 counts all serialized outputs,
			// including OP_RETURN and continuation outputs. Dust is an output,
			// so inputs minus all outputs is the fee paid to miners.
			actions := max(2, len(unsigned.TxIn), (outputBytes+33)/34)
			conventionalFee := int64(1000 * actions)
			c.Check(inputs-outputs >= conventionalFee, Equals, true,
				Commentf("memo bytes %d, miner fee %d, conventional fee %d", len(tx.Memo), inputs-outputs, conventionalFee))
		}
	}
}

// zecExtendedMemoLength is the longest memo the UTXO signers carry with continuation
// outputs: 79 bytes in the OP_RETURN and 8 continuation outputs of 20 bytes.
const zecExtendedMemoLength = 79 + 8*20

// zip317ConventionalFee returns the ZIP-317 conventional fee of a transparent
// transaction at the 1,000 zats per logical action Zebra charges from 6.4.0,
// counting each P2PKH input (at most 150 bytes signed) as one action and the
// outputs at their serialized size.
func zip317ConventionalFee(c *C, tx *wire.MsgTx) int64 {
	outBytes := 0
	for _, out := range tx.TxOut {
		c.Assert(len(out.PkScript) < 0xfd, Equals, true)
		outBytes += 8 + 1 + len(out.PkScript) // value, one-byte script length, script
	}
	return int64(1000 * max(2, len(tx.TxIn), (outBytes+33)/34))
}

// zecFeeTestTx returns a transaction with inputCount inputs, P2PKH customer and
// change outputs and the memo outputs of memo, the outputs buildTx makes.
func zecFeeTestTx(c *C, inputCount int, memo string) *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	for i := 0; i < inputCount; i++ {
		tx.AddTxIn(&wire.TxIn{})
	}
	p2pkh, err := zcash.PayToPubKeyHashScript(make([]byte, 20))
	c.Assert(err, IsNil)
	tx.AddTxOut(wire.NewTxOut(1, p2pkh))
	tx.AddTxOut(wire.NewTxOut(1, p2pkh))
	memoScripts, err := zecMemoScripts(memo)
	c.Assert(err, IsNil)
	for _, script := range memoScripts {
		tx.AddTxOut(wire.NewTxOut(0, script))
	}
	return tx
}

// The ZEC fee is the ZIP-317 conventional fee of the outputs buildTx makes, for
// every memo length the signer accepts, including memos split into continuation
// outputs.
func (s *ZcashSignerSuite) TestZECFeeIsZip317ConventionalFee(c *C) {
	for length := 0; length <= constants.MaxMemoSize; length++ {
		memo := strings.Repeat("X", length)
		memoScripts, err := zecMemoScripts(memo)
		c.Assert(err, IsNil)
		for _, inputs := range []int{1, 2, 5, 13, 16, 30} {
			conventional := zip317ConventionalFee(c, zecFeeTestTx(c, inputs, memo))
			c.Check(int64(zecFee(inputs, memoScripts)), Equals, conventional, Commentf("%d B, %d inputs", length, inputs))
		}
	}

	// Fixed points at one input: no memo, a 64-hex reference, the largest single
	// OP_RETURN, the first continuation output, and the longest memos.
	for _, tc := range []struct {
		length int
		fee    int64
	}{{0, 2000}, {68, 5000}, {80, 5000}, {81, 6000}, {129, 8000}, {zecExtendedMemoLength, 13000}, {constants.MaxMemoSize, 14000}} {
		memoScripts, err := zecMemoScripts(strings.Repeat("X", tc.length))
		c.Assert(err, IsNil)
		c.Check(int64(zecFee(1, memoScripts)), Equals, tc.fee, Commentf("%d B", tc.length))
	}
}

// ZEC outbounds whose passthrough data takes the memo past 80 bytes pay the ZIP-317
// conventional fee of the transaction signed, with or without MaxGas.
func (s *ZcashSignerSuite) TestZECExtendedMemoFeeMeetsZip317(c *C) {
	inHash := strings.Repeat("A", 64)
	ref := "OUT:" + inHash
	for _, tc := range []struct {
		length, continuations int
		fee                   int64
	}{
		{length: 80, continuations: 0, fee: 5_000},
		{length: 81, continuations: 1, fee: 6_000},
		{length: 129, continuations: 3, fee: 8_000},
		{length: zecExtendedMemoLength, continuations: 8, fee: 13_000},
		{length: constants.MaxMemoSize, continuations: 9, fee: 14_000},
	} {
		for _, withMaxGas := range []bool{true, false} {
			fixture := s.newZecExpiryFixture(c)
			s.client.minRelayFeeSats.Store(0)
			tx := fixture.tx
			tx.InHash = common.TxID(inHash)
			tx.Memo = ref + "|" + strings.Repeat("x", tc.length-len(ref)-1)
			if !withMaxGas {
				tx.MaxGas = nil
			}
			comment := Commentf("memo %d B, MaxGas %v", tc.length, withMaxGas)
			_, checkpointBytes, _, err := s.client.SignTx(tx, 1237)
			fixture.rpcServer.Close()
			c.Assert(err, ErrorMatches, "(?s).*injected signing failure.*", comment)
			var checkpoint utxo.SignCheckpoint
			c.Assert(json.Unmarshal(checkpointBytes, &checkpoint), IsNil, comment)
			unsigned := &wire.MsgTx{}
			c.Assert(unsigned.Deserialize(bytes.NewReader(checkpoint.UnsignedTx)), IsNil, comment)
			// customer, change and OP_RETURN outputs, then the continuation outputs
			c.Assert(unsigned.TxOut, HasLen, 3+tc.continuations, comment)
			var inputs, outputs int64
			for _, amount := range checkpoint.IndividualAmounts {
				inputs += amount
			}
			for _, output := range unsigned.TxOut {
				outputs += output.Value
			}
			fee := inputs - outputs
			c.Check(fee, Equals, zip317ConventionalFee(c, unsigned), comment)
			c.Check(fee, Equals, tc.fee, comment)
		}
	}
}

// zecCheckpointFee returns the unsigned transaction in a ZEC sign checkpoint and the
// fee it pays.
func zecCheckpointFee(c *C, checkpointBytes []byte) (*wire.MsgTx, int64) {
	var checkpoint utxo.SignCheckpoint
	c.Assert(json.Unmarshal(checkpointBytes, &checkpoint), IsNil)
	unsigned := &wire.MsgTx{}
	c.Assert(unsigned.Deserialize(bytes.NewReader(checkpoint.UnsignedTx)), IsNil)
	var fee int64
	for _, amount := range checkpoint.IndividualAmounts {
		fee += amount
	}
	for _, output := range unsigned.TxOut {
		fee -= output.Value
	}
	return unsigned, fee
}

// Input selection has no fixed input limit. When a payment needs inputs whose ZIP-317
// fee exceeds MaxGas, the signer must refuse before signing instead of signing a
// transaction Zebra rejects, and sign once MaxGas covers that fee.
func (s *ZcashSignerSuite) TestZECFeeAboveMaxGasIsNotSigned(c *C) {
	fixture := s.newZecExpiryFixture(c)
	defer fixture.rpcServer.Close()
	s.client.minRelayFeeSats.Store(0)
	candidate, view, restore := s.zecInputSelectionCandidates(c, fixture)
	defer restore()
	// 21 inputs only cover the payment, so it takes 22: a 22,000 zat fee
	candidates := make([]zecInputSelectionCandidate, 0, 22)
	for i := 1; i <= 22; i++ {
		candidates = append(candidates, candidate(fmt.Sprintf("%064x", i), fixture.bridge.observedHeight-100, 0, 5_000_000))
	}
	view.Store(candidates)
	tx := fixture.tx
	tx.Memo = "OUT:" + strings.Repeat("A", 64)
	tx.Coins = common.NewCoins(common.NewCoin(common.ZECAsset, cosmos.NewUint(105_000_000)))

	tx.MaxGas = common.Gas{common.NewCoin(common.ZECAsset, cosmos.NewUint(21_999))}
	_, checkpointBytes, _, err := s.client.SignTx(tx, 1237)
	c.Assert(err, ErrorMatches, "ZEC fee 21999 after limits is below the ZIP-317 fee 22000 for 22 inputs")
	c.Assert(checkpointBytes, IsNil)
	c.Assert(fixture.signer.digests, HasLen, 0)

	tx.MaxGas = common.Gas{common.NewCoin(common.ZECAsset, cosmos.NewUint(22_000))}
	_, checkpointBytes, _, err = s.client.SignTx(tx, 1237)
	c.Assert(err, ErrorMatches, "(?s).*injected signing failure.*")
	unsigned, fee := zecCheckpointFee(c, checkpointBytes)
	c.Assert(unsigned.TxIn, HasLen, 22)
	c.Check(fee, Equals, int64(22_000))
	c.Check(fee, Equals, zip317ConventionalFee(c, unsigned))
}

// THORNode reserves only MaxGas in a vault for an outbound of the gas asset. The
// reported rate must make that reserve fund the longest memo: its ZIP-317 fee and
// the value locked in its unspendable continuation outputs.
func (s *ZcashSignerSuite) TestZECReportedMaxGasFundsLongestMemo(c *C) {
	fixture := s.newZecExpiryFixture(c)
	defer fixture.rpcServer.Close()
	s.client.minRelayFeeSats.Store(0)
	s.client.bridge = &zecFeeBridge{ThorchainBridge: fixture.bridge, maxUTXOs: 10}
	s.client.cfg.BlockScanner.GasPriceResolution = 1
	queue := make(chan common.NetworkFee, 1)
	s.client.globalNetworkFeeQueue = queue
	c.Assert(s.client.sendNetworkFeeFromBlock(&btcjson.GetBlockVerboseTxResult{Height: 1201}), IsNil)
	c.Assert(queue, HasLen, 1)
	maxGas, _, err := gascontract.GasDetails(<-queue)
	c.Assert(err, IsNil)

	candidate, view, restore := s.zecInputSelectionCandidates(c, fixture)
	defer restore()
	tx := fixture.tx
	tx.Memo = "OUT:" + strings.Repeat("A", 64) + "|"
	tx.Memo += strings.Repeat("x", constants.MaxMemoSize-len(tx.Memo))
	tx.MaxGas = common.Gas{maxGas}
	payment := tx.Coins.GetCoin(common.ZECAsset).Amount.Uint64()
	// the vault holds exactly the payment and the MaxGas THORNode reserved for it
	view.Store([]zecInputSelectionCandidate{
		candidate(strings.Repeat("aa", 32), fixture.bridge.observedHeight-100, 0, payment+maxGas.Amount.Uint64()),
	})
	_, checkpointBytes, _, err := s.client.SignTx(tx, 1237)
	c.Assert(err, ErrorMatches, "(?s).*injected signing failure.*")
	unsigned, fee := zecCheckpointFee(c, checkpointBytes)
	// customer, change and OP_RETURN outputs, then 9 continuation outputs
	c.Assert(unsigned.TxOut, HasLen, 12)
	c.Check(fee, Equals, int64(14_000))
	c.Check(fee, Equals, zip317ConventionalFee(c, unsigned))
	c.Check(unsigned.TxOut[0].Value, Equals, int64(payment))
	// 9 inputs and the longest memo: 14,000 fee + 9 × 2,730 continuation value + 1
	// resolution = 38,571 reported, and THORNode's 1.5x
	c.Check(maxGas.Amount.Uint64(), Equals, uint64(57_856))
	c.Check(unsigned.TxOut[1].Value, Equals, int64(57_856-14_000-9*2_730))
}

// zebraRegtest is an official zebrad running a private regtest chain.
type zebraRegtest struct {
	endpoint string
	call     func(method string, params []any, result any) error
	stop     func()
}

// startZebraRegtest starts daemon, an official zebrad binary, on regtest with
// NU5 to NU6.1 active from height 1 and coinbase paid to miner, as TestV5Zebra
// does in the zcash package.
func startZebraRegtest(c *C, daemon, miner string) zebraRegtest {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	c.Assert(err, IsNil)
	endpoint := listener.Addr().String()
	c.Assert(listener.Close(), IsNil)
	dir := c.MkDir()
	config := fmt.Sprintf(`[network]
network = "Regtest"
listen_addr = "127.0.0.1:0"
initial_testnet_peers = []
initial_mainnet_peers = []
[network.testnet_parameters]
disable_pow = true
[network.testnet_parameters.activation_heights]
NU5 = 1
NU6 = 1
"NU6.1" = 1
[state]
cache_dir = %q
[rpc]
listen_addr = %q
enable_cookie_auth = false
[mining]
miner_address = %q
`, filepath.Join(dir, "data"), endpoint, miner)
	path := filepath.Join(dir, "zebrad.toml")
	c.Assert(os.WriteFile(path, []byte(config), 0o600), IsNil)
	log, err := os.Create(filepath.Join(dir, "zebrad.log"))
	c.Assert(err, IsNil)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, daemon, "--config", path, "start")
	cmd.Stdout, cmd.Stderr = log, log
	if err = cmd.Start(); err != nil {
		cancel()
		c.Fatal(err)
	}
	stop := func() {
		cancel()
		_ = cmd.Wait()
		_ = log.Close()
		if c.Failed() {
			data, _ := os.ReadFile(log.Name())
			c.Log(string(data))
		}
	}
	client := &http.Client{Timeout: 30 * time.Second}
	call := func(method string, params []any, result any) error {
		body, rpcErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if rpcErr != nil {
			return rpcErr
		}
		request, rpcErr := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+endpoint, bytes.NewReader(body))
		if rpcErr != nil {
			return rpcErr
		}
		request.Header.Set("Content-Type", "application/json")
		response, rpcErr := client.Do(request)
		if rpcErr != nil {
			return rpcErr
		}
		defer response.Body.Close()
		var reply struct {
			Result json.RawMessage
			Error  json.RawMessage
		}
		if rpcErr = json.NewDecoder(response.Body).Decode(&reply); rpcErr != nil {
			return rpcErr
		}
		if len(reply.Error) > 0 && string(reply.Error) != "null" {
			return fmt.Errorf("%s: %s", method, reply.Error)
		}
		if result != nil {
			return json.Unmarshal(reply.Result, result)
		}
		return nil
	}
	for deadline := time.Now().Add(60 * time.Second); call("getblockcount", []any{}, nil) != nil; {
		if time.Now().After(deadline) {
			stop()
			c.Fatal("zebrad startup timeout")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return zebraRegtest{endpoint: endpoint, call: call, stop: stop}
}

// TestZECSignerFeeZebra signs ZEC outbounds through SignTx, from inputs selected
// on an official zebrad, and checks that zebrad accepts and mines each one at
// exactly the ZIP-317 conventional fee. A change to Zebra's fee rules fails here
// when CI's Zebra image moves. make test-utxo-daemons runs it with ZEC_DAEMON set;
// other runs skip it.
func (s *ZcashSignerSuite) TestZECSignerFeeZebra(c *C) {
	daemon := os.Getenv("ZEC_DAEMON")
	if daemon == "" {
		c.Skip("set ZEC_DAEMON to an official zebrad binary")
	}
	fixture := s.newZecExpiryFixture(c)
	fixture.rpcServer.Close() // the client talks to zebrad instead
	fixture.signer.fail = false
	s.client.minRelayFeeSats.Store(0)
	vault, err := fixture.tx.VaultPubKey.GetAddress(common.ZECChain)
	c.Assert(err, IsNil)
	zebra := startZebraRegtest(c, daemon, vault.String())
	defer zebra.stop()
	s.client.rpc, err = utxorpcc.NewClient(zebra.endpoint, s.cfg.UserName, s.cfg.Password, 0, 30*time.Second, common.ZECChain, s.client.log)
	c.Assert(err, IsNil)
	// 130 blocks leave 30 mature coinbase outputs to the vault, spent oldest first.
	c.Assert(zebra.call("generate", []any{130}, nil), IsNil)
	type vaultOutput struct {
		TxID     string `json:"txid"`
		Index    uint32 `json:"outputIndex"`
		Satoshis uint64 `json:"satoshis"`
	}
	vaultOutputs := func() map[string]uint64 {
		var outputs []vaultOutput
		c.Assert(zebra.call("getaddressutxos", []any{map[string]any{"addresses": []string{vault.String()}}}, &outputs), IsNil)
		values := make(map[string]uint64, len(outputs))
		for _, output := range outputs {
			values[formatUtxoKey(strings.ToLower(output.TxID), output.Index)] = output.Satoshis
		}
		return values
	}
	var coinbase []vaultOutput
	c.Assert(zebra.call("getaddressutxos", []any{map[string]any{"addresses": []string{vault.String()}}}, &coinbase), IsNil)
	c.Assert(len(coinbase) > 0, Equals, true)

	ref := "OUT:" + strings.Repeat("A", 64)
	for i, tc := range []struct {
		length     int
		amount     uint64
		withMaxGas bool
		inputs     int
		fee        int64
	}{
		{length: len(ref), amount: 100_000_000, withMaxGas: true, inputs: 1, fee: 5_000},
		{length: 81, amount: 100_000_000, withMaxGas: false, inputs: 1, fee: 6_000},
		{length: zecExtendedMemoLength, amount: 100_000_000, withMaxGas: true, inputs: 1, fee: 13_000},
		{length: constants.MaxMemoSize, amount: 100_000_000, withMaxGas: false, inputs: 1, fee: 14_000},
		// more than one coinbase output: the selection prices the second input
		{length: constants.MaxMemoSize, amount: coinbase[0].Satoshis + 100_000_000, withMaxGas: false, inputs: 2, fee: 14_000},
	} {
		comment := Commentf("memo %d B, MaxGas %v, %d inputs", tc.length, tc.withMaxGas, tc.inputs)
		var tip int64
		c.Assert(zebra.call("getblockcount", []any{}, &tip), IsNil)
		fixture.bridge.observedHeight = tip
		tx := fixture.tx
		tx.InHash = common.TxID(fmt.Sprintf("%064X", i+1))
		tx.Memo = ref
		if tc.length > len(ref) {
			tx.Memo += "|" + strings.Repeat("x", tc.length-len(ref)-1)
		}
		tx.Coins = common.NewCoins(common.NewCoin(common.ZECAsset, cosmos.NewUint(tc.amount)))
		if !tc.withMaxGas {
			tx.MaxGas = nil
		}
		values := vaultOutputs()
		raw, _, _, err := s.client.SignTx(tx, 1237)
		c.Assert(err, IsNil, comment)
		signed, err := zcash.ParseTx(raw)
		c.Assert(err, IsNil, comment)
		c.Assert(signed.TxIn, HasLen, tc.inputs, comment)
		var inputs, outputs int64
		for _, input := range signed.TxIn {
			value, ok := values[formatUtxoKey(input.PreviousOutPoint.Hash.String(), input.PreviousOutPoint.Index)]
			c.Assert(ok, Equals, true, comment)
			inputs += int64(value)
		}
		for _, output := range signed.TxOut {
			outputs += output.Value
		}
		c.Check(inputs-outputs, Equals, tc.fee, comment)
		c.Check(inputs-outputs, Equals, zip317ConventionalFee(c, signed.MsgTx), comment)

		var txid string
		c.Assert(zebra.call("sendrawtransaction", []any{hex.EncodeToString(raw)}, &txid), IsNil, comment)
		c.Assert(zebra.call("generate", []any{1}, nil), IsNil, comment)
		var mined struct {
			Confirmations int64 `json:"confirmations"`
		}
		c.Assert(zebra.call("getrawtransaction", []any{txid, 1}, &mined), IsNil, comment)
		c.Assert(mined.Confirmations >= 1, Equals, true, comment)
	}
}

func (s *ZcashSignerSuite) TestZECNilMaxGasPolicyVetoDoesNotChangeSigningPlan(c *C) {
	fixture := s.newZecExpiryFixture(c)
	defer fixture.rpcServer.Close()
	makeCandidate, view, restore := s.zecInputSelectionCandidates(c, fixture)
	defer restore()
	const fee = uint64(3000) // Two payment/change actions plus one memo action.
	tx := fixture.tx
	tx.MaxGas = nil
	tx.Memo = "MIGRATE:1237"
	reference := fixture.bridge.observedHeight
	fixture.localHeight.Store(reference + 5)
	first := makeCandidate(strings.Repeat("aa", 32), reference+2, 0, 100000000+fee)
	alternate := makeCandidate(strings.Repeat("bb", 32), reference+3, 0, 200000000)
	view.Store([]zecInputSelectionCandidate{alternate, first})

	// Confirmed change above the saved reference funds the payment and fee.
	// Keep the signing failure so repeated fresh attempts can be compared.
	s.client.minRelayFeeSats.Store(0)
	s.client.cfg.UTXO.MaxSatsPerVByte = 1000
	_, baseline, _, err := s.client.SignTx(tx, 1237)
	c.Assert(err, ErrorMatches, "(?s).*injected signing failure.*")
	c.Assert(fixture.signer.digests, HasLen, 1)
	var checkpoint utxo.SignCheckpoint
	c.Assert(json.Unmarshal(baseline, &checkpoint), IsNil)
	unsigned := &wire.MsgTx{}
	c.Assert(unsigned.Deserialize(bytes.NewReader(checkpoint.UnsignedTx)), IsNil)
	c.Assert(unsigned.TxIn, HasLen, 1)
	c.Assert(unsigned.TxIn[0].PreviousOutPoint.Hash.String(), Equals, first.TxID)
	c.Assert(checkpoint.IndividualAmounts, DeepEquals, map[string]int64{formatUtxoKey(first.TxID, 0): int64(first.Satoshis)})
	var paid int64
	for _, output := range unsigned.TxOut {
		paid += output.Value
	}
	c.Assert(int64(first.Satoshis)-paid, Equals, int64(fee))

	for _, policy := range []struct {
		name  string
		relay uint64
		cap   int64
		error string
	}{
		{"relay", fee + 1, 1000, ".*below local relay minimum.*"},
		{"cap", 0, 1, ".*exceeds configured cap.*"},
	} {
		s.client.minRelayFeeSats.Store(policy.relay)
		s.client.cfg.UTXO.MaxSatsPerVByte = policy.cap
		digestCount := len(fixture.signer.digests)
		raw, rejectedCheckpoint, observation, signErr := s.client.SignTx(tx, 1237)
		c.Assert(signErr, ErrorMatches, policy.error, Commentf("%s policy", policy.name))
		c.Assert(raw, IsNil)
		c.Assert(rejectedCheckpoint, IsNil)
		c.Assert(observation, IsNil)
		c.Assert(fixture.signer.digests, HasLen, digestCount)
		for _, candidate := range []zecInputSelectionCandidate{first, alternate} {
			spent, spendErr := s.client.temporalStorage.HasSpentUtxo(formatUtxoKey(candidate.TxID, candidate.Index))
			c.Assert(spendErr, IsNil)
			c.Assert(spent, Equals, false)
		}

		// Once local policy allows the same conventional fee, the attempt must
		// use identical bytes and digest without selecting the larger alternate.
		s.client.minRelayFeeSats.Store(fee)
		s.client.cfg.UTXO.MaxSatsPerVByte = 1000
		s.client.lastFeeRate.Store(999999)
		_, resumedCheckpoint, _, signErr := s.client.SignTx(tx, 1237)
		c.Assert(signErr, ErrorMatches, "(?s).*injected signing failure.*")
		c.Assert(resumedCheckpoint, DeepEquals, baseline)
		c.Assert(fixture.signer.digests, HasLen, digestCount+1)
		c.Assert(fixture.signer.digests[digestCount], DeepEquals, fixture.signer.digests[0])
	}
}
