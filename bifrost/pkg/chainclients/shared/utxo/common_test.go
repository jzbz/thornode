package utxo

import (
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cometbft/cometbft/crypto/secp256k1"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
)

type AsgardCacheTestSuite struct{}

var _ = Suite(&AsgardCacheTestSuite{})

type mockAsgardBridge struct {
	thorclient.ThorchainBridge
	asgardPubKeys []thorclient.PubKeyContractAddressPair
	err           error
	calls         int
}

func (m *mockAsgardBridge) GetAsgardPubKeys() ([]thorclient.PubKeyContractAddressPair, error) {
	m.calls++
	if m.err != nil {
		return nil, m.err
	}
	return m.asgardPubKeys, nil
}

func makeAsgardPubKeyPair(c *C) thorclient.PubKeyContractAddressPair {
	pubKey, err := common.NewPubKeyFromCrypto(secp256k1.GenPrivKey().PubKey())
	c.Assert(err, IsNil)

	return thorclient.PubKeyContractAddressPair{
		PubKey: pubKey,
		Algo:   common.SigningAlgoSecp256k1,
	}
}

func expectedAddress(c *C, pubKey common.PubKey, chain common.Chain) common.Address {
	addr, err := pubKey.GetAddress(chain)
	c.Assert(err, IsNil)
	return addr
}

// Fresh cache entries should be returned without calling the bridge.
func (s *AsgardCacheTestSuite) TestGetAsgardAddressCachedFreshHit(c *C) {
	chain := common.BTCChain
	pair := makeAsgardPubKeyPair(c)
	cachedAddresses := []common.Address{expectedAddress(c, pair.PubKey, chain)}

	var cache atomic.Pointer[AsgardCache]
	cache.Store(&AsgardCache{
		Addresses: cachedAddresses,
		FetchedAt: time.Now(),
	})

	bridge := &mockAsgardBridge{}
	addresses, err := GetAsgardAddressCached(&cache, chain, bridge, time.Second)

	c.Assert(err, IsNil)
	c.Assert(addresses, DeepEquals, cachedAddresses)
	c.Assert(bridge.calls, Equals, 0)
}

// A cache miss should refresh addresses from the bridge and store them.
func (s *AsgardCacheTestSuite) TestGetAsgardAddressCachedRefreshSuccess(c *C) {
	chain := common.BTCChain
	pair := makeAsgardPubKeyPair(c)
	refreshedAddresses := []common.Address{expectedAddress(c, pair.PubKey, chain)}

	var cache atomic.Pointer[AsgardCache]
	bridge := &mockAsgardBridge{
		asgardPubKeys: []thorclient.PubKeyContractAddressPair{pair},
	}

	addresses, err := GetAsgardAddressCached(&cache, chain, bridge, time.Second)

	c.Assert(err, IsNil)
	c.Assert(addresses, DeepEquals, refreshedAddresses)
	c.Assert(bridge.calls, Equals, 1)
	c.Assert(cache.Load(), NotNil)
	c.Assert(cache.Load().Addresses, DeepEquals, refreshedAddresses)
}

// When refresh fails, stale cached addresses should still be returned.
func (s *AsgardCacheTestSuite) TestGetAsgardAddressCachedRefreshErrorWithStaleCache(c *C) {
	chain := common.BTCChain
	pair := makeAsgardPubKeyPair(c)
	staleAddresses := []common.Address{expectedAddress(c, pair.PubKey, chain)}
	expectedErr := errors.New("bridge unavailable")

	var cache atomic.Pointer[AsgardCache]
	cache.Store(&AsgardCache{
		Addresses: staleAddresses,
		FetchedAt: time.Now().Add(-2 * time.Second),
	})

	bridge := &mockAsgardBridge{err: expectedErr}
	addresses, err := GetAsgardAddressCached(&cache, chain, bridge, time.Second)

	c.Assert(errors.Is(err, expectedErr), Equals, true)
	c.Assert(addresses, DeepEquals, staleAddresses)
	c.Assert(bridge.calls, Equals, 1)
}

// A refresh failure without cached data should be returned to the caller.
func (s *AsgardCacheTestSuite) TestGetAsgardAddressCachedRefreshErrorWithoutCache(c *C) {
	expectedErr := errors.New("bridge unavailable")

	var cache atomic.Pointer[AsgardCache]
	bridge := &mockAsgardBridge{err: expectedErr}
	addresses, err := GetAsgardAddressCached(&cache, common.BTCChain, bridge, time.Second)

	c.Assert(errors.Is(err, expectedErr), Equals, true)
	c.Assert(addresses, IsNil)
	c.Assert(bridge.calls, Equals, 1)
}

// An empty refresh result should keep returning stale cached addresses.
func (s *AsgardCacheTestSuite) TestGetAsgardAddressCachedEmptyRefreshWithStaleCache(c *C) {
	chain := common.BTCChain
	pair := makeAsgardPubKeyPair(c)
	staleAddresses := []common.Address{expectedAddress(c, pair.PubKey, chain)}

	var cache atomic.Pointer[AsgardCache]
	cache.Store(&AsgardCache{
		Addresses: staleAddresses,
		FetchedAt: time.Now().Add(-2 * time.Second),
	})

	bridge := &mockAsgardBridge{}
	addresses, err := GetAsgardAddressCached(&cache, chain, bridge, time.Second)

	c.Assert(err, IsNil)
	c.Assert(addresses, DeepEquals, staleAddresses)
	c.Assert(bridge.calls, Equals, 1)
}

