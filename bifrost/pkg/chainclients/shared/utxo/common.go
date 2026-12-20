package utxo

import (
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
)

// AsgardCache holds cached asgard addresses, their compressed secp256k1 pubkeys
// (lowercase hex), and the timestamp they were fetched.
type AsgardCache struct {
	Addresses []common.Address
	PubKeyHex map[string]struct{}
	FetchedAt time.Time
}

func getAsgardSnapshot(chain common.Chain, bridge thorclient.ThorchainBridge) ([]common.Address, map[string]struct{}, error) {
	vaults, err := bridge.GetAsgardPubKeys()
	if err != nil {
		return nil, nil, fmt.Errorf("fail to get asgards : %w", err)
	}

	newAddresses := make([]common.Address, 0)
	pubKeyHex := make(map[string]struct{})
	for _, v := range vaults {
		// we only care about secp256k1 keys
		if v.Algo != common.SigningAlgoSecp256k1 {
			continue
		}

		var addr common.Address
		addr, err = v.PubKey.GetAddress(chain)
		if err != nil || addr.IsEmpty() {
			continue
		}
		newAddresses = append(newAddresses, addr)

		if pk, pkErr := v.PubKey.Secp256K1(); pkErr == nil && pk != nil {
			if compressed := pk.SerializeCompressed(); len(compressed) == 33 {
				pubKeyHex[strings.ToLower(hex.EncodeToString(compressed))] = struct{}{}
			}
		}
	}
	return newAddresses, pubKeyHex, nil
}

func GetAsgardAddress(chain common.Chain, bridge thorclient.ThorchainBridge) ([]common.Address, error) {
	addresses, _, err := getAsgardSnapshot(chain, bridge)
	return addresses, err
}

// GetAsgardSnapshotCached returns the cached Asgard snapshot when fresh, otherwise
// refreshes from THORChain and preserves the last-known snapshot on error or an empty
// response. The fresh flag reports whether the returned snapshot was verified within
// ttl (false when refresh failed or returned no addresses).
func GetAsgardSnapshotCached(cache *atomic.Pointer[AsgardCache], chain common.Chain, bridge thorclient.ThorchainBridge, ttl time.Duration) (*AsgardCache, bool, error) {
	cached := cache.Load()
	if cached != nil && time.Since(cached.FetchedAt) < ttl {
		return cached, true, nil
	}

	newAddresses, pubKeyHex, err := getAsgardSnapshot(chain, bridge)
	if err != nil {
		return cached, false, err
	}

	if len(newAddresses) > 0 {
		snap := &AsgardCache{
			Addresses: newAddresses,
			PubKeyHex: pubKeyHex,
			FetchedAt: time.Now(),
		}
		cache.Store(snap)
		return snap, true, nil
	}

	return cached, false, nil
}

// GetAsgardAddressCached returns asgard addresses from a per-client cache when fresh,
// otherwise refreshes the cache from THORChain and preserves last-known addresses when
// refresh fails or returns an empty set.
//
// When refresh fails and stale cache exists, cached addresses are returned together with
// the refresh error so callers can decide whether/how to surface it.
func GetAsgardAddressCached(cache *atomic.Pointer[AsgardCache], chain common.Chain, bridge thorclient.ThorchainBridge, ttl time.Duration) ([]common.Address, error) {
	snap, _, err := GetAsgardSnapshotCached(cache, chain, bridge, ttl)
	if err != nil {
		if snap != nil {
			return snap.Addresses, err
		}
		return nil, err
	}
	if snap != nil {
		return snap.Addresses, nil
	}
	return []common.Address{}, nil
}
