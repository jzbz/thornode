package solana

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"sync/atomic"

	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/solana/rpc"
	"gitlab.com/thorchain/thornode/v3/bifrost/pubkeymanager"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
)

// staleUntilServer models an RPC that cannot resolve the `until` cursor (the cursor
// signature has aged out of its local ledger) and, instead of returning [], answers
// getSignaturesForAddress with history OLDER than the cursor. The first page is
// `page`; any request carrying `before` gets []. See staleUntilOpts for the other
// methods.
type staleUntilServer struct {
	*httptest.Server
	sigCalls    atomic.Int32
	txCalls     atomic.Int32
	statusCalls atomic.Int32
	fetchedMu   sync.Mutex
	fetched     []string
}

// staleUntilOpts sets how the server answers. getTransaction returns a valid inbound
// transfer to testVault for a signature in valid, and otherwise a failed (meta.err)
// transaction at slot 1, or at txSlot[sig] when set, which the scan treats as a no-op;
// with failGetTx set it returns an RPC error instead. A signature in nullTx gets a null
// result, as from an RPC that doesn't have it. getSignatureStatuses reports statusSlot,
// or null when it is 0.
type staleUntilOpts struct {
	failGetTx  bool
	valid      map[string]bool
	nullTx     map[string]bool
	txSlot     map[string]uint64
	statusSlot uint64
}

func validTransferTx(sig string, slot uint64) string {
	return fmt.Sprintf(`{"slot":%d,"transaction":{"signatures":[%q],"message":{"accountKeys":["`, slot, sig) +
		testSender + `","` + testVault + `","` + testSystemProgram + `","` + testMemoProgram + `"],"instructions":[` +
		`{"programIdIndex":2,"accounts":[0,1],"data":"` + makeTransferData(1_000_000_000) + `"},` +
		`{"programIdIndex":3,"accounts":[0],"data":"` + makeMemoData("test:memo") + `"}` +
		`],"recentBlockhash":"bh"}},"meta":{"fee":5000,"preBalances":[100,200],"postBalances":[90,210],"status":{"Ok":null}}}`
}

func newStaleUntilServer(c *C, page []map[string]any, opts staleUntilOpts) *staleUntilServer {
	srv := &staleUntilServer{}
	slots := map[string]uint64{}
	for _, entry := range page {
		sig, _ := entry["signature"].(string)
		slot, _ := entry["slot"].(int)
		slots[sig] = uint64(slot)
	}
	pageJSON, err := json.Marshal(page)
	c.Assert(err, IsNil)
	srv.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var rpcReq struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &rpcReq)
		rw.Header().Set("Content-Type", "application/json")
		switch rpcReq.Method {
		case "getSignaturesForAddress":
			srv.sigCalls.Add(1)
			var opts map[string]any
			if len(rpcReq.Params) >= 2 {
				_ = json.Unmarshal(rpcReq.Params[1], &opts)
			}
			if _, ok := opts["before"]; ok {
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
				return
			}
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + string(pageJSON) + `}`))
		case "getTransaction":
			srv.txCalls.Add(1)
			var sig string
			if len(rpcReq.Params) >= 1 {
				_ = json.Unmarshal(rpcReq.Params[0], &sig)
			}
			srv.fetchedMu.Lock()
			srv.fetched = append(srv.fetched, sig)
			srv.fetchedMu.Unlock()
			if opts.valid[sig] {
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + validTransferTx(sig, slots[sig]) + `}`))
				return
			}
			if opts.nullTx[sig] {
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
				return
			}
			if opts.failGetTx {
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"upstream temporarily unavailable; safe to retry"}}`))
				return
			}
			txSlot := uint64(1)
			if slot, ok := opts.txSlot[sig]; ok {
				txSlot = slot
			}
			_, _ = fmt.Fprintf(rw, `{"jsonrpc":"2.0","id":1,"result":{"slot":%d,"transaction":{"signatures":[%q],`+
				`"message":{"accountKeys":["a"],"instructions":[],"recentBlockhash":"bh"}},`+
				`"meta":{"fee":5000,"err":"InstructionError","preBalances":[100],"postBalances":[90],"status":{"Ok":null}}}}`, txSlot, sig)
		case "getSignatureStatuses":
			srv.statusCalls.Add(1)
			if opts.statusSlot == 0 {
				_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":1},"value":[null]}}`))
				return
			}
			_, _ = fmt.Fprintf(rw, `{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":1},"value":[{"slot":%d,"confirmations":null,"err":null,"confirmationStatus":"finalized"}]}}`, opts.statusSlot)
		default:
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		}
	}))
	return srv
}

