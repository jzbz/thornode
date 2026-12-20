package ethereum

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
	"github.com/ethereum/go-ethereum/ethclient"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/evm"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	"gitlab.com/thorchain/thornode/v3/bifrost/reporter"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

const (
	balanceTestVault  = "0x9f4aab49a9cd8fc54dcb3701846f608a6f2c44da"
	balanceTestRouter = "0xe65e9d372f8cacc7b6dfcd4af6507851ed31bb44"
	balanceTestERC20A = "0x3b7fa4dd21c6f9ba3ca375217ead7cab9d6bf483"
	balanceTestERC20B = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	balanceTestERC20C = "0xdac17f958d2ee523a2206206994597c13d831ec7"
	// vaultAllowance(address,address) selector.
	vaultAllowanceSelector = "03b6a673"
)

type balanceRPCMessage struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id"`
	Method  string            `json:"method"`
	Params  []json.RawMessage `json:"params"`
}

// balanceRPCServer is a JSON-RPC server answering eth_getBalance and the
// router's vaultAllowance eth_call, in single and batch form. It records
// every HTTP request so a test can tell one batch from many round trips.
type balanceRPCServer struct {
	*httptest.Server

	mu sync.Mutex
	// requests holds the methods of each HTTP request, in arrival order.
	requests [][]string
	// params holds the raw params of every call, single or batched.
	params []string

	balances      map[string]*big.Int // token address (or ethToken) -> raw balance
	rejectBatches bool                // answer any batch with HTTP 400
	failInBatch   map[string]bool     // token whose read errors inside a batch only
	failAlways    map[string]bool     // token whose read always errors
	nullInBatch   map[string]bool     // token whose read returns null inside a batch only
	emptyInBatch  map[string]bool     // token whose eth_call returns "0x" inside a batch only
	// rejectBatchWith refuses, with HTTP 400, any batch that reads this token.
	rejectBatchWith map[string]bool
	// ownerBalances overrides balances for one owner address (lower case).
	ownerBalances map[string]map[string]*big.Int
}

