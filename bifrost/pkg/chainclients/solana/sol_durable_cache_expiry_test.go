package solana

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"time"

	"github.com/mr-tron/base58"
	"github.com/syndtr/goleveldb/leveldb"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	stypes "gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	types2 "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// newExpiryReadableCache returns a signer cache and a reader for the expiry stored
// with a tx out item's entry, which the CacheManager does not expose. The key and
// value layout are the store's (signedCachePrefix, 8-byte big-endian Unix ms first).
func newExpiryReadableCache(c *C) (*signercache.CacheManager, func(hash string) int64) {
	storage, err := blockscanner.NewBlockScannerStorageSolana(c.MkDir(), config.LevelDBOptions{})
	c.Assert(err, IsNil)
	db := storage.GetInternalDb()
	mgr, err := signercache.NewSignerCacheManager(db)
	c.Assert(err, IsNil)
	return mgr, func(hash string) int64 {
		return storedSignerCacheExpiry(c, db, hash)
	}
}

func storedSignerCacheExpiry(c *C, db *leveldb.DB, hash string) int64 {
	value, err := db.Get([]byte("signed-v6-"+hash), nil)
	c.Assert(err, IsNil)
	c.Assert(len(value) >= 8, Equals, true)
	return int64(binary.BigEndian.Uint64(value[:8]))
}

// recordingSOLKeyManager records the message handed to keysign and returns err.
type recordingSOLKeyManager struct {
	mockSOLThorchainKeyManager
	msgs [][]byte
}

func (m *recordingSOLKeyManager) RemoteSign(msg []byte, _ common.SigningAlgo, _ string, _ int64) ([]byte, []byte, error) {
	m.msgs = append(m.msgs, append([]byte(nil), msg...))
	return nil, nil, m.err
}

func withoutSignerCacheOverride() func() {
	old := signerCacheExpiryOverride
	signerCacheExpiryOverride = 0
	return func() { signerCacheExpiryOverride = old }
}

// TestBroadcastTxDurableCapsCacheExpiry: a successful broadcast of a durable tx that
// carries the nonce committed at its keysign height is cached for at most
// durableSignerCacheExpiry, so the first re-issue after a dropped broadcast reaches
// the verify-and-re-sign path. Every other broadcast keeps the configured window.
func (s *SolTestSuite) TestBroadcastTxDurableCapsCacheExpiry(c *C) {
	defer withoutSignerCacheOverride()()
	target := testConsensusBlockTimeUnix - solFinalizationMarginSeconds
	f := newDurableFixture(c)
	other := f
	otherNonce, err := types2.GetRandomEd25519PubKey().GetAddress(common.SOLChain)
	c.Assert(err, IsNil)
	other.committed.Nonce = otherNonce.String()

	for _, tc := range []struct {
		name       string
		configured time.Duration
		raw        []byte
		bridgeErr  error
		noNonce    bool
		height     int64
		want       time.Duration
	}{
		{name: "durable, committed nonce", configured: 2 * time.Hour, raw: durableRawTx(c, f), height: keysignHeight, want: durableSignerCacheExpiry},
		{name: "durable, other nonce", configured: 2 * time.Hour, raw: durableRawTx(c, other), height: keysignHeight, want: 2 * time.Hour},
		{name: "committed nonce unreadable", configured: 2 * time.Hour, raw: durableRawTx(c, f), bridgeErr: errors.New("boom"), height: keysignHeight, want: 2 * time.Hour},
		{name: "vault without committed nonce", configured: 2 * time.Hour, raw: durableRawTx(c, f), noNonce: true, height: keysignHeight, want: 2 * time.Hour},
		{name: "no keysign height", configured: 2 * time.Hour, raw: durableRawTx(c, f), height: 0, want: 2 * time.Hour},
		{name: "configured window below the cap", configured: 20 * time.Second, raw: durableRawTx(c, f), height: keysignHeight, want: 20 * time.Second},
	} {
		_, server := newCountingSOLRPCServer(strandedHistoryScenario(target))
		bridge := &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: f.committed, err: tc.bridgeErr}
		if tc.noNonce {
			bridge.committed = thorclient.SolVaultNonce{}
		}
		cl := s.durableTestClient(c, bridge, server)
		cl.cfg.SignerCacheExpiry = tc.configured
		mgr, storedExpiry := newExpiryReadableCache(c)
		cl.signerCacheManager = mgr
		txOut := durableTestTx(c, f.vault)
		txOut.Height = tc.height

		before := time.Now()
		sig, err := cl.BroadcastTx(txOut, tc.raw)
		after := time.Now()
		c.Assert(err, IsNil, Commentf("%s", tc.name))
		c.Assert(sig, Equals, "broadcast-sig", Commentf("%s", tc.name))
		got := storedExpiry(txOut.CacheHash())
		c.Assert(got >= before.Add(tc.want).UnixMilli(), Equals, true, Commentf("%s", tc.name))
		c.Assert(got <= after.Add(tc.want).UnixMilli(), Equals, true, Commentf("%s", tc.name))
		server.Close()
	}
}