func (srv *staleUntilServer) fetchedSigs() []string {
	srv.fetchedMu.Lock()
	defer srv.fetchedMu.Unlock()
	return append([]string(nil), srv.fetched...)
}

type scanVaultResult struct {
	healthy    bool
	ok         bool
	txCount    int
	lastSig    string
	lastSlot   uint64
	cursorSlot uint64
}

func runScanVault(scanner *SOLScanner, cursor string, cursorSlot uint64) scanVaultResult {
	var wg sync.WaitGroup
	wg.Add(1)
	healthy := true
	txCounts := make([]int, 1)
	okQ := make([]bool, 1)
	sigs := make([]string, 1)
	slots := make([]uint64, 1)
	cursorSlots := []uint64{cursorSlot}
	scanner.scanVault("testvault", 0, cursor, cursorSlots, 0, func() { healthy = false },
		txCounts, okQ, sigs, slots, &wg)
	wg.Wait()
	return scanVaultResult{
		healthy: healthy, ok: okQ[0], txCount: txCounts[0], lastSig: sigs[0], lastSlot: slots[0],
		cursorSlot: cursorSlots[0],
	}
}

// An RPC that ignores an unresolvable until-cursor returns only signatures older
// than the cursor. None of them may be fetched: they were observed before the
// cursor was set, and on a non-archival RPC getTransaction fails for them, which
// would fail every scan pass forever. The pass must stay healthy and must not move
// the cursor.
func (s *BackfillSuite) TestScanVaultDropsSigsOlderThanCursorSlot(c *C) {
	srv := newStaleUntilServer(c, []map[string]any{
		{"signature": "old1", "slot": 900},
		{"signature": "old2", "slot": 800},
	}, staleUntilOpts{failGetTx: true})
	defer srv.Close()
	scanner, _ := s.newScannerWithServer(c, srv.URL)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain

	r := runScanVault(scanner, "cursorsig", 1000)

	c.Check(srv.txCalls.Load(), Equals, int32(0))
	c.Check(r.healthy, Equals, true)
	c.Check(r.ok, Equals, true)
	c.Check(r.txCount, Equals, 0)
	c.Check(r.lastSig, Equals, "") // caller keeps the existing cursor
}

// Signatures at or above the cursor's slot are still observed (a newer signature can
// share the cursor's slot), the walk stops at the first older one without paging
// further, and the new cursor is the newest kept signature with its slot.
func (s *BackfillSuite) TestScanVaultStopsAtCursorSlot(c *C) {
	page := []map[string]any{
		{"signature": "new1", "slot": 1100},
		{"signature": "sameSlot", "slot": 1000},
		{"signature": "cursorsig", "slot": 1000},
	}
	// Fill a full page so that, without the bound, the scanner would page on.
	for i := len(page); i < transactionQueryLimit; i++ {
		page = append(page, map[string]any{"signature": fmt.Sprintf("old%d", i), "slot": 900})
	}
	srv := newStaleUntilServer(c, page, staleUntilOpts{})
	defer srv.Close()
	scanner, _ := s.newScannerWithServer(c, srv.URL)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain

	r := runScanVault(scanner, "cursorsig", 1000)

	c.Check(srv.sigCalls.Load(), Equals, int32(1))
	fetched := srv.fetchedSigs()
	c.Check(len(fetched), Equals, 2, Commentf("fetched: %v", fetched))
	for _, sig := range fetched {
		c.Check(sig == "new1" || sig == "sameSlot", Equals, true, Commentf("unexpected fetch %s", sig))
	}
	c.Check(r.healthy, Equals, true)
	c.Check(r.ok, Equals, true)
	c.Check(r.txCount, Equals, 2)
	c.Check(r.lastSig, Equals, "new1")
	c.Check(r.lastSlot, Equals, uint64(1100))
}