func newBalanceRPCServer(balances map[string]*big.Int) *balanceRPCServer {
	s := &balanceRPCServer{
		balances:        balances,
		failInBatch:     map[string]bool{},
		failAlways:      map[string]bool{},
		nullInBatch:     map[string]bool{},
		emptyInBatch:    map[string]bool{},
		rejectBatchWith: map[string]bool{},
		ownerBalances:   map[string]map[string]*big.Int{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

func (s *balanceRPCServer) serve(rw http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	body = bytes.TrimSpace(body)
	batch := len(body) > 0 && body[0] == '['

	var msgs []balanceRPCMessage
	if batch {
		err = json.Unmarshal(body, &msgs)
	} else {
		var msg balanceRPCMessage
		err = json.Unmarshal(body, &msg)
		msgs = []balanceRPCMessage{msg}
	}
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	methods := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		methods = append(methods, msg.Method)
	}
	s.requests = append(s.requests, methods)
	refuse := batch && s.rejectBatches
	for _, msg := range msgs {
		if _, token, err := balanceReadOf(msg); batch && err == nil && s.rejectBatchWith[token] {
			refuse = true
		}
	}
	if refuse {
		s.mu.Unlock()
		http.Error(rw, "batch requests are not supported", http.StatusBadRequest)
		return
	}
	replies := make([]map[string]interface{}, 0, len(msgs))
	for _, msg := range msgs {
		params, _ := json.Marshal(msg.Params)
		s.params = append(s.params, string(params))
		replies = append(replies, s.reply(msg, batch))
	}
	s.mu.Unlock()

	var out interface{} = replies[0]
	if batch {
		out = replies
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(out)
}

func (s *balanceRPCServer) reply(msg balanceRPCMessage, batch bool) map[string]interface{} {
	resp := map[string]interface{}{"jsonrpc": "2.0", "id": msg.ID}
	fail := func(text string) map[string]interface{} {
		resp["error"] = map[string]interface{}{"code": -32000, "message": text}
		return resp
	}

	owner, token, err := balanceReadOf(msg)
	if err != nil {
		return fail(err.Error())
	}

	if s.failAlways[token] || (batch && s.failInBatch[token]) {
		return fail("read failed for " + token)
	}
	if batch && s.nullInBatch[token] {
		resp["result"] = nil
		return resp
	}
	if batch && s.emptyInBatch[token] {
		resp["result"] = "0x"
		return resp
	}
	balance, ok := s.balances[token]
	if byToken, found := s.ownerBalances[owner]; found {
		balance, ok = byToken[token]
	}
	if !ok {
		return fail("unknown token " + token)
	}
	if msg.Method == "eth_getBalance" {
		resp["result"] = hexutil.EncodeBig(balance)
		return resp
	}
	resp["result"] = fmt.Sprintf("0x%064x", balance)
	return resp
}

// balanceReadOf returns the owner and token (lower case) a balance read asks
// for: ethToken for eth_getBalance, the vaultAllowance token for eth_call.
func balanceReadOf(msg balanceRPCMessage) (owner, token string, err error) {
	switch msg.Method {
	case "eth_getBalance":
		if len(msg.Params) == 0 || json.Unmarshal(msg.Params[0], &owner) != nil {
			return "", "", fmt.Errorf("bad eth_getBalance params")
		}
		return strings.ToLower(owner), ethToken, nil
	case "eth_call":
		var call struct {
			Input string `json:"input"`
		}
		if len(msg.Params) == 0 || json.Unmarshal(msg.Params[0], &call) != nil {
			return "", "", fmt.Errorf("bad eth_call params")
		}
		input := strings.TrimPrefix(call.Input, "0x")
		if !strings.HasPrefix(input, vaultAllowanceSelector) || len(input) != 8+64+64 {
			return "", "", fmt.Errorf("unexpected eth_call input")
		}
		return "0x" + input[8+24:8+64], "0x" + input[len(input)-40:], nil
	default:
		return "", "", fmt.Errorf("unexpected method %s", msg.Method)
	}
}

func (s *balanceRPCServer) recorded() ([][]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.requests...), append([]string(nil), s.params...)
}

// newVaultBalanceClient builds a client whose THORChain bridge is the suite
// server and whose ETH RPC reads go to rpc.
func (s *EthereumSuite) newVaultBalanceClient(c *C, rpc *balanceRPCServer) *Client {
	return s.newVaultBalanceClientWithBatchSize(c, rpc, 100)
}

func (s *EthereumSuite) newVaultBalanceClientWithBatchSize(c *C, rpc *balanceRPCServer, batchSize int) *Client {
	pubkeyMgr, err := pubkeymanager.NewPubKeyManager(s.bridge, s.m)
	c.Assert(err, IsNil)
	poolMgr := thorclient.NewPoolMgr(s.bridge)
	e, err := NewClient(s.thorKeys, config.BifrostChainConfiguration{
		RPCHost: "http://" + s.server.Listener.Addr().String(),
		BlockScanner: config.BifrostBlockScannerConfiguration{
			StartBlockHeight:     1,
			HTTPRequestTimeout:   time.Second,
			TransactionBatchSize: batchSize,
		},
		ChainID: common.ETHChain,
	}, nil, s.bridge, s.m, pubkeyMgr, poolMgr)
	c.Assert(err, IsNil)
	e.ethScanner.globalNetworkFeeQueue = make(chan common.NetworkFee, 1)

	// Known decimals, so ConvertAmount makes no RPC reads of its own.
	for symbol, token := range map[string]string{"TKNA": balanceTestERC20A, "TKNB": balanceTestERC20B, "TKNC": balanceTestERC20C} {
		c.Assert(e.ethScanner.tokens.SaveTokenMeta(symbol, strings.ToUpper(token), 18), IsNil)
	}

	ec, err := ethclient.Dial(rpc.URL)
	c.Assert(err, IsNil)
	e.client = ec
	return e
}

func balanceTestVaultWith(c *C, tokens ...string) types2.Vault {
	coins := common.Coins{common.NewCoin(common.ETHAsset, cosmos.NewUint(1))}
	for i, token := range tokens {
		asset, err := common.NewAsset(fmt.Sprintf("ETH.TKN%c-%s", 'A'+i, strings.ToUpper(token)))
		c.Assert(err, IsNil)
		coins = append(coins, common.NewCoin(asset, cosmos.NewUint(1)))
	}
	return types2.Vault{Coins: coins}
}

func eth(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e18))
}

