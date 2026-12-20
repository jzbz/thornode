package evm

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	ecommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	etypes "github.com/ethereum/go-ethereum/core/types"
	ecrypto "github.com/ethereum/go-ethereum/crypto"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/constants"
)

// RouterSimSuite runs the real EVMClient against an in-process chain (simChain) with
// the router and token bytecode mocknet deploys, so eth_estimateGas executes the
// router and reverts the way a node would. The JSON-RPC mocks in client_test.go
// return a constant estimate and never revert, which is how two Router V6 (!4094)
// outbound bugs passed unit tests: the native transferOut estimate packed the real
// amount against a placeholder msg.value ("TC:eth amount mismatch"), and SignTx
// estimated an ERC20 transferOut before broadcasting the vault's approval, so the
// estimate reverted and the approval was never sent.
type RouterSimSuite struct {
	chain    *simChain
	deployer *ecdsa.PrivateKey
	client   *EVMClient
	vaultPk  common.PubKey
	vault    ecommon.Address
	router   ecommon.Address
	token    ecommon.Address
}

var _ = Suite(&RouterSimSuite{})

const (
	// router-bytecode.txt is THORChain_RouterV6, deployed by evm-tool.py on every
	// mocknet EVM chain except POL (which needs the pre-Shanghai paris build).
	simRouterBytecode = "../../../../build/scripts/evm/router-bytecode.txt"
	simERC20Bytecode  = "../../../../build/scripts/evm/token-bytecode.txt"
	simGasRateGwei    = 10
	simMaxGas         = 1_000_000 // 0.01 BNB in 1e8 units: 1M gas at 10 gwei
)

var (
	simEther     = big.NewInt(1e18)
	simRecipient = ecommon.HexToAddress("0x1111111111111111111111111111111111111111")
)

// simBridge answers the THORChain queries SignTx and BroadcastTx make. Any other call
// reaches the nil embedded interface and panics, which flags new coupling.
type simBridge struct {
	thorclient.ThorchainBridge
	mimir map[string]int64
}

func (b *simBridge) GetMimir(key string) (int64, error) {
	if v, ok := b.mimir[key]; ok {
		return v, nil
	}
	return -1, nil
}

func (b *simBridge) GetBlockHeight() (int64, error) { return 1, nil }

// simPubKeys reports the deployed router as every vault's contract.
type simPubKeys struct {
	*pubkeymanager.MockPoolAddressValidator
	router common.Address
}

func (p simPubKeys) GetContract(common.Chain, common.PubKey) common.Address { return p.router }

func (s *RouterSimSuite) SetUpTest(c *C) { s.setUpChain(c, common.BSCChain, nil) }

// setUpChain starts a fresh simulated chain for chain, with extra genesis
// accounts (such as contract code at a whitelisted address), and a client for it.
func (s *RouterSimSuite) setUpChain(c *C, chain common.Chain, extra etypes.GenesisAlloc) {
	setupMocknetThorConfig()

	// The vault is the client's own key, so SignTx signs locally instead of via TSS.
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	kb := cKeys.NewInMemory(codec.NewProtoCodec(registry))
	mnemonic := "dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog dog fossil"
	_, err := kb.NewAccount("bob", mnemonic, "", cmd.THORChainHDPath, hd.Secp256k1)
	c.Assert(err, IsNil)
	thorKeys := thorclient.NewKeysWithKeybase(kb, "bob", "password")
	priv, err := thorKeys.GetPrivateKey()
	c.Assert(err, IsNil)
	cmtPub, err := cryptocodec.ToCmtPubKeyInterface(priv.PubKey())
	c.Assert(err, IsNil)
	s.vaultPk, err = common.NewPubKeyFromCrypto(cmtPub)
	c.Assert(err, IsNil)
	vaultAddr, err := s.vaultPk.GetAddress(chain)
	c.Assert(err, IsNil)
	s.vault = ecommon.HexToAddress(vaultAddr.String())

	s.deployer, err = ecrypto.GenerateKey()
	c.Assert(err, IsNil)
	hundred := new(big.Int).Mul(big.NewInt(100), simEther)
	alloc := etypes.GenesisAlloc{
		s.vault: {Balance: hundred},
		ecrypto.PubkeyToAddress(s.deployer.PublicKey): {Balance: hundred},
	}
	for addr, account := range extra {
		alloc[addr] = account
	}
	s.chain, err = newSimChain(alloc)
	c.Assert(err, IsNil)
	s.router = s.deploy(c, simRouterBytecode)
	s.token = s.deploy(c, simERC20Bytecode)

	bridge := &simBridge{mimir: map[string]int64{
		fmt.Sprintf(constants.MimirTemplateEVMAllowanceCheck, chain): 1,
	}}
	pubKeys := simPubKeys{
		MockPoolAddressValidator: pubkeymanager.NewMockPoolAddressValidator(),
		router:                   common.Address(s.router.Hex()),
	}
	s.client, err = NewEVMClient(thorKeys, config.BifrostChainConfiguration{
		ChainID: chain,
		RPCHost: s.chain.URL(),
		BlockScanner: config.BifrostBlockScannerConfiguration{
			ChainID:            chain,
			StartBlockHeight:   1,
			HTTPRequestTimeout: 10 * time.Second,
			MaxGasLimit:        100_000,
		},
	}, nil, bridge, GetMetricForTest(c), pubKeys, thorclient.NewPoolMgr(bridge))
	c.Assert(err, IsNil)
	s.client.signingReady.Store(true)
}

