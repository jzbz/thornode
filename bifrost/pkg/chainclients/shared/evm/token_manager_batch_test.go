package evm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"

	"gitlab.com/thorchain/thornode/v3/common"
)

const (
	batchTestOwner  = "0x9f4aab49a9cd8fc54dcb3701846f608a6f2c44da"
	batchTestOwner2 = "0x1111111111111111111111111111111111111111"
	batchTestRouter = "0xe65e9d372f8cacc7b6dfcd4af6507851ed31bb44"
	batchTestERC20A = "0x3b7fa4dd21c6f9ba3ca375217ead7cab9d6bf483"
	batchTestERC20B = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	// vaultAllowance(address,address) selector.
	batchTestVaultAllowance = "03b6a673"
)

type batchTestMessage struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// batchTestServer answers eth_getBalance and the router's vaultAllowance
// eth_call, singly and in batches, and records every HTTP request.
type batchTestServer struct {
	*httptest.Server

	mu       sync.Mutex
	requests [][]string // methods of each HTTP request
	params   []string   // raw params of every call

	balances      map[string]map[string]*big.Int // owner -> token -> raw balance
	rejectBatches bool                           // refuse any batch with HTTP 400
	failInBatch   map[string]bool                // token whose read errors inside a batch
	nullInBatch   map[string]bool                // token whose read returns null inside a batch
	emptyInBatch  map[string]bool                // token whose eth_call returns "0x" inside a batch
}