// amountsByAsset maps each coin's asset string to its amount in whole units.
func amountsByAsset(coins common.Coins) map[string]uint64 {
	out := make(map[string]uint64, len(coins))
	for _, coin := range coins {
		out[coin.Asset.String()] = coin.Amount.Uint64() / common.One
	}
	return out
}

// readVaultCoins reads vault's assets held at addr through the solvency
// balance reader, as GetVaultAccounts does for each vault.
func readVaultCoins(e *Client, addr, router string, vault types2.Vault, height *big.Int) common.Coins {
	query := evm.VaultBalanceQuery{Addr: addr, Router: router, Assets: evm.VaultAssets(vault, e.cfg.ChainID)}
	return e.vaultBalanceSource().ReadVaultCoins([]evm.VaultBalanceQuery{query}, height)[0]
}

func (s *EthereumSuite) TestReadVaultCoinsReadsAllAssetsInOneBatch(c *C) {
	rpc := newBalanceRPCServer(map[string]*big.Int{
		ethToken:          eth(3),
		balanceTestERC20A: eth(5),
		balanceTestERC20B: eth(7),
		balanceTestERC20C: eth(11),
	})
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)
	vault := balanceTestVaultWith(c, balanceTestERC20A, balanceTestERC20B, balanceTestERC20C)

	coins := readVaultCoins(e, balanceTestVault, balanceTestRouter, vault, big.NewInt(100))

	c.Check(amountsByAsset(coins), DeepEquals, map[string]uint64{
		"ETH.ETH": 3,
		"ETH.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483": 5,
		"ETH.TKNB-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48": 7,
		"ETH.TKNC-0XDAC17F958D2EE523A2206206994597C13D831EC7": 11,
	})
	requests, params := rpc.recorded()
	c.Assert(requests, HasLen, 1)
	c.Check(requests[0], HasLen, 4)
	// Every read is pinned to the requested height, as the serial reads are.
	c.Assert(params, HasLen, 4)
	for _, p := range params {
		c.Check(strings.HasSuffix(p, `,"0x64"]`), Equals, true, Commentf("params %s", p))
	}
}

func (s *EthereumSuite) TestReadVaultCoinsRetriesFailedBatchElementsAlone(c *C) {
	rpc := newBalanceRPCServer(map[string]*big.Int{
		ethToken:          eth(3),
		balanceTestERC20A: eth(5),
		balanceTestERC20B: eth(7),
		balanceTestERC20C: eth(11),
	})
	defer rpc.Close()
	rpc.failInBatch[balanceTestERC20A] = true // recovers when read alone
	rpc.failAlways[balanceTestERC20C] = true  // skipped, as a failed serial read is
	e := s.newVaultBalanceClient(c, rpc)
	vault := balanceTestVaultWith(c, balanceTestERC20A, balanceTestERC20B, balanceTestERC20C)

	coins := readVaultCoins(e, balanceTestVault, balanceTestRouter, vault, big.NewInt(100))

	c.Check(amountsByAsset(coins), DeepEquals, map[string]uint64{
		"ETH.ETH": 3,
		"ETH.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483": 5,
		"ETH.TKNB-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48": 7,
	})
	requests, _ := rpc.recorded()
	// One batch, then one single read for each element the batch didn't answer.
	c.Assert(requests, HasLen, 3)
	c.Check(requests[0], HasLen, 4)
	c.Check(requests[1], DeepEquals, []string{"eth_call"})
	c.Check(requests[2], DeepEquals, []string{"eth_call"})
}