func (s *RouterSimSuite) TearDownTest(c *C) {
	if s.client != nil {
		s.client.ethClient.Close()
		s.client = nil
	}
	if s.chain != nil {
		s.chain.close()
		s.chain = nil
	}
}

// send signs, mines and requires success of a deployer transaction.
func (s *RouterSimSuite) send(c *C, to *ecommon.Address, data []byte) *etypes.Receipt {
	from := ecrypto.PubkeyToAddress(s.deployer.PublicKey)
	input := hexutil.Bytes(data)
	gas, err := s.chain.estimateGas(simCallArgs{From: &from, To: to, Input: &input})
	c.Assert(err, IsNil)
	tx, err := etypes.SignNewTx(s.deployer, s.chain.signer, &etypes.LegacyTx{
		Nonce:    s.chain.pendingNonce(from),
		To:       to,
		Gas:      gas,
		GasPrice: big.NewInt(simGasRateGwei * 1e9),
		Data:     data,
	})
	c.Assert(err, IsNil)
	c.Assert(s.chain.sendTx(tx), IsNil)
	c.Assert(s.chain.commit(), IsNil)
	return s.mined(c, tx.Hash())
}

func (s *RouterSimSuite) mined(c *C, hash ecommon.Hash) *etypes.Receipt {
	receipt := s.chain.receipt(hash)
	c.Assert(receipt, NotNil)
	c.Assert(receipt.Status, Equals, etypes.ReceiptStatusSuccessful)
	return receipt
}

func (s *RouterSimSuite) deploy(c *C, bytecodeFile string) ecommon.Address {
	bytecode, err := os.ReadFile(bytecodeFile)
	c.Assert(err, IsNil)
	return s.send(c, nil, ecommon.FromHex(strings.TrimSpace(string(bytecode)))).ContractAddress
}

// erc20 calls a uint256 view of the test token.
func (s *RouterSimSuite) erc20(c *C, method string, args ...interface{}) *big.Int {
	erc20ABI := s.client.evmScanner.erc20ABI
	data, err := erc20ABI.Pack(method, args...)
	c.Assert(err, IsNil)
	input := hexutil.Bytes(data)
	out, err := s.chain.call(simCallArgs{To: &s.token, Input: &input})
	c.Assert(err, IsNil)
	values, err := erc20ABI.Unpack(method, out)
	c.Assert(err, IsNil)
	value, ok := values[0].(*big.Int)
	c.Assert(ok, Equals, true)
	return value
}