func newBatchTestServer(t *testing.T) *batchTestServer {
	s := &batchTestServer{
		balances: map[string]map[string]*big.Int{
			batchTestOwner:  {NativeTokenAddr: big.NewInt(3), batchTestERC20A: big.NewInt(5), batchTestERC20B: big.NewInt(7)},
			batchTestOwner2: {NativeTokenAddr: big.NewInt(13), batchTestERC20A: big.NewInt(17)},
		},
		failInBatch:  map[string]bool{},
		nullInBatch:  map[string]bool{},
		emptyInBatch: map[string]bool{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *batchTestServer) serve(rw http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	body = bytes.TrimSpace(body)
	batch := len(body) > 0 && body[0] == '['
	var msgs []batchTestMessage
	if batch {
		err = json.Unmarshal(body, &msgs)
	} else {
		var msg batchTestMessage
		err = json.Unmarshal(body, &msg)
		msgs = []batchTestMessage{msg}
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
	if batch && s.rejectBatches {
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

func (s *batchTestServer) reply(msg batchTestMessage, batch bool) map[string]interface{} {
	resp := map[string]interface{}{"jsonrpc": "2.0", "id": msg.ID}
	fail := func(text string) map[string]interface{} {
		resp["error"] = map[string]interface{}{"code": -32000, "message": text}
		return resp
	}
	var owner, token string
	switch msg.Method {
	case "eth_getBalance":
		if len(msg.Params) == 0 || json.Unmarshal(msg.Params[0], &owner) != nil {
			return fail("bad eth_getBalance params")
		}
		owner, token = strings.ToLower(owner), NativeTokenAddr
	case "eth_call":
		var call struct {
			Input string `json:"input"`
		}
		if len(msg.Params) == 0 || json.Unmarshal(msg.Params[0], &call) != nil {
			return fail("bad eth_call params")
		}
		input := strings.TrimPrefix(call.Input, "0x")
		if !strings.HasPrefix(input, batchTestVaultAllowance) || len(input) != 8+64+64 {
			return fail("unexpected eth_call input")
		}
		owner, token = "0x"+input[8+24:8+64], "0x"+input[len(input)-40:]
	default:
		return fail("unexpected method " + msg.Method)
	}
	switch {
	case batch && s.failInBatch[token]:
		return fail("read failed for " + token)
	case batch && s.nullInBatch[token]:
		resp["result"] = nil
		return resp
	case batch && s.emptyInBatch[token]:
		resp["result"] = "0x"
		return resp
	}
	balance, ok := s.balances[owner][token]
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

func (s *batchTestServer) recorded() ([][]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.requests...), append([]string(nil), s.params...)
}

func (s *batchTestServer) sizes() []int {
	requests, _ := s.recorded()
	out := make([]int, len(requests))
	for i, r := range requests {
		out[i] = len(r)
	}
	return out
}

func newBatchTestTokenManager(t *testing.T, server *batchTestServer) *TokenManager {
	t.Helper()
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client, err := ethclient.Dial(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	manager, err := NewTokenManager(db, "batch-test-", common.ETHAsset, 18, time.Second, testWhiteList, client, routerContractABI, erc20ContractABI)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

// fiveReads is the native token and ERC20s A and B of the first owner, then
// the native token and A of the second, all through one router.
func fiveReads() []BalanceRead {
	return []BalanceRead{
		{Addr: batchTestOwner, Token: NativeTokenAddr, Router: batchTestRouter},
		{Addr: batchTestOwner, Token: batchTestERC20A, Router: batchTestRouter},
		{Addr: batchTestOwner, Token: batchTestERC20B, Router: batchTestRouter},
		{Addr: batchTestOwner2, Token: NativeTokenAddr, Router: batchTestRouter},
		{Addr: batchTestOwner2, Token: batchTestERC20A, Router: batchTestRouter},
	}
}

func checkBalances(t *testing.T, got []*big.Int, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d balances, want %d", len(got), len(want))
	}
	for i, w := range want {
		switch {
		case w < 0 && got[i] != nil:
			t.Errorf("balance %d = %v, want unanswered (nil)", i, got[i])
		case w >= 0 && (got[i] == nil || got[i].Int64() != w):
			t.Errorf("balance %d = %v, want %d", i, got[i], w)
		}
	}
}

func TestBatchBalancesReadsEverythingInOneRequest(t *testing.T) {
	server := newBatchTestServer(t)
	manager := newBatchTestTokenManager(t, server)

	got := manager.BatchBalances(fiveReads(), big.NewInt(100), 500)

	checkBalances(t, got, 3, 5, 7, 13, 17)
	if sizes := server.sizes(); !reflect.DeepEqual(sizes, []int{5}) {
		t.Errorf("request sizes %v, want one request of 5", sizes)
	}
	_, params := server.recorded()
	for _, p := range params {
		if !strings.HasSuffix(p, `,"0x64"]`) {
			t.Errorf("read not pinned to height 100: %s", p)
		}
	}
}

func TestBatchBalancesSplitsAtTheBatchSize(t *testing.T) {
	server := newBatchTestServer(t)
	manager := newBatchTestTokenManager(t, server)

	got := manager.BatchBalances(fiveReads(), big.NewInt(100), 2)

	// The fifth read alone is no batch: it is left for the caller to read.
	checkBalances(t, got, 3, 5, 7, 13, -1)
	if sizes := server.sizes(); !reflect.DeepEqual(sizes, []int{2, 2}) {
		t.Errorf("request sizes %v, want [2 2]", sizes)
	}
}

func TestBatchBalancesWithoutBatchSizeSendsNothing(t *testing.T) {
	for _, size := range []int{0, 1} {
		server := newBatchTestServer(t)
		manager := newBatchTestTokenManager(t, server)

		got := manager.BatchBalances(fiveReads(), big.NewInt(100), size)

		checkBalances(t, got, -1, -1, -1, -1, -1)
		if sizes := server.sizes(); len(sizes) != 0 {
			t.Errorf("batch size %d: requests %v, want none", size, sizes)
		}
	}
}

func TestBatchBalancesLeavesARefusedBatchUnanswered(t *testing.T) {
	server := newBatchTestServer(t)
	server.rejectBatches = true
	manager := newBatchTestTokenManager(t, server)

	got := manager.BatchBalances(fiveReads(), big.NewInt(100), 500)

	checkBalances(t, got, -1, -1, -1, -1, -1)
	if sizes := server.sizes(); !reflect.DeepEqual(sizes, []int{5}) {
		t.Errorf("request sizes %v, want the one refused batch", sizes)
	}
}

func TestBatchBalancesNeverTakesAFailedOrEmptyAnswerAsZero(t *testing.T) {
	server := newBatchTestServer(t)
	server.failInBatch[batchTestERC20A] = true
	server.nullInBatch[NativeTokenAddr] = true
	server.emptyInBatch[batchTestERC20B] = true
	manager := newBatchTestTokenManager(t, server)

	got := manager.BatchBalances(fiveReads(), big.NewInt(100), 500)

	checkBalances(t, got, -1, -1, -1, -1, -1)
}

func TestBatchBalancesNullERC20ResultIsUnanswered(t *testing.T) {
	server := newBatchTestServer(t)
	server.nullInBatch[batchTestERC20B] = true
	manager := newBatchTestTokenManager(t, server)

	got := manager.BatchBalances(fiveReads(), big.NewInt(100), 500)

	checkBalances(t, got, 3, 5, -1, 13, 17)
}

// Batched reads must ask for exactly what GetBalance asks for through
// ethclient, or batching and non-batching nodes could report different
// solvency balances for the same height.
func TestBatchBalancesSendsWhatGetBalanceSends(t *testing.T) {
	for _, height := range []*big.Int{nil, big.NewInt(100), big.NewInt(-1)} {
		server := newBatchTestServer(t)
		manager := newBatchTestTokenManager(t, server)
		// Plus a token read without a router, which GetBalance sends to the
		// zero address rather than refusing.
		reads := append(fiveReads(), BalanceRead{Addr: batchTestOwner, Token: batchTestERC20A})

		for _, r := range reads {
			if _, err := manager.GetBalance(r.Addr, r.Token, height, r.Router); err != nil {
				t.Fatalf("height %v: GetBalance: %v", height, err)
			}
		}
		_, single := server.recorded()
		got := manager.BatchBalances(reads, height, 500)
		_, all := server.recorded()

		if !reflect.DeepEqual(all[len(single):], single) {
			t.Errorf("height %v: batch params\n%v\nwant\n%v", height, all[len(single):], single)
		}
		checkBalances(t, got, 3, 5, 7, 13, 17, 5)
	}
}

func TestToBlockNumArg(t *testing.T) {
	for _, tc := range []struct {
		height *big.Int
		want   string
	}{
		{nil, "latest"},
		{big.NewInt(0), "0x0"},
		{big.NewInt(100), "0x64"},
		{big.NewInt(-1), "pending"},
		{big.NewInt(-2), "latest"},
		{big.NewInt(-3), "finalized"},
		{big.NewInt(-4), "safe"},
		{new(big.Int).Lsh(big.NewInt(-1), 70), "<invalid -1180591620717411303424>"},
	} {
		if got := toBlockNumArg(tc.height); got != tc.want {
			t.Errorf("toBlockNumArg(%v) = %q, want %q", tc.height, got, tc.want)
		}
	}
}
