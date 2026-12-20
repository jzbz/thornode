package evm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	. "gopkg.in/check.v1"

	evm "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/reporter"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const (
	vaultTestOwner   = "0x9f4aab49a9cd8fc54dcb3701846f608a6f2c44da"
	vaultTestOwner2  = "0x1111111111111111111111111111111111111111"
	vaultTestRouter  = "0x17ab05351fc94a1a67bf3f56ddbb941ae6c63e25"
	vaultTestRouter2 = "0x2222222222222222222222222222222222222222"
	vaultTestERC20A  = "0x3b7fa4dd21c6f9ba3ca375217ead7cab9d6bf483"
	vaultTestERC20B  = "0xdac17f958d2ee523a2206206994597c13d831ec7"
)

type vaultRPCMessage struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// vaultRPCServer is the RPC host of a test EVMClient. It answers the calls the
// client makes when it starts, and eth_getBalance and the router's
// vaultAllowance eth_call singly and in batches, recording every HTTP request
// made after reset.
type vaultRPCServer struct {
	*httptest.Server

	mu       sync.Mutex
	requests [][]string
	// params holds the raw params of every call, single or batched.
	params []string

	balances    map[string]map[string]*big.Int // owner -> token -> raw balance
	defaults    map[string]*big.Int            // token -> raw balance, for any other owner
	failInBatch map[string]bool                // token whose read errors inside a batch
	failAlways  map[string]bool                // token whose read always errors
}

func newVaultRPCServer() *vaultRPCServer {
	s := &vaultRPCServer{
		balances:    map[string]map[string]*big.Int{},
		defaults:    map[string]*big.Int{},
		failInBatch: map[string]bool{},
		failAlways:  map[string]bool{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func (s *vaultRPCServer) serve(rw http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	body = bytes.TrimSpace(body)
	batch := len(body) > 0 && body[0] == '['
	var msgs []vaultRPCMessage
	if batch {
		err = json.Unmarshal(body, &msgs)
	} else {
		var msg vaultRPCMessage
		err = json.Unmarshal(body, &msg)
		msgs = []vaultRPCMessage{msg}
	}
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	methods := make([]string, 0, len(msgs))
	replies := make([]map[string]interface{}, 0, len(msgs))
	for _, msg := range msgs {
		methods = append(methods, msg.Method)
		params, _ := json.Marshal(msg.Params)
		s.params = append(s.params, string(params))
		replies = append(replies, s.reply(msg, batch))
	}
	s.requests = append(s.requests, methods)
	s.mu.Unlock()

	var out interface{} = replies[0]
	if batch {
		out = replies
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(out)
}

func (s *vaultRPCServer) reply(msg vaultRPCMessage, batch bool) map[string]interface{} {
	resp := map[string]interface{}{"jsonrpc": "2.0", "id": msg.ID}
	fail := func(text string) map[string]interface{} {
		resp["error"] = map[string]interface{}{"code": -32000, "message": text}
		return resp
	}
	var owner, token string
	switch msg.Method {
	case "eth_chainId":
		resp["result"] = "0xf"
		return resp
	case "eth_blockNumber":
		resp["result"] = "0x7"
		return resp
	case "eth_gasPrice":
		resp["result"] = "0x1"
		return resp
	case "eth_getBalance":
		if len(msg.Params) == 0 || json.Unmarshal(msg.Params[0], &owner) != nil {
			return fail("bad eth_getBalance params")
		}
		owner, token = strings.ToLower(owner), evm.NativeTokenAddr
	case "eth_call":
		var call struct {
			Input string `json:"input"`
		}
		if len(msg.Params) == 0 || json.Unmarshal(msg.Params[0], &call) != nil {
			return fail("bad eth_call params")
		}
		input := strings.TrimPrefix(call.Input, "0x")
		if !strings.HasPrefix(input, "03b6a673") || len(input) != 8+64+64 {
			return fail("unexpected eth_call input")
		}
		owner, token = "0x"+input[8+24:8+64], "0x"+input[len(input)-40:]
	default:
		return fail("unexpected method " + msg.Method)
	}
	if s.failAlways[token] || (batch && s.failInBatch[token]) {
		return fail("read failed for " + token)
	}
	balance, ok := s.balances[owner][token]
	if !ok {
		balance, ok = s.defaults[token]
	}
	if !ok {
		return fail("unknown balance " + owner + " " + token)
	}
	if msg.Method == "eth_getBalance" {
		resp["result"] = hexutil.EncodeBig(balance)
	} else {
		resp["result"] = fmt.Sprintf("0x%064x", balance)
	}
	return resp
}

func (s *vaultRPCServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
	s.params = nil
}

func (s *vaultRPCServer) recorded() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.requests...)
}

func (s *vaultRPCServer) sizes() []int {
	requests := s.recorded()
	out := make([]int, len(requests))
	for i, r := range requests {
		out[i] = len(r)
	}
	return out
}

// newVaultBalanceClient builds an AVAX client whose RPC host is rpc, with the
// given batch size, and clears what its start-up recorded.
func (s *EVMSuite) newVaultBalanceClient(c *C, rpc *vaultRPCServer, batchSize int) *EVMClient {
	pubkeyMgr, err := pubkeymanager.NewPubKeyManager(s.bridge, s.m)
	c.Assert(err, IsNil)
	poolMgr := thorclient.NewPoolMgr(s.bridge)
	e, err := NewEVMClient(s.thorKeys, config.BifrostChainConfiguration{
		ChainID:        common.AVAXChain,
		RPCHost:        rpc.URL,
		SolvencyBlocks: 100,
		BlockScanner: config.BifrostBlockScannerConfiguration{
			ChainID:              common.AVAXChain,
			StartBlockHeight:     1,
			HTTPRequestTimeout:   time.Second,
			TransactionBatchSize: batchSize,
		},
	}, nil, s.bridge, s.m, pubkeyMgr, poolMgr)
	c.Assert(err, IsNil)
	rpc.reset()
	return e
}

func assetsOf(c *C, tokens ...string) []common.Asset {
	assets := []common.Asset{common.AVAXAsset}
	for i, token := range tokens {
		asset, err := common.NewAsset(fmt.Sprintf("AVAX.TKN%c-%s", 'A'+i, strings.ToUpper(token)))
		c.Assert(err, IsNil)
		assets = append(assets, asset)
	}
	return assets
}

func eighteen(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e18))
}