// An empty refresh without cached data should return an empty slice.
func (s *AsgardCacheTestSuite) TestGetAsgardAddressCachedEmptyRefreshWithoutCache(c *C) {
	var cache atomic.Pointer[AsgardCache]
	bridge := &mockAsgardBridge{}

	addresses, err := GetAsgardAddressCached(&cache, common.BTCChain, bridge, time.Second)

	c.Assert(err, IsNil)
	c.Assert(addresses, HasLen, 0)
	c.Assert(bridge.calls, Equals, 1)
	c.Assert(cache.Load(), IsNil)
}

func (s *AsgardCacheTestSuite) TestGetAsgardSnapshotCachedFreshness(c *C) {
	chain := common.BTCChain
	pair := makeAsgardPubKeyPair(c)
	addr := expectedAddress(c, pair.PubKey, chain)
	pk, err := pair.PubKey.Secp256K1()
	c.Assert(err, IsNil)
	wantPubHex := strings.ToLower(hex.EncodeToString(pk.SerializeCompressed()))
	c.Assert(len(wantPubHex), Equals, 66)

	var cache atomic.Pointer[AsgardCache]
	bridge := &mockAsgardBridge{
		asgardPubKeys: []thorclient.PubKeyContractAddressPair{
			pair,
			// Non-secp256k1 and invalid pubkey entries must not panic or drop valid vaults.
			{PubKey: common.PubKey("not-a-valid-pubkey"), Algo: common.SigningAlgoSecp256k1},
			{PubKey: common.EmptyPubKey, Algo: common.SigningAlgoSecp256k1},
			{PubKey: pair.PubKey, Algo: common.SigningAlgoEd25519},
		},
	}

	// Cold refresh populates addresses and compressed pubkey set with fresh=true.
	snap, fresh, err := GetAsgardSnapshotCached(&cache, chain, bridge, time.Second)
	c.Assert(err, IsNil)
	c.Assert(fresh, Equals, true)
	c.Assert(snap, NotNil)
	c.Assert(snap.Addresses, DeepEquals, []common.Address{addr})
	_, hasPub := snap.PubKeyHex[wantPubHex]
	c.Assert(hasPub, Equals, true)
	c.Assert(bridge.calls, Equals, 1)

	// Fresh cache hit returns same snapshot without calling bridge.
	hitSnap, fresh, err := GetAsgardSnapshotCached(&cache, chain, bridge, time.Second)
	c.Assert(err, IsNil)
	c.Assert(fresh, Equals, true)
	c.Assert(hitSnap, Equals, snap)
	c.Assert(bridge.calls, Equals, 1)

	// Expired refresh with identical vault set still succeeds with fresh=true and replaces snapshot.
	cache.Store(&AsgardCache{
		Addresses: snap.Addresses,
		PubKeyHex: snap.PubKeyHex,
		FetchedAt: time.Now().Add(-2 * time.Second),
	})
	refreshedSnap, fresh, err := GetAsgardSnapshotCached(&cache, chain, bridge, time.Second)
	c.Assert(err, IsNil)
	c.Assert(fresh, Equals, true)
	c.Assert(refreshedSnap, NotNil)
	c.Assert(refreshedSnap.Addresses, DeepEquals, []common.Address{addr})
	c.Assert(bridge.calls, Equals, 2)

	// Failed refresh with stale cache returns stale snapshot with fresh=false and error.
	cache.Store(&AsgardCache{
		Addresses: refreshedSnap.Addresses,
		PubKeyHex: refreshedSnap.PubKeyHex,
		FetchedAt: time.Now().Add(-2 * time.Second),
	})
	bridge.err = errors.New("bridge unavailable")
	staleSnap, fresh, err := GetAsgardSnapshotCached(&cache, chain, bridge, time.Second)
	c.Assert(err, NotNil)
	c.Assert(fresh, Equals, false)
	c.Assert(staleSnap, NotNil)
	c.Assert(staleSnap.Addresses, DeepEquals, []common.Address{addr})

	// Empty refresh with stale cache returns stale snapshot with fresh=false and nil error.
	bridge.err = nil
	bridge.asgardPubKeys = nil
	staleEmptySnap, fresh, err := GetAsgardSnapshotCached(&cache, chain, bridge, time.Second)
	c.Assert(err, IsNil)
	c.Assert(fresh, Equals, false)
	c.Assert(staleEmptySnap, NotNil)
	c.Assert(staleEmptySnap.Addresses, DeepEquals, []common.Address{addr})

	// Cold startup failure and empty response return nil snapshot with fresh=false.
	var coldCache atomic.Pointer[AsgardCache]
	bridge.err = errors.New("startup bridge error")
	nilSnap, fresh, err := GetAsgardSnapshotCached(&coldCache, chain, bridge, time.Second)
	c.Assert(err, NotNil)
	c.Assert(fresh, Equals, false)
	c.Assert(nilSnap, IsNil)

	bridge.err = nil
	nilSnap, fresh, err = GetAsgardSnapshotCached(&coldCache, chain, bridge, time.Second)
	c.Assert(err, IsNil)
	c.Assert(fresh, Equals, false)
	c.Assert(nilSnap, IsNil)
}