func (s *RouterSimSuite) outbound(asset common.Asset, amount uint64) stypes.TxOutItem {
	inHash := strings.Repeat("AB", 32)
	return stypes.TxOutItem{
		Chain:       common.BSCChain,
		ToAddress:   common.Address(simRecipient.Hex()),
		VaultPubKey: s.vaultPk,
		Coins:       common.Coins{common.NewCoin(asset, cosmos.NewUint(amount))},
		Memo:        "OUT:" + inHash,
		MaxGas:      common.Gas{common.NewCoin(common.BNBBEP20Asset, cosmos.NewUint(simMaxGas))},
		GasRate:     simGasRateGwei,
		InHash:      common.TxID(inHash),
	}
}

func (s *RouterSimSuite) broadcastAndMine(c *C, item stypes.TxOutItem, raw []byte) {
	txid, err := s.client.BroadcastTx(item, raw)
	c.Assert(err, IsNil)
	c.Assert(s.chain.commit(), IsNil)
	s.mined(c, ecommon.HexToHash(txid))
}

func (s *RouterSimSuite) TestNativeTransferOut(c *C) {
	item := s.outbound(common.BNBBEP20Asset, 2*common.One)
	// THORNode schedules every outbound with a zero aggregator limit
	zero := cosmos.ZeroUint()
	item.AggregatorTargetLimit = &zero

	// V6 transferOut reverts unless msg.value == amount, so the gas estimate, which
	// sends a placeholder value, must also encode that placeholder as the amount.
	raw, _, obs, err := s.client.SignTx(item, 1)
	c.Assert(err, IsNil)
	c.Assert(raw, NotNil, Commentf("SignTx skipped the outbound; the transferOut gas estimate reverted"))
	c.Assert(obs, NotNil)
	c.Check(obs.Aggregator, Equals, "")
	c.Check(obs.AggregatorTarget, Equals, "")
	c.Check(obs.AggregatorTargetLimit, IsNil)

	s.broadcastAndMine(c, item, raw)
	c.Check(s.chain.balance(simRecipient).String(), Equals, new(big.Int).Mul(big.NewInt(2), simEther).String())
	c.Check(s.chain.balance(s.router).Sign(), Equals, 0)
}

func (s *RouterSimSuite) TestERC20TransferOutApprovesRouterFirst(c *C) {
	funded := new(big.Int).Mul(big.NewInt(1000), simEther)
	data, err := s.client.evmScanner.erc20ABI.Pack("transfer", s.vault, funded)
	c.Assert(err, IsNil)
	s.send(c, &s.token, data)
	c.Assert(s.client.evmScanner.tokenManager.SaveTokenMeta("TKN", s.token.Hex(), 18), IsNil)
	c.Assert(s.erc20(c, "allowance", s.vault, s.router).Sign(), Equals, 0)

	asset, err := common.NewAsset("BSC.TKN-" + s.token.Hex())
	c.Assert(err, IsNil)
	item := s.outbound(asset, 10*common.One)
	amount := new(big.Int).Mul(big.NewInt(10), simEther)

	// Retain each returned checkpoint as the signer does between attempts. The
	// preparation and signed bytes must both be saved before approval submission.
	checkpointPending := func(height int64) {
		raw, checkpoint, observation, signErr := s.client.SignTx(item, height)
		c.Assert(errors.Is(signErr, errApprovalPending), Equals, true)
		c.Assert(raw, IsNil)
		c.Assert(observation, IsNil)
		c.Assert(checkpoint, NotNil)
		item.Checkpoint = checkpoint
	}
	checkpointPending(1) // Prepare the unsigned approval.
	c.Assert(s.chain.pendingNonce(s.vault), Equals, uint64(0))
	prepared := append([]byte(nil), item.Checkpoint...)
	checkpointPending(1) // Save its signed bytes, without broadcasting yet.
	c.Assert(s.chain.pendingNonce(s.vault), Equals, uint64(0))
	c.Assert(item.Checkpoint, Not(DeepEquals), prepared)
	signedApproval := append([]byte(nil), item.Checkpoint...)
	checkpointPending(1) // Submit only after the signed checkpoint is retained.
	c.Assert(item.Checkpoint, DeepEquals, signedApproval)
	c.Assert(s.chain.pendingNonce(s.vault), Equals, uint64(1), Commentf("SignTx did not broadcast the approval"))

	// V6 cannot transferFrom until the approval is mined. A pending retry must
	// retain the same checkpoint and must not submit a second transaction.
	checkpointPending(1)
	c.Assert(item.Checkpoint, DeepEquals, signedApproval)
	c.Assert(s.chain.pendingNonce(s.vault), Equals, uint64(1))
	c.Assert(s.erc20(c, "allowance", s.vault, s.router).Sign(), Equals, 0)
	c.Assert(s.chain.commit(), IsNil)
	c.Assert(s.erc20(c, "allowance", s.vault, s.router).Cmp(amount) >= 0, Equals, true)

	// Save the mined approval's transfer checkpoint before exposing a transfer
	// signature, then execute that transfer at the following nonce.
	checkpointPending(2)
	assertUnsignedNonce(c, item.Checkpoint, 1)
	raw, _, obs, err := s.client.SignTx(item, 2)
	c.Assert(err, IsNil)
	c.Assert(raw, NotNil, Commentf("SignTx skipped the outbound after the approval was mined"))
	c.Assert(obs, NotNil)
	signed := &etypes.Transaction{}
	c.Assert(signed.UnmarshalJSON(raw), IsNil)
	c.Check(signed.Nonce(), Equals, uint64(1))

	s.broadcastAndMine(c, item, raw)
	c.Check(s.erc20(c, "balanceOf", simRecipient).String(), Equals, amount.String())
	c.Check(s.erc20(c, "balanceOf", s.vault).String(), Equals, new(big.Int).Sub(funded, amount).String())
}