func (s *EthereumSuite) TestReadVaultCoinsFallsBackToSingleReadsWhenBatchRejected(c *C) {
	rpc := newBalanceRPCServer(map[string]*big.Int{
		ethToken:          eth(3),
		balanceTestERC20A: eth(5),
		balanceTestERC20B: eth(7),
	})
	defer rpc.Close()
	rpc.rejectBatches = true
	e := s.newVaultBalanceClient(c, rpc)
	vault := balanceTestVaultWith(c, balanceTestERC20A, balanceTestERC20B)

	coins := readVaultCoins(e, balanceTestVault, balanceTestRouter, vault, big.NewInt(100))

	c.Check(amountsByAsset(coins), DeepEquals, map[string]uint64{
		"ETH.ETH": 3,
		"ETH.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483": 5,
		"ETH.TKNB-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48": 7,
	})
	requests, _ := rpc.recorded()
	// The refused batch, then the three reads one at a time.
	c.Assert(requests, HasLen, 4)
	c.Check(requests[0], HasLen, 3)
	for _, r := range requests[1:] {
		c.Check(r, HasLen, 1)
	}
}

func (s *EthereumSuite) TestReadVaultCoinsRereadsUnusableBatchResultsAlone(c *C) {
	rpc := newBalanceRPCServer(map[string]*big.Int{
		ethToken:          eth(3),
		balanceTestERC20A: eth(5),
		balanceTestERC20B: eth(7),
	})
	defer rpc.Close()
	rpc.nullInBatch[ethToken] = true
	rpc.nullInBatch[balanceTestERC20A] = true
	rpc.emptyInBatch[balanceTestERC20B] = true
	e := s.newVaultBalanceClient(c, rpc)
	vault := balanceTestVaultWith(c, balanceTestERC20A, balanceTestERC20B)

	coins := readVaultCoins(e, balanceTestVault, balanceTestRouter, vault, big.NewInt(100))

	// A null or undecodable answer is never taken as a zero balance.
	c.Check(amountsByAsset(coins), DeepEquals, map[string]uint64{
		"ETH.ETH": 3,
		"ETH.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483": 5,
		"ETH.TKNB-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48": 7,
	})
	requests, _ := rpc.recorded()
	c.Assert(requests, HasLen, 4)
	c.Check(requests[0], HasLen, 3)
}

func (s *EthereumSuite) TestReadVaultCoinsReadsSingleAssetWithoutBatch(c *C) {
	rpc := newBalanceRPCServer(map[string]*big.Int{ethToken: eth(3)})
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)

	coins := readVaultCoins(e, balanceTestVault, balanceTestRouter, balanceTestVaultWith(c), big.NewInt(100))

	c.Check(amountsByAsset(coins), DeepEquals, map[string]uint64{"ETH.ETH": 3})
	requests, _ := rpc.recorded()
	c.Check(requests, DeepEquals, [][]string{{"eth_getBalance"}})
}

func (s *EthereumSuite) TestReadVaultCoinsWithoutRouterSkipsTokensAsBefore(c *C) {
	rpc := newBalanceRPCServer(map[string]*big.Int{
		ethToken:          eth(3),
		balanceTestERC20A: eth(5),
	})
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)
	vault := balanceTestVaultWith(c, balanceTestERC20A)

	coins := readVaultCoins(e, balanceTestVault, "", vault, big.NewInt(100))

	// Token reads need the router, so only ETH can be read, and alone.
	c.Check(amountsByAsset(coins), DeepEquals, map[string]uint64{"ETH.ETH": 3})
	requests, _ := rpc.recorded()
	c.Check(requests, DeepEquals, [][]string{{"eth_getBalance"}})
}