// TestSignTxReSignsExpiredDurableWithCommittedNonce: at a re-issue past the window,
// a durable outbound whose recorded broadcast is definitively absent clears the
// cache and is signed again with the SAME committed nonce (never a recent blockhash),
// so the new copy and the dropped one exclude each other on-chain. A recorded
// broadcast that the RPC reports landed is respected: no keysign.
func (s *SolTestSuite) TestSignTxReSignsExpiredDurableWithCommittedNonce(c *C) {
	target := testConsensusBlockTimeUnix - solFinalizationMarginSeconds
	f := newDurableFixture(c)
	nonceBytes, err := base58.Decode(f.committed.Nonce)
	c.Assert(err, IsNil)
	expired := time.Now().Add(-time.Minute).UnixMilli()

	// Dropped: getTransaction answers null, so the entry is cleared and SignTx
	// reaches keysign with a durable message carrying the committed nonce.
	dropped, srv := newCountingSOLRPCServer(strandedHistoryScenario(target))
	cl := s.durableTestClient(c, &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: f.committed}, srv)
	km := &recordingSOLKeyManager{mockSOLThorchainKeyManager: mockSOLThorchainKeyManager{err: errors.New("keysign reached")}}
	cl.tssKeyManager = km
	txOut := durableTestTx(c, f.vault)
	txOut.Height = keysignHeight
	c.Assert(cl.signerCacheManager.SetSignedWithExpiry(txOut.CacheHash(), txOut.CacheVault(common.SOLChain), "droppedsig", expired), IsNil)

	_, _, _, err = cl.SignTx(txOut, keysignHeight)
	c.Assert(err, ErrorMatches, ".*keysign reached.*")
	c.Assert(cl.signerCacheManager.HasSigned(txOut.CacheHash()), Equals, false)
	c.Assert(km.msgs, HasLen, 1)
	c.Assert(bytes.Contains(km.msgs[0], nonceBytes), Equals, true)
	c.Assert(dropped.count("getTransaction"), Equals, 1)
	srv.Close()

	// Landed (not yet observed): getTransaction finds it, so the cache is kept and
	// nothing is signed.
	server := newLandedSOLRPCServer(target)
	cl2 := s.durableTestClient(c, &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: f.committed}, server)
	km2 := &recordingSOLKeyManager{mockSOLThorchainKeyManager: mockSOLThorchainKeyManager{err: errors.New("keysign must not be reached")}}
	cl2.tssKeyManager = km2
	c.Assert(cl2.signerCacheManager.SetSignedWithExpiry(txOut.CacheHash(), txOut.CacheVault(common.SOLChain), "landedsig", expired), IsNil)

	result, _, _, err := cl2.SignTx(txOut, keysignHeight)
	c.Assert(err, IsNil)
	c.Assert(result, IsNil)
	c.Assert(km2.msgs, HasLen, 0)
	c.Assert(cl2.signerCacheManager.HasSigned(txOut.CacheHash()), Equals, true)
	server.Close()
}