func wholeUnits(coins common.Coins) map[string]uint64 {
	out := make(map[string]uint64, len(coins))
	for _, coin := range coins {
		out[coin.Asset.String()] = coin.Amount.Uint64() / common.One
	}
	return out
}

func newTwoVaultServer() *vaultRPCServer {
	rpc := newVaultRPCServer()
	rpc.balances[vaultTestOwner] = map[string]*big.Int{evm.NativeTokenAddr: eighteen(3), vaultTestERC20A: eighteen(5)}
	rpc.balances[vaultTestOwner2] = map[string]*big.Int{evm.NativeTokenAddr: eighteen(13), vaultTestERC20A: eighteen(17), vaultTestERC20B: eighteen(19)}
	return rpc
}

func twoVaultQueries(c *C) []evm.VaultBalanceQuery {
	return []evm.VaultBalanceQuery{
		{Addr: vaultTestOwner, Router: vaultTestRouter, Assets: assetsOf(c, vaultTestERC20A)},
		{Addr: vaultTestOwner2, Router: vaultTestRouter2, Assets: assetsOf(c, vaultTestERC20A, vaultTestERC20B)},
	}
}

const (
	vaultTestAssetA = "AVAX.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483"
	vaultTestAssetB = "AVAX.TKNB-0XDAC17F958D2EE523A2206206994597C13D831EC7"
)

// readVaultCoins reads vault's assets held at addr through the solvency
// balance reader, as GetVaultAccounts does for each vault.
func readVaultCoins(e *EVMClient, addr, router string, vault types2.Vault, height *big.Int) common.Coins {
	query := evm.VaultBalanceQuery{Addr: addr, Router: router, Assets: evm.VaultAssets(vault, e.cfg.ChainID)}
	return e.vaultBalanceSource().ReadVaultCoins([]evm.VaultBalanceQuery{query}, height)[0]
}