// Batched reads must ask for exactly what GetBalance asks for through
// ethclient, or batching and non-batching nodes could report different
// solvency balances for the same height.
func (s *EthereumSuite) TestBatchedReadsSendTheSameParamsAsSingleReads(c *C) {
	tokens := []string{ethToken, balanceTestERC20A, balanceTestERC20B}
	for _, height := range []*big.Int{nil, big.NewInt(100), big.NewInt(-1)} {
		rpc := newBalanceRPCServer(map[string]*big.Int{
			ethToken:          eth(3),
			balanceTestERC20A: eth(5),
			balanceTestERC20B: eth(7),
		})
		e := s.newVaultBalanceClient(c, rpc)

		for _, token := range tokens {
			_, err := e.GetBalance(balanceTestVault, token, height, balanceTestRouter)
			c.Assert(err, IsNil)
		}
		_, single := rpc.recorded()

		reads := make([]evm.BalanceRead, len(tokens))
		for i, token := range tokens {
			reads[i] = evm.BalanceRead{Addr: balanceTestVault, Token: token, Router: balanceTestRouter}
		}
		balances := e.vaultBalanceSource().Batch(reads, height)
		requests, all := rpc.recorded()
		rpc.Close()

		c.Assert(requests, HasLen, len(tokens)+1, Commentf("height %v", height))
		c.Check(all[len(single):], DeepEquals, single, Commentf("height %v", height))
		c.Check(balances, DeepEquals, []*big.Int{eth(3), eth(5), eth(7)}, Commentf("height %v", height))
	}
}

const (
	balanceTestVault2  = "0x1111111111111111111111111111111111111111"
	balanceTestRouter2 = "0x2222222222222222222222222222222222222222"
)

// twoVaultQueries reads ETH and ERC20 A for the first vault, and ETH, A and B
// for the second, each at its own address and router: five reads in all.
func twoVaultQueries(c *C) []evm.VaultBalanceQuery {
	assets := func(v types2.Vault) []common.Asset {
		out := make([]common.Asset, 0, len(v.Coins))
		for _, coin := range v.Coins {
			out = append(out, coin.Asset)
		}
		return out
	}
	return []evm.VaultBalanceQuery{
		{Addr: balanceTestVault, Router: balanceTestRouter, Assets: assets(balanceTestVaultWith(c, balanceTestERC20A))},
		{Addr: balanceTestVault2, Router: balanceTestRouter2, Assets: assets(balanceTestVaultWith(c, balanceTestERC20A, balanceTestERC20B))},
	}
}

func newTwoVaultRPCServer() *balanceRPCServer {
	rpc := newBalanceRPCServer(nil)
	rpc.ownerBalances[balanceTestVault] = map[string]*big.Int{ethToken: eth(3), balanceTestERC20A: eth(5)}
	rpc.ownerBalances[balanceTestVault2] = map[string]*big.Int{ethToken: eth(13), balanceTestERC20A: eth(17), balanceTestERC20B: eth(19)}
	return rpc
}

func checkTwoVaultCoins(c *C, coins []common.Coins) {
	c.Assert(coins, HasLen, 2)
	c.Check(amountsByAsset(coins[0]), DeepEquals, map[string]uint64{
		"ETH.ETH": 3,
		"ETH.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483": 5,
	})
	c.Check(amountsByAsset(coins[1]), DeepEquals, map[string]uint64{
		"ETH.ETH": 13,
		"ETH.TKNA-0X3B7FA4DD21C6F9BA3CA375217EAD7CAB9D6BF483": 17,
		"ETH.TKNB-0XA0B86991C6218B36C1D19D4A2E9EB0CE3606EB48": 19,
	})
}

func requestSizes(requests [][]string) []int {
	sizes := make([]int, len(requests))
	for i, r := range requests {
		sizes[i] = len(r)
	}
	return sizes
}

func (s *EthereumSuite) TestReadVaultCoinsBatchesEveryVaultTogether(c *C) {
	rpc := newTwoVaultRPCServer()
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	checkTwoVaultCoins(c, coins)
	requests, params := rpc.recorded()
	c.Check(requestSizes(requests), DeepEquals, []int{5})
	// Each vault's token reads go to that vault's router.
	routers := map[string]int{}
	for _, p := range params {
		for _, router := range []string{balanceTestRouter, balanceTestRouter2} {
			if strings.Contains(p, `"to":"`+router+`"`) {
				routers[router]++
			}
		}
	}
	c.Check(routers, DeepEquals, map[string]int{balanceTestRouter: 1, balanceTestRouter2: 2})
}

