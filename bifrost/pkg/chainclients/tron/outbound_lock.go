package tron

import (
	"sync"

	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/signercache"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient/types"
)

type tronOutboundLock struct {
	mu    sync.Mutex
	users int
	// Consumed by the matching broadcast. Never pass it to the next waiter.
	proof *signercache.ReplacementProof
}

// LockTxOut serializes the full sign-and-broadcast lifecycle by payment identity,
// including saved signed retries across different vaults. References include
// waiters, so entries can be removed after the last caller releases its lock.
func (c *TronClient) LockTxOut(tx types.TxOutItem) func() {
	key := tx.CacheHash()
	c.outboundLocksMu.Lock()
	if c.outboundLocks == nil {
		c.outboundLocks = make(map[string]*tronOutboundLock)
	}
	entry := c.outboundLocks[key]
	if entry == nil {
		entry = &tronOutboundLock{}
		c.outboundLocks[key] = entry
	}
	entry.users++
	c.outboundLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		c.swapReplacementProof(key, nil)
		entry.mu.Unlock()
		c.outboundLocksMu.Lock()
		entry.users--
		if entry.users == 0 {
			delete(c.outboundLocks, key)
		}
		c.outboundLocksMu.Unlock()
	}
}

func (c *TronClient) swapReplacementProof(key string, proof *signercache.ReplacementProof) *signercache.ReplacementProof {
	c.outboundLocksMu.Lock()
	defer c.outboundLocksMu.Unlock()
	if entry := c.outboundLocks[key]; entry != nil {
		prev := entry.proof
		entry.proof = proof
		return prev
	}
	return nil
}
