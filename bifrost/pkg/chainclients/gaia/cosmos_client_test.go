package gaia

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"

	sdkmath "cosmossdk.io/math"
	cmtcoretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/cosmos/cosmos-sdk/types"
	errortypes "github.com/cosmos/cosmos-sdk/types/errors"
	grpctypes "github.com/cosmos/cosmos-sdk/types/grpc"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signingtypes "github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/cosmos-sdk/x/auth/tx"
	atypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	btypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"gitlab.com/thorchain/thornode/v3/bifrost/metrics"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	ttypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
	. "gopkg.in/check.v1"
)

func TestPackage(t *testing.T) { TestingT(t) }

// fakeCometRPC is an injectable cometMempoolClient for verifyFn mempool tests.
type fakeCometRPC struct {
	res *cmtcoretypes.ResultUnconfirmedTxs
	err error
}

func (f fakeCometRPC) UnconfirmedTxs(context.Context, *int) (*cmtcoretypes.ResultUnconfirmedTxs, error) {
	return f.res, f.err
}

// TestGaiaMempoolLookup covers the CometBFT mempool fallback used by the signer-
// cache verifyFn once GetTx reports the tx as not committed: present → respect
// cache, definitively absent → clear + re-sign, and any uncertainty (RPC error,
// nil client, or a mempool larger than we could fetch) → fail-closed.
func TestGaiaMempoolLookup(t *testing.T) {
	pending := cmttypes.Tx([]byte("pending-broadcast-bytes"))
	sig := fmt.Sprintf("%X", pending.Hash())
	ctx := context.Background()

	cases := []struct {
		name string
		rpc  cometMempoolClient
		want signercache.LookupResult
	}{
		{"nil client", nil, signercache.LookupAmbiguous},
		{"rpc error", fakeCometRPC{err: errors.New("boom")}, signercache.LookupAmbiguous},
		{"present in mempool", fakeCometRPC{res: &cmtcoretypes.ResultUnconfirmedTxs{Txs: []cmttypes.Tx{pending}, Total: 1}}, signercache.LookupFound},
		{"absent, full mempool scanned", fakeCometRPC{res: &cmtcoretypes.ResultUnconfirmedTxs{Txs: []cmttypes.Tx{}, Total: 0}}, signercache.LookupNotFound},
		{"mempool larger than fetched", fakeCometRPC{res: &cmtcoretypes.ResultUnconfirmedTxs{Txs: []cmttypes.Tx{[]byte("other")}, Total: 99}}, signercache.LookupAmbiguous},
	}
	for _, tc := range cases {
		cc := CosmosClient{cometRPC: tc.rpc}
		if got := cc.mempoolLookup(ctx, sig); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestGaiaVerifyBroadcast covers the signer-cache verifyFn routing: a committed tx
// (GetTx ok) is present; a not-committed tx falls back to the mempool; any other
// gRPC error is ambiguous (fail-closed).
func TestGaiaVerifyBroadcast(t *testing.T) {
	pending := cmttypes.Tx([]byte("pending-broadcast-bytes"))
	sig := fmt.Sprintf("%X", pending.Hash())
	notCommitted := status.Error(codes.NotFound, "tx not found")
	inMempool := fakeCometRPC{res: &cmtcoretypes.ResultUnconfirmedTxs{Txs: []cmttypes.Tx{pending}, Total: 1}}
	emptyMempool := fakeCometRPC{res: &cmtcoretypes.ResultUnconfirmedTxs{Txs: []cmttypes.Tx{}, Total: 0}}

	cases := []struct {
		name     string
		getTxErr error
		rpc      cometMempoolClient
		want     signercache.LookupResult
	}{
		{"committed", nil, emptyMempool, signercache.LookupFound},
		{"not committed, in mempool", notCommitted, inMempool, signercache.LookupFound},
		{"not committed, absent", notCommitted, emptyMempool, signercache.LookupNotFound},
		{"grpc error", errors.New("boom"), emptyMempool, signercache.LookupAmbiguous},
	}
	for _, tc := range cases {
		cc := CosmosClient{txClient: mockTxServiceClient{getTxErr: tc.getTxErr}, cometRPC: tc.rpc}
		if got := cc.verifyBroadcast(sig); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

type mockTxServiceClient struct {
	resp     *txtypes.BroadcastTxResponse
	err      error
	getTxErr error
}

func (m mockTxServiceClient) Simulate(context.Context, *txtypes.SimulateRequest, ...grpc.CallOption) (*txtypes.SimulateResponse, error) {
	return nil, nil
}

func (m mockTxServiceClient) GetTx(context.Context, *txtypes.GetTxRequest, ...grpc.CallOption) (*txtypes.GetTxResponse, error) {
	return nil, m.getTxErr
}

func (m mockTxServiceClient) BroadcastTx(context.Context, *txtypes.BroadcastTxRequest, ...grpc.CallOption) (*txtypes.BroadcastTxResponse, error) {
	return m.resp, m.err
}

func (m mockTxServiceClient) GetTxsEvent(context.Context, *txtypes.GetTxsEventRequest, ...grpc.CallOption) (*txtypes.GetTxsEventResponse, error) {
	return nil, nil
}

func (m mockTxServiceClient) GetBlockWithTxs(context.Context, *txtypes.GetBlockWithTxsRequest, ...grpc.CallOption) (*txtypes.GetBlockWithTxsResponse, error) {
	return nil, nil
}

func (m mockTxServiceClient) TxDecode(context.Context, *txtypes.TxDecodeRequest, ...grpc.CallOption) (*txtypes.TxDecodeResponse, error) {
	return nil, nil
}

func (m mockTxServiceClient) TxEncode(context.Context, *txtypes.TxEncodeRequest, ...grpc.CallOption) (*txtypes.TxEncodeResponse, error) {
	return nil, nil
}

func (m mockTxServiceClient) TxEncodeAmino(context.Context, *txtypes.TxEncodeAminoRequest, ...grpc.CallOption) (*txtypes.TxEncodeAminoResponse, error) {
	return nil, nil
}

func (m mockTxServiceClient) TxDecodeAmino(context.Context, *txtypes.TxDecodeAminoRequest, ...grpc.CallOption) (*txtypes.TxDecodeAminoResponse, error) {
	return nil, nil
}

func TestBroadcastTxAllowsWrongSequence(t *testing.T) {
	t.Parallel()

	client := CosmosClient{
		txClient: mockTxServiceClient{
			resp: &txtypes.BroadcastTxResponse{
				TxResponse: &types.TxResponse{
					Code:   errortypes.ErrWrongSequence.ABCICode(),
					TxHash: "WRONGSEQ",
				},
			},
		},
		accts: NewCosmosMetaDataStore(),
	}

	txid, err := client.BroadcastTx(stypes.TxOutItem{}, []byte("signed"))
	if err != nil {
		t.Fatalf("expected wrong-sequence broadcast to be tolerated, got %v", err)
	}
	if txid != "WRONGSEQ" {
		t.Fatalf("expected returned txid to be preserved, got %q", txid)
	}
}

func TestBroadcastTxAllowsTxInMempoolCache(t *testing.T) {
	t.Parallel()

	client := CosmosClient{
		txClient: mockTxServiceClient{
			resp: &txtypes.BroadcastTxResponse{
				TxResponse: &types.TxResponse{
					Code:   errortypes.ErrTxInMempoolCache.ABCICode(),
					TxHash: "INMEMPOOL",
				},
			},
		},
		accts: NewCosmosMetaDataStore(),
	}

	txid, err := client.BroadcastTx(stypes.TxOutItem{}, []byte("signed"))
	if err != nil {
		t.Fatalf("expected mempool-cache broadcast to be tolerated, got %v", err)
	}
	if txid != "INMEMPOOL" {
		t.Fatalf("expected returned txid to be preserved, got %q", txid)
	}
}

type CosmosTestSuite struct {
	thordir  string
	thorKeys *thorclient.Keys
	bridge   thorclient.ThorchainBridge
	m        *metrics.Metrics
}

var _ = Suite(&CosmosTestSuite{})

var m *metrics.Metrics

func GetMetricForTest(c *C) *metrics.Metrics {
	if m == nil {
		var err error
		m, err = metrics.NewMetrics(config.BifrostMetricsConfiguration{
			Enabled:      false,
			ListenPort:   9000,
			ReadTimeout:  time.Second,
			WriteTimeout: time.Second,
			Chains:       common.Chains{common.GAIAChain},
		})
		c.Assert(m, NotNil)
		c.Assert(err, IsNil)
	}
	return m
}

func (s *CosmosTestSuite) SetUpSuite(c *C) {
	cosmosSDKConfg := cosmos.GetConfig()
	cosmosSDKConfg.SetBech32PrefixForAccount("sthor", "sthorpub")

	s.m = GetMetricForTest(c)
	c.Assert(s.m, NotNil)
	ns := strconv.Itoa(time.Now().Nanosecond())
	c.Assert(os.Setenv("NET", "stagenet"), IsNil)

	s.thordir = filepath.Join(os.TempDir(), ns, ".thorcli")
	cfg := config.BifrostClientConfiguration{
		ChainID:         "thorchain",
		ChainHost:       "localhost",
		SignerName:      "bob",
		SignerPasswd:    "password",
		ChainHomeFolder: s.thordir,
	}

	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	kb := cKeys.NewInMemory(cdc)
	_, _, err := kb.NewMnemonic(cfg.SignerName, cKeys.English, cmd.THORChainHDPath, cfg.SignerPasswd, hd.Secp256k1)
	c.Assert(err, IsNil)
	s.thorKeys = thorclient.NewKeysWithKeybase(kb, cfg.SignerName, cfg.SignerPasswd)
	c.Assert(err, IsNil)
	s.bridge, err = thorclient.NewThorchainBridge(cfg, s.m, s.thorKeys)
	c.Assert(err, IsNil)
}

func (s *CosmosTestSuite) TearDownSuite(c *C) {
	c.Assert(os.Unsetenv("NET"), IsNil)
	if err := os.RemoveAll(s.thordir); err != nil {
		c.Error(err)
	}
}

func testCosmosScannerWithLastFee(scanner *CosmosBlockScanner, fee sdkmath.Uint) *CosmosBlockScanner {
	scanner.setLastFee(fee)
	return scanner
}

// TestGetGasEstimateForSolvency verifies the observed Cosmos fee is converted
// from native gas units into THORChain 1e8 units without extra multipliers.
func (s *CosmosTestSuite) TestGetGasEstimateForSolvency(c *C) {
	client := &CosmosClient{
		cfg: config.BifrostChainConfiguration{
			ChainID: common.GAIAChain,
		},
		cosmosScanner: &CosmosBlockScanner{},
	}
	client.cosmosScanner.setLastFee(sdkmath.NewUint(25_000))

	got := client.GetGasEstimateForSolvency()
	c.Assert(got.Equal(cosmos.NewUint(2_500_000)), Equals, true)
}

type recordingBankServiceClient struct {
	MockBankServiceClient
	address string
}

func (c *recordingBankServiceClient) AllBalances(ctx context.Context, in *btypes.QueryAllBalancesRequest, opts ...grpc.CallOption) (*btypes.QueryAllBalancesResponse, error) {
	c.address = in.Address
	return c.MockBankServiceClient.AllBalances(ctx, in, opts...)
}

func (s *CosmosTestSuite) TestGetVaultAccountUsesSecp256k1VaultKey(c *C) {
	bankClient := &recordingBankServiceClient{MockBankServiceClient: NewMockBankServiceClient()}
	client := &CosmosClient{
		cfg:           config.BifrostChainConfiguration{ChainID: common.GAIAChain},
		bankClient:    bankClient,
		accountClient: NewMockAccountServiceClient(),
		cosmosScanner: &CosmosBlockScanner{cfg: config.BifrostBlockScannerConfiguration{
			ChainID: common.GAIAChain,
			WhitelistCosmosAssets: []config.WhitelistCosmosAsset{
				{Denom: "uatom", Decimals: 6, THORChainSymbol: "ATOM"},
			},
		}},
	}
	vaultPubKey := common.PubKey("sthorpub1addwnpepqf72ur2e8zk8r5augtrly40cuy94f7e663zh798tyms6pu2k8qdswf4es66")
	expectedAddress, err := vaultPubKey.GetAddress(common.GAIAChain)
	c.Assert(err, IsNil)

	_, err = client.GetVaultAccount(ttypes.Vault{PubKey: vaultPubKey}, big.NewInt(123))
	c.Assert(err, IsNil)
	c.Check(bankClient.address, Equals, expectedAddress.String())
}

// heightBankClient answers AllBalances with 5 ATOM and records the block
// height each read asked for.
type heightBankClient struct {
	btypes.QueryClient
	heights []string
}

func (b *heightBankClient) AllBalances(ctx context.Context, _ *btypes.QueryAllBalancesRequest, _ ...grpc.CallOption) (*btypes.QueryAllBalancesResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	b.heights = append(b.heights, md.Get(grpctypes.GRPCBlockHeightHeader)...)
	return &btypes.QueryAllBalancesResponse{Balances: types.NewCoins(types.NewInt64Coin("uatom", 5_000_000))}, nil
}

// failingAccountClient fails every auth Account read and counts them.
type failingAccountClient struct {
	atypes.QueryClient
	reads int
}

func (a *failingAccountClient) Account(context.Context, *atypes.QueryAccountRequest, ...grpc.CallOption) (*atypes.QueryAccountResponse, error) {
	a.reads++
	return nil, errors.New("account read not expected")
}

// Solvency compares coins only, so a vault account is read with the bank
// balance query alone, at the solvency height.
func (s *CosmosTestSuite) TestGetVaultAccountReadsBalancesWithoutAuthAccount(c *C) {
	bank := &heightBankClient{}
	account := &failingAccountClient{}
	client := &CosmosClient{
		cfg:           config.BifrostChainConfiguration{ChainID: common.GAIAChain},
		bankClient:    bank,
		accountClient: account,
		cosmosScanner: &CosmosBlockScanner{cfg: config.BifrostBlockScannerConfiguration{
			ChainID: common.GAIAChain,
			WhitelistCosmosAssets: []config.WhitelistCosmosAsset{
				{Denom: "uatom", Decimals: 6, THORChainSymbol: "ATOM"},
			},
		}},
	}

	acct, err := client.GetVaultAccount(ttypes.Vault{PubKey: ttypes.GetRandomPubKey()}, big.NewInt(123))

	c.Assert(err, IsNil)
	c.Check(account.reads, Equals, 0)
	c.Check(bank.heights, DeepEquals, []string{"123"})
	c.Check(acct.Coins.GetCoin(common.ATOMAsset).Amount.Equal(cosmos.NewUint(5*common.One)), Equals, true, Commentf("%s", acct.Coins))
}

func (s *CosmosTestSuite) TestGetAddress(c *C) {
	mockBankServiceClient := NewMockBankServiceClient()
	mockAccountServiceClient := NewMockAccountServiceClient()

	cfg := config.BifrostBlockScannerConfiguration{
		ChainID: common.GAIAChain,
		WhitelistCosmosAssets: []config.WhitelistCosmosAsset{
			{Denom: "uatom", Decimals: 6, THORChainSymbol: "ATOM"},
		},
	}

	cc := CosmosClient{
		cfg:           config.BifrostChainConfiguration{ChainID: common.GAIAChain},
		bankClient:    mockBankServiceClient,
		accountClient: mockAccountServiceClient,
		cosmosScanner: &CosmosBlockScanner{cfg: cfg},
	}

	addr := "cosmos10tjz4ave7znpctgd2rfu6v2r6zkeup2dlmqtuz"
	atom, _ := common.NewAsset("GAIA.ATOM")
	expectedCoins := common.NewCoins(
		common.NewCoin(atom, cosmos.NewUint(496694100)),
	)

	acc, err := cc.GetAccountByAddress(addr, big.NewInt(0))
	c.Assert(err, IsNil)
	c.Check(acc.AccountNumber, Equals, int64(3530305))
	c.Check(acc.Sequence, Equals, int64(3))
	c.Check(acc.Coins.EqualsEx(expectedCoins), Equals, true)

	pk := common.PubKey("sthorpub1addwnpepqf72ur2e8zk8r5augtrly40cuy94f7e663zh798tyms6pu2k8qdswf4es66")
	acc, err = cc.GetAccount(pk, big.NewInt(0))
	c.Assert(err, IsNil)
	c.Check(acc.AccountNumber, Equals, int64(3530305))
	c.Check(acc.Sequence, Equals, int64(3))
	c.Check(acc.Coins.EqualsEx(expectedCoins), Equals, true)

	resultAddr := cc.GetAddress(pk)

	c.Logf(resultAddr)
	c.Check(addr, Equals, resultAddr)
}

func (s *CosmosTestSuite) TestProcessOutboundTx(c *C) {
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
	}))

	// This test does not actually contact the gRPC endpoint,
	// but gRPC throws an error if a TCP connection cannot be establish.
	// This hack switches the schema for the mock HTTP server
	// to keep gRPC happy.
	fakeGRPCHost := strings.ReplaceAll(server.URL, "http://", "grpc://")

	client, err := NewCosmosClient(s.thorKeys, config.BifrostChainConfiguration{
		ChainID:        common.GAIAChain,
		RPCHost:        server.URL,
		CosmosGRPCHost: fakeGRPCHost,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			CosmosGRPCHost:   fakeGRPCHost,
			StartBlockHeight: 1, // avoids querying thorchain for block height
			WhitelistCosmosAssets: []config.WhitelistCosmosAsset{
				{Denom: "uatom", Decimals: 6, THORChainSymbol: "ATOM"},
			},
		},
	}, nil, s.bridge, s.m, nil)
	c.Assert(err, IsNil)

	vaultPubKey, err := common.NewPubKey("sthorpub1addwnpepqda0q2avvxnferqasee42lu5492jlc4zvf6u264famvg9dywgq2kz0zaecw")
	c.Assert(err, IsNil)
	outAsset, err := common.NewAsset("GAIA.ATOM")
	c.Assert(err, IsNil)
	toAddress, err := common.NewAddress("cosmos10tjz4ave7znpctgd2rfu6v2r6zkeup2dlmqtuz")
	c.Assert(err, IsNil)
	txOut := stypes.TxOutItem{
		Chain:       common.GAIAChain,
		ToAddress:   toAddress,
		VaultPubKey: vaultPubKey,
		Coins:       common.Coins{common.NewCoin(outAsset, cosmos.NewUint(24528352))},
		Memo:        "memo",
		MaxGas:      common.Gas{common.NewCoin(outAsset, cosmos.NewUint(235824))},
		GasRate:     750000,
		InHash:      "hash",
	}

	msg, err := client.processOutboundTx(txOut, 1)
	c.Assert(err, IsNil)

	expectedAmount := int64(245283)
	expectedDenom := "uatom"
	c.Check(msg.Amount[0].Amount.Int64(), Equals, expectedAmount)
	c.Check(msg.Amount[0].Denom, Equals, expectedDenom)
	c.Logf(msg.FromAddress)
	c.Check(msg.FromAddress, Equals, "cosmos126kpfewtlc7agqjrwdl2wfg0txkphsawus338n")
	c.Check(msg.ToAddress, Equals, toAddress.String())
}