// Without a recorded cursor slot (a cursor persisted before the slot was stored)
// that the RPC can't resolve either way, the walk is unbounded as before.
func (s *BackfillSuite) TestScanVaultUnknownCursorSlotUnbounded(c *C) {
	srv := newStaleUntilServer(c, []map[string]any{
		{"signature": "old1", "slot": 900},
		{"signature": "old2", "slot": 800},
	}, staleUntilOpts{nullTx: map[string]bool{"cursorsig": true}})
	defer srv.Close()
	scanner, _ := s.newScannerWithServer(c, srv.URL)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain

	r := runScanVault(scanner, "cursorsig", 0)

	c.Check(srv.statusCalls.Load(), Equals, int32(1)) // tried to resolve it, the RPC didn't know
	c.Check(r.cursorSlot, Equals, uint64(0))
	fetched := srv.fetchedSigs() // the cursor lookup, then both older sigs in either order
	c.Assert(fetched, HasLen, 3)
	c.Check(fetched[0], Equals, "cursorsig")
	older := fetched[1:]
	sort.Strings(older)
	c.Check(older, DeepEquals, []string{"old1", "old2"})
	c.Check(r.ok, Equals, true)
	c.Check(r.txCount, Equals, 2)
	c.Check(r.lastSig, Equals, "old1")
	c.Check(r.lastSlot, Equals, uint64(900))
}

// If the RPC returns the cursor signature itself, it has ignored `until`; the walk
// ends there even when the cursor's slot is unknown, so the walk fetches neither the
// cursor nor anything older.
func (s *BackfillSuite) TestScanVaultStopsAtCursorSignature(c *C) {
	srv := newStaleUntilServer(c, []map[string]any{
		{"signature": "new1", "slot": 1100},
		{"signature": "cursorsig", "slot": 1000},
		{"signature": "old1", "slot": 900},
	}, staleUntilOpts{nullTx: map[string]bool{"cursorsig": true}}) // slot unresolvable
	defer srv.Close()
	scanner, _ := s.newScannerWithServer(c, srv.URL)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain

	r := runScanVault(scanner, "cursorsig", 0)

	// The cursor is looked up once for its slot (unresolved); the walk fetches new1 only.
	c.Check(srv.fetchedSigs(), DeepEquals, []string{"cursorsig", "new1"})
	c.Check(r.cursorSlot, Equals, uint64(0))
	c.Check(r.ok, Equals, true)
	c.Check(r.txCount, Equals, 1)
	c.Check(r.lastSig, Equals, "new1")
	c.Check(r.lastSlot, Equals, uint64(1100))
}

// A cursor stored before its slot was recorded has no bound. Its slot is resolved
// from the RPC's signature history, which bounds the walk in the same pass.
func (s *BackfillSuite) TestScanVaultResolvesUnknownCursorSlot(c *C) {
	srv := newStaleUntilServer(c, []map[string]any{
		{"signature": "old1", "slot": 900},
		{"signature": "old2", "slot": 800},
	}, staleUntilOpts{failGetTx: true, statusSlot: 1000})
	defer srv.Close()
	scanner, _ := s.newScannerWithServer(c, srv.URL)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain

	r := runScanVault(scanner, "cursorsig", 0)

	c.Check(srv.statusCalls.Load(), Equals, int32(1))
	c.Check(r.cursorSlot, Equals, uint64(1000))
	c.Check(srv.txCalls.Load(), Equals, int32(0))
	c.Check(r.healthy, Equals, true)
	c.Check(r.ok, Equals, true)
	c.Check(r.lastSig, Equals, "")
}