func (s *EthereumSuite) TestReadVaultCoinsSplitsBatchesAtTheConfiguredSize(c *C) {
	rpc := newTwoVaultRPCServer()
	defer rpc.Close()
	e := s.newVaultBalanceClientWithBatchSize(c, rpc, 2)

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	checkTwoVaultCoins(c, coins)
	requests, _ := rpc.recorded()
	c.Check(requestSizes(requests), DeepEquals, []int{2, 2, 1})
}

// solvency_batch_size, when set, sizes the balance batches instead of
// transaction_batch_size.
func (s *EthereumSuite) TestReadVaultCoinsUsesTheSolvencyBatchSize(c *C) {
	rpc := newTwoVaultRPCServer()
	defer rpc.Close()
	e := s.newVaultBalanceClientWithBatchSize(c, rpc, 100)
	e.cfg.BlockScanner.SolvencyBatchSize = 2

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	checkTwoVaultCoins(c, coins)
	requests, _ := rpc.recorded()
	c.Check(requestSizes(requests), DeepEquals, []int{2, 2, 1})
}

func (s *EthereumSuite) TestReadVaultCoinsReadsARefusedBatchAlone(c *C) {
	rpc := newTwoVaultRPCServer()
	defer rpc.Close()
	rpc.rejectBatchWith[balanceTestERC20B] = true
	e := s.newVaultBalanceClientWithBatchSize(c, rpc, 3)

	coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

	checkTwoVaultCoins(c, coins)
	requests, _ := rpc.recorded()
	// The first batch is answered. The second, which reads B, is refused, and
	// only its two reads go one at a time.
	c.Check(requestSizes(requests), DeepEquals, []int{3, 2, 1, 1})
}

func (s *EthereumSuite) TestReadVaultCoinsWithoutBatchSizeReadsOneAtATime(c *C) {
	for _, size := range []int{0, 1} {
		rpc := newTwoVaultRPCServer()
		e := s.newVaultBalanceClientWithBatchSize(c, rpc, size)

		coins := e.vaultBalanceSource().ReadVaultCoins(twoVaultQueries(c), big.NewInt(100))

		checkTwoVaultCoins(c, coins)
		requests, _ := rpc.recorded()
		rpc.Close()
		c.Check(requestSizes(requests), DeepEquals, []int{1, 1, 1, 1, 1}, Commentf("batch size %d", size))
	}
}

// The reporter reads every ETH vault with one GetVaultAccounts call.
var _ reporter.VaultAccountsReader = (*Client)(nil)

// ethSolvencyVaults returns the suite's asgard vaults with ETH funds and an
// RPC server holding i+1 ETH, and none of either token, for vault i. A vault
// the suite gives no router holds ETH only here, since its tokens can't be
// read.
func (s *EthereumSuite) ethSolvencyVaults(c *C, e *Client, rpc *balanceRPCServer) types2.Vaults {
	asgards, err := s.bridge.GetAsgards()
	c.Assert(err, IsNil)
	var vaults types2.Vaults
	for _, v := range asgards {
		if v.HasFundsForChain(common.ETHChain) {
			if e.getSmartContractAddr(v.PubKey).IsEmpty() {
				v.Coins = common.NewCoins(common.NewCoin(common.ETHAsset, cosmos.NewUint(common.One)))
			}
			owner := strings.ToLower(e.GetAddress(v.PubKey))
			rpc.ownerBalances[owner] = solvencyFixtureBalances()
			rpc.ownerBalances[owner][ethToken] = eth(int64(len(vaults) + 1))
			vaults = append(vaults, v)
		}
	}
	c.Assert(len(vaults) > 1, Equals, true)
	return vaults
}