func (s *CosmosTestSuite) TestSign(c *C) {
	priv, err := s.thorKeys.GetPrivateKey()
	c.Assert(err, IsNil)

	temp, err := cryptocodec.ToCmtPubKeyInterface(priv.PubKey())
	c.Assert(err, IsNil)

	pk, err := common.NewPubKeyFromCrypto(temp)
	c.Assert(err, IsNil)

	localKm := &keyManager{
		privKey: priv,
		addr:    types.AccAddress(priv.PubKey().Address()),
		pubkey:  pk,
	}

	interfaceRegistry := codectypes.NewInterfaceRegistry()
	interfaceRegistry.RegisterImplementations((*types.Msg)(nil), &btypes.MsgSend{})
	marshaler := codec.NewProtoCodec(interfaceRegistry)

	clientConfig := config.BifrostChainConfiguration{ChainID: common.GAIAChain}
	scannerConfig := config.BifrostBlockScannerConfiguration{ChainID: common.GAIAChain}
	txConfig := tx.NewTxConfig(marshaler, []signingtypes.SignMode{signingtypes.SignMode_SIGN_MODE_DIRECT})

	mockAccountServiceClient := NewMockAccountServiceClient()
	mockBankServiceClient := NewMockBankServiceClient()

	client := CosmosClient{
		cfg:             clientConfig,
		txConfig:        txConfig,
		cosmosScanner:   &CosmosBlockScanner{cfg: scannerConfig, rpc: &mockTendermintRPC{}},
		bankClient:      mockBankServiceClient,
		accountClient:   mockAccountServiceClient,
		chainID:         "columbus-5",
		localKeyManager: localKm,
		accts:           NewCosmosMetaDataStore(),
	}

	vaultPubKey, err := common.NewPubKey(pk.String())
	c.Assert(err, IsNil)
	outAsset, err := common.NewAsset("GAIA.ATOM")
	c.Assert(err, IsNil)
	toAddress, err := common.NewAddress("cosmos10tjz4ave7znpctgd2rfu6v2r6zkeup2dlmqtuz")
	c.Assert(err, IsNil)
	txOut := stypes.TxOutItem{
		Chain:       common.GAIAChain,
		ToAddress:   toAddress,
		VaultPubKey: vaultPubKey,
		Coins:       common.Coins{common.NewCoin(outAsset, cosmos.NewUint(24528352))},
		Memo:        "memo",
		MaxGas:      common.Gas{common.NewCoin(outAsset, cosmos.NewUint(235824))},
		GasRate:     750000,
		InHash:      "hash",
	}

	msg, err := client.processOutboundTx(txOut, 1)
	c.Assert(err, IsNil)

	meta := client.accts.Get(pk)
	c.Check(meta.AccountNumber, Equals, int64(0))
	c.Check(meta.SeqNumber, Equals, int64(0))

	gas := types.NewCoins(types.NewCoin("uatom", sdkmath.NewInt(100)))

	txb, err := buildUnsigned(
		txConfig,
		msg,
		vaultPubKey,
		"memo",
		gas,
		uint64(meta.AccountNumber),
		uint64(meta.SeqNumber),
	)
	c.Assert(err, IsNil)

	c.Check(txb.GetTx().GetFee().Equal(gas), Equals, true)
	c.Check(txb.GetTx().GetMemo(), Equals, "memo")
	pks, err := txb.GetTx().GetPubKeys()
	c.Assert(err, IsNil)

	c.Check(pks[0].Address().String(), Equals, priv.PubKey().Address().String())

	// Ensure the signature is present but tranasaction has not been signed yet
	sigs, err := txb.GetTx().GetSignaturesV2()
	c.Assert(err, IsNil)
	c.Check(sigs[0].PubKey.String(), Equals, priv.PubKey().String())
	sigData, ok := sigs[0].Data.(*signingtypes.SingleSignatureData)
	c.Check(ok, Equals, true)
	c.Check(sigData.SignMode, Equals, signingtypes.SignMode_SIGN_MODE_DIRECT)
	c.Check(len(sigData.Signature), Equals, 0)

	// Sign the message
	_, err = client.signMsg(
		txb,
		vaultPubKey,
		uint64(meta.AccountNumber),
		uint64(meta.SeqNumber),
		0,
	)
	c.Assert(err, IsNil)
}

func TestSignerCacheFailureIsRetryable(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	require.NoError(t, err)
	cache, err := signercache.NewSignerCacheManager(db)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	client := &CosmosClient{signerCacheManager: cache}
	tx := stypes.TxOutItem{Chain: common.GAIAChain}
	payload, checkpoint, observation, err := client.SignTx(tx, 100)
	require.ErrorIs(t, err, signercache.ErrSignerCacheUnavailable)
	require.Nil(t, payload)
	require.Nil(t, checkpoint)
	require.Nil(t, observation)
	obs := stypes.TxInItem{Tx: "payment", Memo: "OUT:" + strings.Repeat("a", 64)}
	require.ErrorIs(t, client.OnObservedTxInDurable(obs, 1), leveldb.ErrClosed)
}