// Some RPCs answer getSignatureStatuses from their local ledger only, so an aged-out
// cursor reads as unknown there while getTransaction still serves it from archival
// history. Its slot then comes from getTransaction and bounds the same pass.
func (s *BackfillSuite) TestScanVaultResolvesCursorSlotFromTransaction(c *C) {
	srv := newStaleUntilServer(c, []map[string]any{
		{"signature": "old1", "slot": 900},
		{"signature": "old2", "slot": 800},
	}, staleUntilOpts{txSlot: map[string]uint64{"cursorsig": 1000}})
	defer srv.Close()
	scanner, _ := s.newScannerWithServer(c, srv.URL)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain

	r := runScanVault(scanner, "cursorsig", 0)

	c.Check(srv.statusCalls.Load(), Equals, int32(1))
	c.Check(r.cursorSlot, Equals, uint64(1000))
	c.Check(srv.fetchedSigs(), DeepEquals, []string{"cursorsig"}) // the lookup only
	c.Check(r.healthy, Equals, true)
	c.Check(r.ok, Equals, true)
	c.Check(r.txCount, Equals, 0)
	c.Check(r.lastSig, Equals, "")
}

func (s *BackfillSuite) newScannerWithStorage(c *C, serverURL string, storage *blockscanner.BlockScannerStorageSolana) *SOLScanner {
	scm, err := signercache.NewSignerCacheManager(storage.GetInternalDb())
	c.Assert(err, IsNil)
	pubKeyMgr, err := pubkeymanager.NewPubKeyManager(s.bridge, s.m)
	c.Assert(err, IsNil)
	cfg := getConfigForTest(serverURL)
	cfg.StartBlockHeight = 0 // follow the stored cursor from the first pass, as in production
	scanner, err := NewSOLScanner(make(chan struct{}), cfg, storage, s.bridge, s.m,
		rpc.NewSolRPC(serverURL, cfg.HTTPRequestTimeout), pubKeyMgr, scm)
	c.Assert(err, IsNil)
	scanner.globalTxsQueue = make(chan stypes.TxIn, 10)
	scanner.cfg.ChainID = common.SOLChain
	return scanner
}

// The cursor and its slot through scanVaults across an upgrade and restarts, each
// pass against an RPC that ignores the until-cursor and returns older history whose
// transactions it can no longer serve.
func (s *BackfillSuite) TestScanVaultsCursorLifecycle(c *C) {
	const vault = "testvault"
	storage, err := blockscanner.NewBlockScannerStorageSolana("", config.LevelDBOptions{})
	c.Assert(err, IsNil)
	defer storage.Close()
	stored := func() (string, uint64, uint64) {
		sig, scanSlot, err := storage.GetScanStatus(vault)
		c.Assert(err, IsNil)
		sigSlot, err := storage.GetLastSignatureSlot(vault)
		if err != nil {
			sigSlot = 0
		}
		return sig, scanSlot, sigSlot
	}
	older := []map[string]any{{"signature": "old1", "slot": 900}, {"signature": "old2", "slot": 800}}

	// 1. Upgrade: a cursor stored without its slot. The first pass resolves the slot,
	// so none of the older history is fetched, and records it with the cursor.
	c.Assert(storage.SetScanStatus(vault, "cursorsig", 5000), IsNil)
	srv := newStaleUntilServer(c, older, staleUntilOpts{failGetTx: true, statusSlot: 1000})
	scanner := s.newScannerWithStorage(c, srv.URL, storage)
	healthy, numTxs := scanner.scanVaults([]string{vault}, 6000)
	srv.Close()
	c.Check(healthy, Equals, true)
	c.Check(numTxs, Equals, 0)
	c.Check(srv.txCalls.Load(), Equals, int32(0))
	sig, scanSlot, sigSlot := stored()
	c.Check(sig, Equals, "cursorsig")
	c.Check(scanSlot, Equals, uint64(6000))
	c.Check(sigSlot, Equals, uint64(1000))

	// 2. Restart, then a new deposit arrives. The stored slot bounds the walk without
	// another lookup; the deposit is observed and becomes the cursor.
	page := append([]map[string]any{{"signature": "new1", "slot": 1100}}, older...)
	srv = newStaleUntilServer(c, page, staleUntilOpts{failGetTx: true, valid: map[string]bool{"new1": true}})
	scanner = s.newScannerWithStorage(c, srv.URL, storage)
	healthy, numTxs = scanner.scanVaults([]string{vault}, 7000)
	srv.Close()
	c.Check(healthy, Equals, true)
	c.Check(numTxs, Equals, 1)
	c.Check(srv.statusCalls.Load(), Equals, int32(0))
	c.Check(srv.fetchedSigs(), DeepEquals, []string{"new1"})
	c.Assert(scanner.globalTxsQueue, HasLen, 1)
	txIn := <-scanner.globalTxsQueue
	c.Assert(txIn.TxArray, HasLen, 1)
	c.Check(txIn.TxArray[0].Tx, Equals, "new1")
	sig, scanSlot, sigSlot = stored()
	c.Check(sig, Equals, "new1")
	c.Check(scanSlot, Equals, uint64(7000))
	c.Check(sigSlot, Equals, uint64(1100))

	// 3. Restart, then a newer transaction can't be fetched: the pass fails and both
	// the stored and the in-memory cursor stay where they were, so it is re-read.
	page = append([]map[string]any{{"signature": "new2", "slot": 1200}, {"signature": "new1", "slot": 1100}}, older...)
	srv = newStaleUntilServer(c, page, staleUntilOpts{failGetTx: true})
	scanner = s.newScannerWithStorage(c, srv.URL, storage)
	healthy, numTxs = scanner.scanVaults([]string{vault}, 8000)
	srv.Close()
	c.Check(healthy, Equals, false)
	c.Check(numTxs, Equals, 0)
	c.Check(srv.fetchedSigs(), DeepEquals, []string{"new2"})
	c.Check(scanner.globalTxsQueue, HasLen, 0)
	sig, scanSlot, sigSlot = stored()
	c.Check(sig, Equals, "new1")
	c.Check(scanSlot, Equals, uint64(7000))
	c.Check(sigSlot, Equals, uint64(1100))
	c.Check(scanner.vaultScanStatuses[vault], Equals, vaultScanStatus{lastSig: "new1", lastSlot: 7000, lastSigSlot: 1100})
}