func (s *EthereumSuite) TestGetVaultAccountsReadsEveryVaultInOneRequestWithoutNonces(c *C) {
	rpc := newBalanceRPCServer(nil)
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)
	vaults := s.ethSolvencyVaults(c, e, rpc)

	accounts, readErrs := e.GetVaultAccounts(vaults, big.NewInt(20))

	requests, params := rpc.recorded()
	c.Assert(requests, HasLen, 1)
	for _, method := range requests[0] {
		c.Check(method, Not(Equals), "eth_getTransactionCount")
	}
	for _, p := range params {
		c.Check(strings.HasSuffix(p, `,"0x14"]`), Equals, true, Commentf("want each read at height 20: %s", p))
	}
	c.Assert(accounts, HasLen, len(vaults))
	c.Assert(readErrs, HasLen, len(vaults))
	for i := range vaults {
		c.Check(readErrs[i], IsNil)
		c.Check(accounts[i].Coins.GetCoin(common.ETHAsset).Amount.Uint64(), Equals, uint64(i+1)*common.One,
			Commentf("vault %d: %s", i, accounts[i].Coins))
	}
}

// solvencyFixtureBalances holds no funds for either token the suite's asgard
// vaults track.
func solvencyFixtureBalances() map[string]*big.Int {
	return map[string]*big.Int{
		ethToken: big.NewInt(0),
		"0x242ad49dacd38ac23caf2ccc118482714206bed4": big.NewInt(0), // TKN8
		"0x62e273709da575835c7f6aef4a31140ca5b1d190": big.NewInt(0), // USDT
	}
}

// With no balance read answered, as when the RPC is down, a vault gets an
// error: an empty coin set would read as insolvent. Before batching, the nonce
// read failed first and failed the vault the same way.
func (s *EthereumSuite) TestGetVaultAccountsFailsVaultsWithNoBalanceRead(c *C) {
	rpc := newBalanceRPCServer(nil)
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)
	vaults := s.ethSolvencyVaults(c, e, rpc)
	for token := range solvencyFixtureBalances() {
		rpc.failAlways[token] = true
	}

	accounts, readErrs := e.GetVaultAccounts(vaults, big.NewInt(20))

	requests, _ := rpc.recorded()
	c.Assert(len(requests) > 0, Equals, true)
	c.Assert(accounts, HasLen, len(vaults))
	c.Assert(readErrs, HasLen, len(vaults))
	for i := range vaults {
		c.Check(readErrs[i], NotNil, Commentf("vault %d", i))
	}
}

// A vault with any asset left unread gets an error rather than a partial coin
// set: the missing asset would read as a zero balance and report the vault
// insolvent.
func (s *EthereumSuite) TestGetVaultAccountsFailsAVaultWithOneBalanceUnread(c *C) {
	rpc := newBalanceRPCServer(nil)
	defer rpc.Close()
	e := s.newVaultBalanceClient(c, rpc)
	vaults := s.ethSolvencyVaults(c, e, rpc)
	// Give the first vault a token. The suite registers no router for it, so
	// its token read fails (GetBalance needs the router) while its ETH read
	// still answers.
	partial := 0
	c.Assert(e.getSmartContractAddr(vaults[partial].PubKey).IsEmpty(), Equals, true)
	usdt, err := common.NewAsset("ETH.USDT-0X62E273709DA575835C7F6AEF4A31140CA5B1D190")
	c.Assert(err, IsNil)
	vaults[partial].Coins = vaults[partial].Coins.Add(common.NewCoin(usdt, cosmos.NewUint(common.One)))

	accounts, readErrs := e.GetVaultAccounts(vaults, big.NewInt(20))

	c.Assert(readErrs, HasLen, len(vaults))
	c.Check(readErrs[partial], NotNil, Commentf("want the partly read vault to fail"))
	for i := range vaults {
		if i == partial {
			continue
		}
		c.Check(readErrs[i], IsNil, Commentf("vault %d", i))
		c.Check(accounts[i].Coins.GetCoin(common.ETHAsset).Amount.Uint64(), Equals, uint64(i+1)*common.One)
	}
}