// simAggregatorAddress is an AVAX aggregator listed in both the default and the
// mocknet aggregators.DexAggregators, so SignTx accepts it, and applies its 400k
// gas floor, whether or not the tests run with -tags mocknet. The lookup matches
// the listed text exactly, as THORNode schedules it.
const simAggregatorAddress = "0x7a68c37D8AFA3078f3Ad51D98eA23Fe57a8Ae21a"

var simAggregator = ecommon.HexToAddress(simAggregatorAddress)

const (
	// aggSwaps keeps msg.value and stops, standing in for a successful swap.
	aggSwaps = "0x00"
	// aggReverts reverts at once, so the router pays the recipient instead.
	aggReverts = "0x60006000fd"
	// aggBurnsWhenArmed stops while unarmed, so SignTx's estimate passes. A
	// zero-value call arms it; afterwards a call with value loops until its gas
	// runs out, as a swap that outgrew its estimate would.
	aggBurnsWhenArmed = "0x34600a576001600055005b600054601257005b601256"
)

// The router echoes the signed transferOutAndCall arguments in every successful
// receipt, so the swap and its fallback give the scanner the same aggregator
// metadata, and the sign-time observation must carry it too or THORNode cannot
// match it. Only a top-level revert, which needs the receipt, makes the payment
// fail.
func (s *RouterSimSuite) TestAggregatorOutboundOutcomes(c *C) {
	amount := new(big.Int).Mul(big.NewInt(2), simEther)
	for _, tc := range []struct {
		name          string
		code          string
		maxGas        uint64 // THORNode MaxGas in 1e8 units; the gas limit is 10x MaxGas / rate
		limit         uint64
		arm           bool
		wantStatus    uint64
		wantRecipient bool
	}{
		{name: "swap", code: aggSwaps, maxGas: simMaxGas, limit: 1, wantStatus: etypes.ReceiptStatusSuccessful},
		{name: "swap without limit", code: aggSwaps, maxGas: simMaxGas, wantStatus: etypes.ReceiptStatusSuccessful},
		{name: "fallback", code: aggReverts, maxGas: simMaxGas, limit: 1, wantStatus: etypes.ReceiptStatusSuccessful, wantRecipient: true},
		{name: "fallback after gas burn", code: aggBurnsWhenArmed, maxGas: simMaxGas, limit: 1, arm: true, wantStatus: etypes.ReceiptStatusSuccessful, wantRecipient: true},
		{name: "revert after gas burn", code: aggBurnsWhenArmed, maxGas: 40_000, limit: 1, arm: true, wantStatus: etypes.ReceiptStatusFailed},
	} {
		comment := Commentf(tc.name)
		s.TearDownTest(c)
		s.setUpChain(c, common.AVAXChain, etypes.GenesisAlloc{simAggregator: {Code: ecommon.FromHex(tc.code)}})
		limit := cosmos.NewUint(tc.limit)
		inHash := strings.Repeat("CD", 32)
		item := stypes.TxOutItem{
			Chain:                 common.AVAXChain,
			ToAddress:             common.Address(simRecipient.Hex()),
			VaultPubKey:           s.vaultPk,
			Coins:                 common.Coins{common.NewCoin(common.AVAXAsset, cosmos.NewUint(2*common.One))},
			Memo:                  "OUT:" + inHash,
			MaxGas:                common.Gas{common.NewCoin(common.AVAXAsset, cosmos.NewUint(tc.maxGas))},
			GasRate:               simGasRateGwei,
			InHash:                common.TxID(inHash),
			Aggregator:            simAggregatorAddress,
			AggregatorTargetAsset: s.token.Hex(),
			AggregatorTargetLimit: &limit,
		}

		raw, _, obs, err := s.client.SignTx(item, 1)
		c.Assert(err, IsNil, comment)
		c.Assert(raw, NotNil, comment)
		c.Assert(obs, NotNil, comment)
		c.Check(obs.Aggregator, Equals, item.Aggregator, comment)
		c.Check(obs.AggregatorTarget, Equals, item.AggregatorTargetAsset, comment)
		if tc.limit == 0 {
			c.Check(obs.AggregatorTargetLimit, IsNil, comment)
		} else if c.Check(obs.AggregatorTargetLimit, NotNil, comment) {
			c.Check(obs.AggregatorTargetLimit.Equal(limit), Equals, true, comment)
		}

		if tc.arm {
			s.send(c, &simAggregator, nil)
		}
		txid, err := s.client.BroadcastTx(item, raw)
		c.Assert(err, IsNil, comment)
		c.Assert(s.chain.commit(), IsNil, comment)
		receipt := s.chain.receipt(ecommon.HexToHash(txid))
		c.Assert(receipt, NotNil, comment)
		c.Assert(receipt.Status, Equals, tc.wantStatus, comment)
		wantRecipient := big.NewInt(0)
		if tc.wantRecipient {
			wantRecipient = amount
		}
		c.Check(s.chain.balance(simRecipient).String(), Equals, wantRecipient.String(), comment)
		c.Check(s.chain.balance(s.router).Sign(), Equals, 0, comment)
		if receipt.Status != etypes.ReceiptStatusSuccessful {
			// the scanner reports a failed vault tx as a 1-unit gas-only tx, which
			// THORNode does not match, so the outbound is rescheduled
			c.Check(len(receipt.Logs), Equals, 0, comment)
			continue
		}

		// the scanner's parser, over the receipt, sees what THORNode schedules
		scanned := &stypes.TxInItem{Tx: txid}
		parser := evm.NewSmartContractLogParser(
			func(addr *ecommon.Address, _ bool) bool { return *addr == s.router },
			s.client.evmScanner.tokenManager.GetAssetFromTokenAddress,
			s.client.evmScanner.tokenManager.GetTokenDecimalsForTHORChain,
			s.client.evmScanner.tokenManager.ConvertAmount,
			s.client.evmScanner.vaultABI,
			common.AVAXAsset,
			0,
		)
		_, err = parser.GetTxInItem(receipt.Logs, scanned)
		c.Assert(err, IsNil, comment)
		c.Check(strings.EqualFold(scanned.Aggregator, obs.Aggregator), Equals, true, comment)
		c.Check(strings.EqualFold(scanned.AggregatorTarget, obs.AggregatorTarget), Equals, true, comment)
		if tc.limit == 0 {
			c.Check(scanned.AggregatorTargetLimit, IsNil, comment)
		} else if c.Check(scanned.AggregatorTargetLimit, NotNil, comment) {
			c.Check(scanned.AggregatorTargetLimit.Equal(limit), Equals, true, comment)
		}
		c.Check(strings.EqualFold(scanned.To, obs.To), Equals, true, comment)
		c.Check(scanned.Coins.EqualsEx(obs.Coins), Equals, true, comment)
		c.Check(scanned.Memo, Equals, obs.Memo, comment)
	}
}
