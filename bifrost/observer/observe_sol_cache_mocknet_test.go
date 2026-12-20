//go:build mocknet

package observer

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/thorchain/thornode/v3/bifrost/blockscanner"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/solana"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/ebifrost"
)

func TestObservedSOLReceiptReplay(t *testing.T) {
	observer, _, cleanup := newPersistenceCallbackObserver(t)
	defer cleanup()
	gossip, _, _, _, _, _ := setupTestGossip(t)
	gossip.SetObserverHandleObservedTxCommitted(observer)

	path := t.TempDir()
	var cache *signercache.CacheManager
	open := func() *blockscanner.BlockScannerStorageSolana {
		t.Helper()
		storage, err := blockscanner.NewBlockScannerStorageSolana(path, config.LevelDBOptions{})
		require.NoError(t, err)
		cache, err = signercache.NewSignerCacheManager(storage.GetInternalDb())
		require.NoError(t, err)
		observer.chains[common.SOLChain] = solana.NewSOLClientForCacheTest(cache)
		return storage
	}
	storage := open()
	autoKey, tx := addSOLObserverCommitDeck(t, observer, true)
	scannerKey, _ := addSOLObserverCommitDeck(t, observer, false)
	inHash, err := common.NewTxID(strings.TrimPrefix(tx.Tx.Memo, "OUT:"))
	require.NoError(t, err)
	out := types.TxOutItem{
		Chain: common.SOLChain, ToAddress: tx.Tx.ToAddress, Coins: tx.Tx.Coins,
		Memo: tx.Tx.Memo, InHash: inHash, VaultPubKeyEddsa: "vault",
	}

	// Sign locally and simulate the commit notification with our attestation.
	commit := func(auto bool) {
		t.Helper()
		require.NoError(t, gossip.AttestObservedTx(t.Context(), &tx, false, auto))
		state := gossip.observedTxs[observedTxKey(tx, false, auto)]
		require.NotNil(t, state)
		q := common.QuorumTx{
			ObsTx: tx, AllowFutureObservation: auto, Attestations: state.VerifiedAttestationsCopy(),
		}
		require.Len(t, q.Attestations, 1)
		payload, marshalErr := q.Marshal()
		require.NoError(t, marshalErr)
		gossip.handleQuorumTxCommitted(&ebifrost.EventNotification{Payload: payload})
	}

	commit(true)
	require.NotContains(t, observer.onDeck, autoKey)
	require.Contains(t, observer.onDeck, scannerKey)
	sig, ok := cache.GetSignedTxHash(out.CacheHash())
	require.True(t, ok)
	require.Equal(t, tx.Tx.ID.String(), sig)

	// Failed promotion must leave the scanner deck available for re-attestation.
	require.NoError(t, storage.GetInternalDb().SetReadOnly())
	commit(false)
	require.Contains(t, observer.onDeck, scannerKey)
	require.NoError(t, storage.Close())
	clear(observer.onDeck)
	require.NoError(t, observer.restoreDeck())
	require.Len(t, observer.onDeck, 1)
	require.Contains(t, observer.onDeck, scannerKey)

	// Expire the committed gossip state without waiting for the real timer.
	key := observedTxKey(tx, false, false)
	state := gossip.observedTxs[key]
	require.False(t, state.lastCommittedAttestation.IsZero())
	state.lastCommittedAttestation = time.Now().Add(-2 * gossip.config.LateObserveTimeout)
	gossip.reconcileObservedTx(t.Context(), key)
	require.NotContains(t, gossip.observedTxs, key)
	storage = open()
	commit(false)
	require.Empty(t, observer.onDeck)
	persisted, err := observer.storage.GetOnDeckTxs()
	require.NoError(t, err)
	require.Empty(t, persisted)
	require.NoError(t, storage.Close())

	storage = open()
	defer storage.Close()
	require.True(t, cache.HasSigned(out.CacheHash()))
	_, ok = cache.GetSignedTxHash(out.CacheHash())
	require.False(t, ok)
	raw, _, _, err := observer.chains[common.SOLChain].SignTx(out, tx.BlockHeight)
	require.NoError(t, err)
	require.Nil(t, raw)
}