func (s *EVMSuite) TestReadVaultCoinsBatchesEveryVaultTogether(c *C) {
	rpc := newTwoVaultServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc, 500)

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	c.Assert(coins, HasLen, 2)
	c.Check(wholeUnits(coins[0]), DeepEquals, map[string]uint64{"AVAX.AVAX": 3, vaultTestAssetA: 5})
	c.Check(wholeUnits(coins[1]), DeepEquals, map[string]uint64{"AVAX.AVAX": 13, vaultTestAssetA: 17, vaultTestAssetB: 19})
	c.Check(rpc.sizes(), DeepEquals, []int{5})
}

func (s *EVMSuite) TestReadVaultCoinsReadsUnansweredReadsAlone(c *C) {
	rpc := newTwoVaultServer()
	defer rpc.Close()
	rpc.failInBatch[vaultTestERC20A] = true // both vaults' A: read again alone
	rpc.failAlways[vaultTestERC20B] = true  // left out, as a failed single read is
	e := s.newVaultBalanceClient(c, rpc, 500)

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	c.Assert(coins, HasLen, 2)
	c.Check(wholeUnits(coins[0]), DeepEquals, map[string]uint64{"AVAX.AVAX": 3, vaultTestAssetA: 5})
	c.Check(wholeUnits(coins[1]), DeepEquals, map[string]uint64{"AVAX.AVAX": 13, vaultTestAssetA: 17})
	c.Check(rpc.sizes(), DeepEquals, []int{5, 1, 1, 1})
}

func (s *EVMSuite) TestReadVaultCoinsSplitsBatchesAtTheConfiguredSize(c *C) {
	rpc := newTwoVaultServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc, 2)

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	c.Assert(coins, HasLen, 2)
	c.Check(wholeUnits(coins[1]), DeepEquals, map[string]uint64{"AVAX.AVAX": 13, vaultTestAssetA: 17, vaultTestAssetB: 19})
	// Two batches of 2; the fifth read, alone, goes as a single call.
	c.Check(rpc.sizes(), DeepEquals, []int{2, 2, 1})
}

func (s *EVMSuite) TestReadVaultCoinsBatchesTheVaultsReads(c *C) {
	rpc := newTwoVaultServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc, 500)
	tknA, err := common.NewAsset(vaultTestAssetA)
	c.Assert(err, IsNil)
	vault := types2.Vault{Coins: common.NewCoins(
		common.NewCoin(tknA, cosmos.NewUint(1)),
		common.NewCoin(common.BTCAsset, cosmos.NewUint(1)), // other chain: not read
		common.NewCoin(common.AVAXAsset, cosmos.NewUint(1)),
		common.NewCoin(tknA, cosmos.NewUint(2)), // duplicate: read once
	)}

	coins := readVaultCoins(e, vaultTestOwner, vaultTestRouter, vault, big.NewInt(100))

	c.Assert(coins, HasLen, 2)
	c.Check(coins[0].Asset.Equals(common.AVAXAsset), Equals, true)
	c.Check(wholeUnits(coins), DeepEquals, map[string]uint64{"AVAX.AVAX": 3, vaultTestAssetA: 5})
	c.Check(rpc.sizes(), DeepEquals, []int{2})
}

// The reporter reads every EVM vault with one GetVaultAccounts call.
var _ reporter.VaultAccountsReader = (*EVMClient)(nil)