func (s *BackfillSuite) TestBoundToCursor(c *C) {
	type sig struct {
		name string
		slot uint64
	}
	page := func(sigs ...sig) []rpc.SignaturesForAddressResult {
		out := make([]rpc.SignaturesForAddressResult, 0, len(sigs))
		for _, sg := range sigs {
			out = append(out, rpc.SignaturesForAddressResult{Signature: sg.name, Slot: sg.slot})
		}
		return out
	}
	names := func(res []rpc.SignaturesForAddressResult) []string {
		out := []string{}
		for _, r := range res {
			out = append(out, r.Signature)
		}
		return out
	}
	cases := []struct {
		name       string
		res        []rpc.SignaturesForAddressResult
		cursor     string
		cursorSlot uint64
		want       []string
		reached    bool
	}{
		{"no cursor: unbounded", page(sig{"a", 900}, sig{"b", 800}), "", 1000, []string{"a", "b"}, false},
		{"honoured until", page(sig{"a", 1200}, sig{"b", 1100}), "c", 1000, []string{"a", "b"}, false},
		{"all below cursor slot", page(sig{"a", 900}, sig{"b", 800}), "c", 1000, []string{}, true},
		{"same slot kept", page(sig{"a", 1100}, sig{"b", 1000}, sig{"x", 999}), "c", 1000, []string{"a", "b"}, true},
		{"cursor sig ends walk", page(sig{"a", 1100}, sig{"c", 1000}, sig{"d", 1000}), "c", 1000, []string{"a"}, true},
		{"unknown slot, cursor sig ends walk", page(sig{"a", 1100}, sig{"c", 1000}, sig{"d", 900}), "c", 0, []string{"a"}, true},
		{"unknown slot, no cursor sig: unbounded", page(sig{"a", 900}, sig{"b", 800}), "c", 0, []string{"a", "b"}, false},
	}
	for _, tc := range cases {
		got, reached := boundToCursor(tc.res, tc.cursor, tc.cursorSlot)
		c.Check(names(got), DeepEquals, tc.want, Commentf(tc.name))
		c.Check(reached, Equals, tc.reached, Commentf(tc.name))
	}
}