// newLandedSOLRPCServer serves the counting mock RPC, except that getTransaction
// reports every signature landed.
func newLandedSOLRPCServer(target int64) *httptest.Server {
	mock := &countingSOLRPC{scenario: strandedHistoryScenario(target), calls: map[string]int{}}
	return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if bytes.Contains(body, []byte(`"getTransaction"`)) {
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"slot":5,"meta":{"err":null}}}`))
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		mock.serve(rw, req)
	}))
}

// observedOutbound constructs either the signer's pre-final automatic observation
// or the finalized scanner observation for txOut's broadcast signature.
func observedOutbound(txOut stypes.TxOutItem, sig string, signTime bool) stypes.TxInItem {
	return stypes.TxInItem{
		Tx:                   sig,
		To:                   txOut.ToAddress.String(),
		Coins:                txOut.Coins,
		Memo:                 txOut.Memo,
		ObservedVaultPubKey:  txOut.VaultPubKey,
		CommittedUnFinalised: signTime,
	}
}

// TestSignTimeObservedOutboundPreservesRecentBlockhashRecovery verifies both
// outcomes of an expired recent-blockhash receipt after the signer's own
// observation is committed. A definite RPC miss authorizes another signature;
// an ambiguous RPC error remains fail-closed and retains the receipt.
func (s *SolTestSuite) TestSignTimeObservedOutboundPreservesRecentBlockhashRecovery(c *C) {
	defer withoutSignerCacheOverride()()
	for _, tc := range []struct {
		name       string
		missing    bool
		rpcErr     bool
		wantRaw    bool
		wantCached bool
	}{
		{name: "dropped broadcast", wantRaw: true},
		{name: "dropped broadcast after receipt repair", missing: true, wantRaw: true},
		{name: "ambiguous RPC after receipt repair", missing: true, rpcErr: true, wantCached: true},
		{name: "ambiguous RPC error", rpcErr: true, wantCached: true},
	} {
		func() {
			rpc := &solCacheRPCServer{getTxReturnsErr: tc.rpcErr}
			server := newSolCacheRPCServer(c, rpc)
			defer server.Close()
			client, pub, pubkeyMgr := s.newSolCacheTestClient(c, server)
			defer func() { c.Assert(pubkeyMgr.Stop(), IsNil) }()

			txOut := newSolCacheTestTxOut(pub)
			txOut.InHash = "4D91ADAFA69765E7805B5FF2F3A0BA1DBE69E37A1CFCD20C48B99C528AA3EE87"
			sig := "sign-time-recent-sig"
			if tc.missing {
				// A zero window exercises verification immediately after repair.
				client.cfg.SignerCacheExpiry = 0
			} else {
				c.Assert(client.signerCacheManager.SetSignedWithExpiry(
					txOut.CacheHash(), txOut.CacheVault(common.SOLChain), sig,
					time.Now().Add(-time.Minute).UnixMilli(),
				), IsNil)
			}
			client.OnObservedTxIn(observedOutbound(txOut, sig, true), 1)
			recorded, ok := client.signerCacheManager.GetSignedTxHash(txOut.CacheHash())
			c.Assert(ok, Equals, true, Commentf("%s", tc.name))
			c.Assert(recorded, Equals, sig, Commentf("%s", tc.name))

			raw, _, _, err := client.SignTx(txOut, 1)
			c.Assert(err, IsNil, Commentf("%s", tc.name))
			c.Assert(len(raw) > 0, Equals, tc.wantRaw, Commentf("%s", tc.name))
			c.Assert(rpc.getTxCalls, Equals, 1, Commentf("%s", tc.name))
			c.Assert(client.signerCacheManager.HasSigned(txOut.CacheHash()), Equals, tc.wantCached, Commentf("%s", tc.name))
		}()
	}
}

func restartFinalizedSOLReceipt(c *C, client *SOLClient, txOut stypes.TxOutItem, sig, path string) *blockscanner.BlockScannerStorageSolana {
	storage, err := blockscanner.NewBlockScannerStorageSolana(path, config.LevelDBOptions{})
	c.Assert(err, IsNil)
	manager, err := signercache.NewSignerCacheManager(storage.GetInternalDb())
	c.Assert(err, IsNil)
	client.signerCacheManager = manager
	c.Assert(manager.SetSignedWithExpiry(
		txOut.CacheHash(), txOut.CacheVault(common.SOLChain), sig,
		time.Now().Add(-time.Minute).UnixMilli(),
	), IsNil)

	client.OnObservedTxIn(observedOutbound(txOut, sig, false), 1)
	signed, expired := manager.HasSignedWithExpiry(txOut.CacheHash())
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, false)
	_, ok := manager.GetSignedTxHash(txOut.CacheHash())
	c.Assert(ok, Equals, false)
	c.Assert(storage.Close(), IsNil)

	restarted, err := blockscanner.NewBlockScannerStorageSolana(path, config.LevelDBOptions{})
	c.Assert(err, IsNil)
	restartedManager, err := signercache.NewSignerCacheManager(restarted.GetInternalDb())
	c.Assert(err, IsNil)
	client.signerCacheManager = restartedManager
	signed, expired = restartedManager.HasSignedWithExpiry(txOut.CacheHash())
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, false)
	_, ok = restartedManager.GetSignedTxHash(txOut.CacheHash())
	c.Assert(ok, Equals, false)
	return restarted
}

// TestFinalizedObservedOutboundRequiresDurableCacheWrite verifies Observer's
// durable callback contract: a failed permanent receipt write is returned so
// Observer can retain and retry the finalized deck item.
func (s *SolTestSuite) TestFinalizedObservedOutboundRequiresDurableCacheWrite(c *C) {
	storage, err := blockscanner.NewBlockScannerStorageSolana(c.MkDir(), config.LevelDBOptions{})
	c.Assert(err, IsNil)
	manager, err := signercache.NewSignerCacheManager(storage.GetInternalDb())
	c.Assert(err, IsNil)
	client := &SOLClient{signerCacheManager: manager}
	txOut := newSolCacheTestTxOut(types2.GetRandomEd25519PubKey())
	txOut.InHash = "4D91ADAFA69765E7805B5FF2F3A0BA1DBE69E37A1CFCD20C48B99C528AA3EE87"
	sig := "finalized-write-failure-sig"
	c.Assert(manager.SetSignedWithExpiry(
		txOut.CacheHash(), txOut.CacheVault(common.SOLChain), sig,
		time.Now().Add(-time.Minute).UnixMilli(),
	), IsNil)
	c.Assert(storage.Close(), IsNil)

	err = client.OnObservedTxInDurable(observedOutbound(txOut, sig, false), 1)
	c.Assert(err, ErrorMatches, ".*fail to update signer cache.*")
}

// TestFinalizedObservedOutboundPersistsPermanentCacheAcrossRestart verifies that
// finalized scanner success terminalizes a matching expiring receipt. The
// permanent entry survives LevelDB restart and suppresses both recent-blockhash
// and durable-nonce signing without consulting later, missing RPC history.
func (s *SolTestSuite) TestFinalizedObservedOutboundPersistsPermanentCacheAcrossRestart(c *C) {
	// Recent-blockhash boundary: the configured RPC would answer result:null, but
	// a permanent finalized receipt must short-circuit before the lookup.
	rpc := &solCacheRPCServer{}
	recentServer := newSolCacheRPCServer(c, rpc)
	defer recentServer.Close()
	recent, pub, pubkeyMgr := s.newSolCacheTestClient(c, recentServer)
	defer func() { c.Assert(pubkeyMgr.Stop(), IsNil) }()
	recentTx := newSolCacheTestTxOut(pub)
	recentTx.InHash = "4D91ADAFA69765E7805B5FF2F3A0BA1DBE69E37A1CFCD20C48B99C528AA3EE87"
	recentStorage := restartFinalizedSOLReceipt(
		c, recent, recentTx, "finalized-recent-sig", filepath.Join(c.MkDir(), "recent"),
	)
	result, _, _, err := recent.SignTx(recentTx, 1)
	c.Assert(err, IsNil)
	c.Assert(result, IsNil)
	c.Assert(rpc.getTxCalls, Equals, 0)
	c.Assert(recentStorage.Close(), IsNil)

	// Durable-nonce boundary: the configured RPC also has no transaction history.
	// A cache regression would clear the receipt and reach durable keysign.
	target := testConsensusBlockTimeUnix - solFinalizationMarginSeconds
	durableRPC, durableServer := newCountingSOLRPCServer(strandedHistoryScenario(target))
	defer durableServer.Close()
	fixture := newDurableFixture(c)
	durable := s.durableTestClient(c, &committedNonceBridge{
		mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: fixture.committed,
	}, durableServer)
	durableKM := &recordingSOLKeyManager{mockSOLThorchainKeyManager: mockSOLThorchainKeyManager{err: errors.New("keysign must not be reached")}}
	durable.tssKeyManager = durableKM
	durableTx := durableTestTx(c, fixture.vault)
	durableTx.InHash = "E4A4E2F0B1C3D5A79B8C6D4E2F0A1B3C5D7E9F1A3B5C7D9E1F3A5B7C9D1E3F5A"
	durableTx.Memo = "OUT:" + durableTx.InHash.String()
	durableTx.Height = keysignHeight
	durableStorage := restartFinalizedSOLReceipt(
		c, durable, durableTx, "finalized-durable-sig", filepath.Join(c.MkDir(), "durable"),
	)
	result, _, _, err = durable.SignTx(durableTx, keysignHeight)
	c.Assert(err, IsNil)
	c.Assert(result, IsNil)
	c.Assert(durableKM.msgs, HasLen, 0)
	c.Assert(durableRPC.count("getTransaction"), Equals, 0)
	c.Assert(durableStorage.Close(), IsNil)
}

// TestObservedOutboundKeepsExpiringEntry: the committed auto-observation of a
// broadcast (OUT memo) arrives between the broadcast and the next re-issue. It must
// not turn the expiring entry into a permanent one, or SignTx skips every re-issue
// without checking the chain. Past the window, a dropped broadcast reaches keysign
// again with the committed nonce, and a landed one is still skipped. A late
// observation of an earlier attempt must also leave the current receipt alone.
func (s *SolTestSuite) TestObservedOutboundKeepsExpiringEntry(c *C) {
	defer withoutSignerCacheOverride()()
	target := testConsensusBlockTimeUnix - solFinalizationMarginSeconds
	f := newDurableFixture(c)
	nonceBytes, err := base58.Decode(f.committed.Nonce)
	c.Assert(err, IsNil)
	newOutbound := func() stypes.TxOutItem {
		txOut := durableTestTx(c, f.vault)
		txOut.InHash = "E4A4E2F0B1C3D5A79B8C6D4E2F0A1B3C5D7E9F1A3B5C7D9E1F3A5B7C9D1E3F5A"
		txOut.Memo = "OUT:" + txOut.InHash.String()
		txOut.Height = keysignHeight
		return txOut
	}
	// broadcastAndObserve broadcasts with a 1 ms window (below the cap, so it is
	// the stored window), runs the observation callback, then lets the window pass.
	broadcastAndObserve := func(cl *SOLClient, txOut stypes.TxOutItem) {
		cl.cfg.SignerCacheExpiry = time.Millisecond
		sig, bErr := cl.BroadcastTx(txOut, durableRawTx(c, f))
		c.Assert(bErr, IsNil)
		cl.OnObservedTxIn(observedOutbound(txOut, sig, true), 1)
		recorded, ok := cl.signerCacheManager.GetSignedTxHash(txOut.CacheHash())
		c.Assert(ok, Equals, true)
		c.Assert(recorded, Equals, sig)
		time.Sleep(5 * time.Millisecond)
	}

	// Dropped: getTransaction answers null, so the re-issue clears the entry and
	// reaches keysign with a durable message carrying the committed nonce.
	dropped, srv := newCountingSOLRPCServer(strandedHistoryScenario(target))
	cl := s.durableTestClient(c, &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: f.committed}, srv)
	km := &recordingSOLKeyManager{mockSOLThorchainKeyManager: mockSOLThorchainKeyManager{err: errors.New("keysign reached")}}
	cl.tssKeyManager = km
	txOut := newOutbound()
	broadcastAndObserve(cl, txOut)
	_, _, _, err = cl.SignTx(txOut, keysignHeight)
	c.Assert(err, ErrorMatches, ".*keysign reached.*")
	c.Assert(km.msgs, HasLen, 1)
	c.Assert(bytes.Contains(km.msgs[0], nonceBytes), Equals, true)
	c.Assert(dropped.count("getTransaction"), Equals, 1)
	srv.Close()

	// Landed: getTransaction finds the sig, so nothing is signed and the entry stays.
	server := newLandedSOLRPCServer(target)
	cl2 := s.durableTestClient(c, &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: f.committed}, server)
	km2 := &recordingSOLKeyManager{mockSOLThorchainKeyManager: mockSOLThorchainKeyManager{err: errors.New("keysign must not be reached")}}
	cl2.tssKeyManager = km2
	txOut2 := newOutbound()
	broadcastAndObserve(cl2, txOut2)
	result, _, _, err := cl2.SignTx(txOut2, keysignHeight)
	c.Assert(err, IsNil)
	c.Assert(result, IsNil)
	c.Assert(km2.msgs, HasLen, 0)
	c.Assert(cl2.signerCacheManager.HasSigned(txOut2.CacheHash()), Equals, true)
	server.Close()

	// The receipt is expired. A late observation must neither renew it nor
	// replace its signature, even if the earlier attempt used the same vault.
	late := observedOutbound(txOut2, "othersig", true)
	c.Assert(cl2.OnObservedTxInDurable(late, 1), IsNil)
	cache := cl2.signerCacheManager
	signed, expired := cache.HasSignedWithExpiry(txOut2.CacheHash())
	c.Assert(signed, Equals, true)
	c.Assert(expired, Equals, true)
	sig, ok := cache.GetSignedTxHash(txOut2.CacheHash())
	c.Assert(ok, Equals, true)
	c.Assert(sig, Equals, "broadcast-sig")
	c.Assert(cache.MayHaveSignedTx(late.Tx), Equals, false)

	// Finalization of the other signature does supersede the broadcast.
	c.Assert(cl2.OnObservedTxInDurable(observedOutbound(txOut2, late.Tx, false), 1), IsNil)
	// A later pre-final replay must preserve the permanent receipt and metadata.
	stale := observedOutbound(txOut2, "stale", true)
	c.Assert(cl2.OnObservedTxInDurable(stale, 1), IsNil)
	c.Assert(cache.HasSigned(txOut2.CacheHash()), Equals, true)
	_, ok = cache.GetSignedTxHash(txOut2.CacheHash())
	c.Assert(ok, Equals, false)
	owner, err := cache.GetTransactionHash(txOut2.CacheHash())
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, late.Tx)
	latest, err := cache.GetLatestRecordedTx(late.CacheVault(common.SOLChain))
	c.Assert(err, IsNil)
	c.Assert(latest, Equals, late.Tx)
	c.Assert(cache.MayHaveSignedTx(stale.Tx), Equals, false)
}

func (s *SolTestSuite) TestSignTimeRepairsMissingBroadcastReceipt(c *C) {
	defer withoutSignerCacheOverride()()
	f := newDurableFixture(c)
	rpc, srv := newCountingSOLRPCServer(strandedHistoryScenario(testConsensusBlockTimeUnix - solFinalizationMarginSeconds))
	defer srv.Close()
	cl := &SOLClient{
		bridge:    &committedNonceBridge{mockSOLThorchainBridge: &mockSOLThorchainBridge{}, committed: f.committed},
		rpcClient: newSolRPCForServer(srv),
	}
	cl.cfg.SignerCacheExpiry = 2 * time.Hour
	tx := newSolCacheTestTxOut(f.vault)
	tx.InHash = "4D91ADAFA69765E7805B5FF2F3A0BA1DBE69E37A1CFCD20C48B99C528AA3EE87"
	tx.Height = keysignHeight
	path := c.MkDir()
	open := func() *blockscanner.BlockScannerStorageSolana {
		storage, err := blockscanner.NewBlockScannerStorageSolana(path, config.LevelDBOptions{})
		c.Assert(err, IsNil)
		cl.signerCacheManager, err = signercache.NewSignerCacheManager(storage.GetInternalDb())
		c.Assert(err, IsNil)
		return storage
	}

	// The RPC accepts the broadcast while the cache cannot record it.
	storage := open()
	c.Assert(storage.GetInternalDb().SetReadOnly(), IsNil)
	sig, err := cl.BroadcastTx(tx, durableRawTx(c, f))
	c.Assert(err, IsNil)
	c.Assert(sig, Equals, "broadcast-sig")
	item := observedOutbound(tx, sig, true)
	err = cl.OnObservedTxInDurable(item, 1)
	c.Assert(errors.Is(err, leveldb.ErrReadOnly), Equals, true)
	c.Assert(storage.Close(), IsNil)
	err = cl.OnObservedTxInDurable(item, 1)
	c.Assert(err, ErrorMatches, ".*check signed receipt.*")
	c.Assert(errors.Is(err, leveldb.ErrClosed), Equals, true)

	// Retry after storage recovers. Without the signed bytes the callback
	// must use the configured window, even for this durable transaction.
	reopened := open()
	defer func() { c.Assert(reopened.Close(), IsNil) }()
	hash := tx.CacheHash()
	cache := cl.signerCacheManager
	c.Assert(cache.HasSigned(hash), Equals, false)
	before := time.Now()
	c.Assert(cl.OnObservedTxInDurable(item, 1), IsNil)
	after := time.Now()
	expiry := storedSignerCacheExpiry(c, reopened.GetInternalDb(), hash)
	c.Assert(expiry >= before.Add(cl.cfg.SignerCacheExpiry).UnixMilli(), Equals, true)
	c.Assert(expiry <= after.Add(cl.cfg.SignerCacheExpiry).UnixMilli(), Equals, true)
	recorded, ok := cache.GetSignedTxHash(hash)
	c.Assert(ok, Equals, true)
	c.Assert(recorded, Equals, sig)
	owner, err := cache.GetTransactionHash(hash)
	c.Assert(err, IsNil)
	c.Assert(owner, Equals, sig)
	_, err = cache.GetLatestRecordedTx(item.CacheVault(common.SOLChain))
	c.Assert(err, Equals, leveldb.ErrNotFound)
	raw, _, _, err := cl.SignTx(tx, keysignHeight)
	c.Assert(err, IsNil)
	c.Assert(raw, IsNil)
	c.Assert(rpc.count("getTransaction"), Equals, 0)
	cache.RemoveSigned(sig)
	c.Assert(cache.HasSigned(hash), Equals, false)
}

func (s *SolTestSuite) TestSignTimeReplayRacesNewReceipt(c *C) {
	tx := newSolCacheTestTxOut(types2.GetRandomEd25519PubKey())
	tx.InHash = "4D91ADAFA69765E7805B5FF2F3A0BA1DBE69E37A1CFCD20C48B99C528AA3EE87"
	for _, final := range []bool{false, true} {
		storage, err := blockscanner.NewBlockScannerStorageSolana(c.MkDir(), config.LevelDBOptions{})
		c.Assert(err, IsNil)
		cache, err := signercache.NewSignerCacheManager(storage.GetInternalDb())
		c.Assert(err, IsNil)
		client := &SOLClient{signerCacheManager: cache}
		start := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			<-start
			done <- client.OnObservedTxInDurable(observedOutbound(tx, "old", true), 1)
		}()
		close(start)
		if final {
			err = client.OnObservedTxInDurable(observedOutbound(tx, "new", false), 1)
		} else {
			err = cache.SetSignedWithExpiry(tx.CacheHash(), tx.CacheVault(common.SOLChain), "new", 1)
		}
		c.Assert(<-done, IsNil)
		c.Assert(err, IsNil)
		owner, err := cache.GetTransactionHash(tx.CacheHash())
		c.Assert(err, IsNil)
		c.Assert(owner, Equals, "new")
		signed, expired := cache.HasSignedWithExpiry(tx.CacheHash())
		c.Assert(signed, Equals, true)
		c.Assert(expired, Equals, !final)
		recorded, ok := cache.GetSignedTxHash(tx.CacheHash())
		c.Assert(ok, Equals, !final)
		if !final {
			c.Assert(recorded, Equals, "new")
		}
		c.Assert(storage.Close(), IsNil)
	}
}