// solvencyTestVaults takes the suite's asgard vaults and gives each AVAX and
// token A to hold. The RPC holds i+1 AVAX and none of token A for vault i.
func (s *EVMSuite) solvencyTestVaults(c *C, e *EVMClient, rpc *vaultRPCServer) types2.Vaults {
	asgards, err := s.bridge.GetAsgards()
	c.Assert(err, IsNil)
	c.Assert(len(asgards) > 1, Equals, true)
	tknA, err := common.NewAsset(vaultTestAssetA)
	c.Assert(err, IsNil)
	vaults := make(types2.Vaults, len(asgards))
	for i, v := range asgards {
		v.Coins = common.NewCoins(
			common.NewCoin(common.AVAXAsset, cosmos.NewUint(100*common.One)),
			common.NewCoin(tknA, cosmos.NewUint(100*common.One)),
		)
		vaults[i] = v
		rpc.balances[strings.ToLower(e.GetAddress(v.PubKey))] = map[string]*big.Int{
			evm.NativeTokenAddr: eighteen(int64(i + 1)),
			vaultTestERC20A:     big.NewInt(0),
		}
	}
	return vaults
}

func (s *EVMSuite) TestGetVaultAccountsReadsEveryVaultInOneRequestWithoutNonces(c *C) {
	rpc := newVaultRPCServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc, 500)
	vaults := s.solvencyTestVaults(c, e, rpc)

	accounts, readErrs := e.GetVaultAccounts(vaults, big.NewInt(100))

	requests := rpc.recorded()
	c.Assert(requests, HasLen, 1)
	c.Check(requests[0], HasLen, 2*len(vaults))
	for _, method := range requests[0] {
		c.Check(method, Not(Equals), "eth_getTransactionCount")
	}
	rpc.mu.Lock()
	for _, p := range rpc.params {
		c.Check(strings.HasSuffix(p, `,"0x64"]`), Equals, true, Commentf("want each read at height 100: %s", p))
	}
	rpc.mu.Unlock()
	c.Assert(accounts, HasLen, len(vaults))
	c.Assert(readErrs, HasLen, len(vaults))
	for i := range vaults {
		c.Check(readErrs[i], IsNil)
		c.Check(wholeUnits(accounts[i].Coins), DeepEquals, map[string]uint64{"AVAX.AVAX": uint64(i + 1), vaultTestAssetA: 0},
			Commentf("vault %d", i))
	}
}

// With no balance read answered, as when the RPC is down, a vault gets an
// error: an empty coin set would read as insolvent. Before batching, the nonce
// read failed first and failed the vault the same way.
func (s *EVMSuite) TestGetVaultAccountsFailsVaultsWithNoBalanceRead(c *C) {
	rpc := newVaultRPCServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc, 500)
	vaults := s.solvencyTestVaults(c, e, rpc)
	rpc.failAlways[evm.NativeTokenAddr] = true
	rpc.failAlways[vaultTestERC20A] = true

	accounts, readErrs := e.GetVaultAccounts(vaults, big.NewInt(100))

	c.Check(len(rpc.recorded()) > 0, Equals, true)
	c.Assert(accounts, HasLen, len(vaults))
	c.Assert(readErrs, HasLen, len(vaults))
	for i := range vaults {
		c.Check(readErrs[i], NotNil, Commentf("vault %d", i))
	}
}

// A vault with any asset left unread gets an error rather than a partial coin
// set: the missing asset would read as a zero balance and report the vault
// insolvent.
func (s *EVMSuite) TestGetVaultAccountsFailsAVaultWithOneBalanceUnread(c *C) {
	rpc := newVaultRPCServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc, 500)
	vaults := s.solvencyTestVaults(c, e, rpc)
	// The first vault's token A read fails, batched and alone; its AVAX read
	// still answers.
	delete(rpc.balances[strings.ToLower(e.GetAddress(vaults[0].PubKey))], vaultTestERC20A)

	accounts, readErrs := e.GetVaultAccounts(vaults, big.NewInt(100))

	c.Assert(readErrs, HasLen, len(vaults))
	c.Check(readErrs[0], NotNil, Commentf("want the partly read vault to fail"))
	for i := 1; i < len(vaults); i++ {
		c.Check(readErrs[i], IsNil, Commentf("vault %d", i))
		c.Check(wholeUnits(accounts[i].Coins), DeepEquals, map[string]uint64{"AVAX.AVAX": uint64(i + 1), vaultTestAssetA: 0},
			Commentf("vault %d", i))
	}
}
