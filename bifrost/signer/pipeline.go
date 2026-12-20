package signer

import (
	"fmt"
	"sort"
	"sync"

	"github.com/rs/zerolog/log"
	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

////////////////////////////////////////////////////////////////////////////////////////
// Internal Types
////////////////////////////////////////////////////////////////////////////////////////

// vaultChain is a public key and chain used as a key for the vault/chain lock.
type vaultChain struct {
	Vault common.PubKey
	Chain common.Chain
}

type semaphore chan struct{}

// acquire will asynchronously acquire all available capacity from the semaphore.
func (s semaphore) acquire() int {
	count := 0
	for {
		select {
		case s <- struct{}{}:
			count++
		default:
			return count
		}
	}
}

// release will release the provided count to the semaphore.
func (s semaphore) release(count int) {
	for i := 0; i < count; i++ {
		<-s
	}
}

// pipelineSigner is the signer interface required for the pipeline.
type pipelineSigner interface {
	isStopped() bool
	storageList() []TxOutStoreItem
	canRepairCache(chain common.Chain) bool
	processTransaction(item TxOutStoreItem)
	signingHalted(chain common.Chain, height int64) (halted, known bool)
	signingClockAt(height int64) (signingClock, error)
	migrateWindowState(height int64) (enabled, known bool)
	dropStaleHalted(item TxOutStoreItem, height int64, clock signingClock, migrateWindow, migrateWindowKnown bool)
	importSavedSpentRefs(item TxOutStoreItem) bool
}

////////////////////////////////////////////////////////////////////////////////////////
// pipeline
////////////////////////////////////////////////////////////////////////////////////////

type pipeline struct {
	// concurrency is the number of concurrent signing routines to allow.
	concurrency int64

	// wg tracks in-flight signing routines so Wait establishes a happens-before
	// with their writes; polling len(chan) on the semaphores did not.
	wg sync.WaitGroup

	// vaultStatusConcurrency maps vault status to a semaphore for concurrent signings.
	vaultStatusConcurrency map[types.VaultStatus]semaphore

	// vaultChainLock maps a vault/chain combination to a lock. The lock is represented as
	// a channel instead of a mutex so we can check if it is taken without blocking.
	vaultChainLock map[vaultChain]chan struct{}

	// haltedChains records the chains a signing halt held back on the last pass,
	// so the halt is logged when it starts and ends rather than every second.
	haltedChains map[common.Chain]bool

	// pruneVersionUnknown records that the last halt prune could not read the
	// MIGRATE window gate, so the warning is logged once per outage. It is reset
	// on a pass with no halted item to prune, so an outage that outlives its
	// halt neither silences the warning nor logs a stale recovery at the next
	// halt.
	pruneVersionUnknown bool

	// haltRefsImported records the retained XMR items whose saved spent output
	// refs were imported durably during the current signing halt, so the
	// import-only path runs once per item per halt rather than every pass.
	haltRefsMu       sync.Mutex
	haltRefsImported map[common.Chain]map[string]struct{}

	// Only the scheduler updates these. Alternate first access to the
	// inactive budget and rotate pending submissions within their share.
	refundsFirst bool
	lastRepair   string
}

// newPipeline gives inactive refunds and pending submissions a shared
// budget of half the active concurrency, with a minimum of one slot.
func newPipeline(concurrency int64) (*pipeline, error) {
	log.Info().Int64("concurrency", concurrency).Msg("creating new signer pipeline")

	if concurrency < 1 {
		return nil, fmt.Errorf("concurrency must be greater than 0")
	}

	// grant inactive vaults half the concurrency of active/retiring vaults
	inactiveConcurrency := concurrency / 2
	if inactiveConcurrency < 1 {
		inactiveConcurrency = 1
	}

	return &pipeline{
		concurrency: concurrency,
		vaultStatusConcurrency: map[types.VaultStatus]semaphore{
			types.VaultStatus_ActiveVault:   make(semaphore, int(concurrency)),
			types.VaultStatus_RetiringVault: make(semaphore, int(concurrency)),
			types.VaultStatus_InactiveVault: make(semaphore, int(inactiveConcurrency)),
		},
		vaultChainLock: make(map[vaultChain]chan struct{}),
		haltedChains:   make(map[common.Chain]bool),

		haltRefsImported: make(map[common.Chain]map[string]struct{}),
	}, nil
}

// SpawnSiginings will fetch all transactions from the provided Signer's storage, and
// start signing routines for any transactions that have:
//  1. Sufficient capacity in the vault status semaphore for the source vault's status.
//  2. An available lock on the vault/chain combination (only 1 can run at a time).
//
// The signing routines will be spawned in a goroutine, and this function will not
// block on their completion. The spawned routines will release the corresponding vault
// status semaphore and vault/chain lock when they are complete.
func (p *pipeline) SpawnSignings(s pipelineSigner, bridge thorclient.ThorchainBridge) {
	// Snapshot the locked vault/chains before reading storage. Only this
	// function spawns routines and takes locks, so after this point a lane can
	// only be released. A routine persists its item (SignedTx, Round7Retry)
	// before releasing its lane, so every unlocked lane's items below are
	// current, and the halt prune cannot delete a record from a stale copy.
	lockedVaultChains := make(map[vaultChain]bool)
	for vc, lock := range p.vaultChainLock {
		if len(lock) > 0 {
			lockedVaultChains[vc] = true
		}
	}

	allItems := s.storageList()

	// gather all vault/chain combinations with an out item in retry
	retryItems := make(map[vaultChain][]TxOutStoreItem)
	repairs := make(map[string]bool)
	for _, item := range allItems {
		if item.PendingTxID != "" {
			repairs[item.TxOutItem.CacheHash()] = true
		}
		if item.PendingTxID != "" || item.Round7Retry || len(item.SignedTx) > 0 {
			vc := vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}
			retryItems[vc] = append(retryItems[vc], item)
		}
	}

	var itemsToSign, pending []TxOutStoreItem

	// add retry items to our items to sign
	for _, items := range retryItems {
		// Local repairs can drain even if another attempt is already pinned
		// in this vault. Process at most one per vault per pass as usual.
		repairing := false
		for _, item := range items {
			if item.PendingTxID != "" {
				// Keep the payment and vault reserved while the chain is
				// disabled, but leave the repair slot for a loaded client.
				repairing = true
				if s.canRepairCache(item.TxOutItem.Chain) {
					pending = append(pending, item)
				}
			}
		}
		if repairing {
			continue
		}
		// there should be no vault/chain with more than 1 item in retry
		if len(items) > 1 {
			for i := range items { // sanitize signed tx for log
				items[i].SignedTx = nil
			}
			log.Error().
				Interface("items", items).
				Msg("found multiple retry items for vault/chain")
		} else {
			itemsToSign = append(itemsToSign, items[0])
		}
	}

	// add all items from vault/chains with no items in retry
	for _, item := range allItems {
		vc := vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}
		if _, ok := retryItems[vc]; !ok {
			itemsToSign = append(itemsToSign, item)
		}
	}

	// sort deterministically so all nodes attempt the same outbound first
	sort.Slice(itemsToSign, func(i, j int) bool {
		if itemsToSign[i].Height != itemsToSign[j].Height {
			return itemsToSign[i].Height < itemsToSign[j].Height
		}
		return itemsToSign[i].Index < itemsToSign[j].Index
	})

	// get the available capacities for each vault status
	availableCapacities := make(map[types.VaultStatus]int)
	for status, semaphore := range p.vaultStatusConcurrency {
		availableCapacities[status] = semaphore.acquire()
	}

	// release remaining capacity for each vault status on return
	defer func() {
		for status, capacity := range availableCapacities {
			p.vaultStatusConcurrency[status].release(capacity)
		}
	}()

	// Items on a chain under HALTSIGNING / HaltSigning<Chain> stay in storage
	// and are skipped here, before they take a vault status slot: a retained
	// item sorts first by height, so letting it spawn on every pass would let
	// halted lanes use up the capacity of unhalted ones. Every node keeps the
	// same items, so all resume on the same head item when the halt lifts.
	// The height is read once per pass and the halt once per chain per pass;
	// a height read error treats every chain as unhalted (signAndBroadcast
	// still applies the halt).
	var (
		height     int64
		heightRead bool
		heightOK   bool
	)
	haltedThisPass := make(map[common.Chain]bool)
	// knownThisPass holds only successful readings, so a failed read never
	// logs a resume (or a halt) that did not happen.
	knownThisPass := make(map[common.Chain]bool)
	isHalted := func(chain common.Chain) bool {
		if halted, ok := haltedThisPass[chain]; ok {
			return halted
		}
		if !heightRead {
			heightRead = true
			var err error
			height, err = bridge.GetBlockHeight()
			heightOK = err == nil
		}
		halted, known := false, false
		if heightOK {
			halted, known = s.signingHalted(chain, height)
		}
		haltedThisPass[chain] = halted
		if known {
			knownThisPass[chain] = halted
		}
		return halted
	}
	defer func() {
		// A chain logged as halted is read even with no queued item this pass,
		// so a halt that ends after its last item was pruned still logs the
		// resume and clears its per-halt state.
		for chain := range p.haltedChains {
			isHalted(chain)
		}
		p.logHaltTransitions(knownThisPass)
	}()

	// A halted item is never spawned, so the stale check in signAndBroadcast
	// cannot reach it: drop those past their signing window here, from every
	// item in storage (not only each lane's head). Locked lanes are left alone,
	// since their item may be mid-signing. SigningTransactionPeriod is read
	// once, on the first halted item; if that read fails, nothing is pruned
	// this pass.
	var (
		clock              signingClock
		periodRead         bool
		periodOK           bool
		migrateWindow      bool
		migrateWindowKnown bool
	)
	for _, item := range allItems {
		vc := vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}
		if lockedVaultChains[vc] || !isHalted(item.TxOutItem.Chain) {
			continue
		}
		if !periodRead {
			periodRead = true
			var err error
			clock, err = s.signingClockAt(height)
			periodOK = err == nil
			if !periodOK {
				log.Debug().Err(err).Msg("fail to read signing period; not pruning stale halted items this pass")
			} else {
				migrateWindow, migrateWindowKnown = s.migrateWindowState(height)
				// Log the unknown-version state when it starts and ends, not on
				// every pass (migrateWindowState logs each read error at debug).
				if !migrateWindowKnown && !p.pruneVersionUnknown {
					log.Warn().Msg("MIGRATE window gate unknown; the halt prune keeps MIGRATEs until their open-gate window ends")
				} else if migrateWindowKnown && p.pruneVersionUnknown {
					log.Info().Msg("MIGRATE window gate readable again; the halt prune applies it")
				}
				p.pruneVersionUnknown = !migrateWindowKnown
			}
		}
		if !periodOK {
			break
		}
		s.dropStaleHalted(item, height, clock, migrateWindow, migrateWindowKnown)
	}
	if !periodRead {
		// No halted item reached the prune this pass: the halt ended, its last
		// item was pruned, every halted lane was locked, or the height or halt
		// reads failed. A later outage then starts a new warning, so with a
		// flapping THORNode the warning can repeat and a "readable again" line
		// can be skipped. This only affects logging, never what is pruned.
		p.pruneVersionUnknown = false
	}

	// A broken cache can occupy the only inactive slot on every pass.
	// Keep the normal signing order intact and resume pending work after
	// the last item actually dispatched, even if its repair failed.
	if len(pending) > 0 && availableCapacities[types.VaultStatus_InactiveVault] > 0 {
		sort.Slice(pending, func(i, j int) bool {
			if pending[i].Height != pending[j].Height {
				return pending[i].Height < pending[j].Height
			}
			if pending[i].Index != pending[j].Index {
				return pending[i].Index < pending[j].Index
			}
			return pending[i].Key() < pending[j].Key()
		})
		for i := range pending {
			if pending[i].Key() == p.lastRepair {
				pending = append(pending[i+1:], pending[:i+1]...)
				break
			}
		}
		if p.refundsFirst {
			itemsToSign = append(itemsToSign, pending...)
		} else {
			itemsToSign = append(pending, itemsToSign...)
		}
		p.refundsFirst = !p.refundsFirst
	}

	// spawn signing routines for each item
	for _, item := range itemsToSign {
		// return if the signer is stopped
		if s.isStopped() {
			return
		}
		// Reserve the payment across vaults for this whole pass. Skip it
		// before taking capacity so unrelated work can still progress.
		if len(repairs) > 0 && item.PendingTxID == "" && repairs[item.TxOutItem.CacheHash()] {
			continue
		}

		vc := vaultChain{item.TxOutItem.VaultPubKey, item.TxOutItem.Chain}

		// check if the vault/chain is locked
		if lockedVaultChains[vc] {
			continue
		}

		// A pending submission on a halted chain is held here too, unrepaired,
		// as one on a disabled chain is above: its queue guard keeps the
		// payment reserved across vaults until it drains after the halt.
		if isHalted(item.TxOutItem.Chain) {
			// A retained XMR item may still owe its saved spent-ref import,
			// which processTransaction ran even when signing failed. Run that
			// import alone, under the lane lock and without a vault status
			// slot, so the halt does not suspend spent-output bookkeeping.
			if hasSavedSpentRefs(item) && !p.refsImportedThisHalt(item) {
				p.spawnRefsImport(s, vc, item)
				lockedVaultChains[vc] = true
			}
			continue
		}

		// if no lock exists, create one
		if _, ok := p.vaultChainLock[vc]; !ok {
			p.vaultChainLock[vc] = make(chan struct{}, 1)
		}

		// Pending submissions never sign new bytes. Cache repair must
		// still run after the original vault disappears.
		status := types.VaultStatus_InactiveVault
		if item.PendingTxID == "" {
			vault, err := bridge.GetVault(item.TxOutItem.VaultPubKey.String())
			if err != nil {
				log.Err(err).
					Stringer("vault_pubkey", item.TxOutItem.VaultPubKey).
					Stringer("vault_pubkey_eddsa", item.TxOutItem.VaultPubKeyEddsa).
					Msg("failed to get tx out item vault")
				return
			}
			item.TxOutItem.VaultPubKeyEddsa = vault.PubKeyEddsa
			status = vault.Status
		}

		// check if the vault status semaphore has capacity
		if availableCapacities[status] == 0 {
			continue
		}

		// acquire the vault status semaphore and vault/chain lock
		availableCapacities[status]--
		if item.PendingTxID != "" {
			p.lastRepair = item.Key()
		}
		p.vaultChainLock[vc] <- struct{}{}
		lockedVaultChains[vc] = true

		if _, isRetry := retryItems[vc]; isRetry {
			sanitized := item
			sanitized.SignedTx = nil
			log.Warn().Interface("item", sanitized).Msg("found retry item")
		}

		// Pass the lock into the signing routine so releasing it does not read the
		// map while this loop creates locks for other vault/chain combinations.
		p.wg.Add(1)
		go func(item TxOutStoreItem, vaultStatus types.VaultStatus, lock chan struct{}) {
			defer p.wg.Done()

			// release the vault status semaphore and vault/chain lock when complete
			defer func() {
				<-lock
				p.vaultStatusConcurrency[vaultStatus].release(1)
			}()

			// process the transaction
			s.processTransaction(item)
		}(item, status, p.vaultChainLock[vc])
	}
}

// spawnRefsImport runs a retained XMR item's saved spent-ref import while its
// chain is halted, holding the item's vault/chain lock until it completes.
func (p *pipeline) spawnRefsImport(s pipelineSigner, vc vaultChain, item TxOutStoreItem) {
	if _, ok := p.vaultChainLock[vc]; !ok {
		p.vaultChainLock[vc] = make(chan struct{}, 1)
	}
	lock := p.vaultChainLock[vc]
	lock <- struct{}{}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() { <-lock }()
		if s.importSavedSpentRefs(item) {
			p.markRefsImported(item)
		}
	}()
}

func (p *pipeline) refsImportedThisHalt(item TxOutStoreItem) bool {
	p.haltRefsMu.Lock()
	defer p.haltRefsMu.Unlock()
	_, ok := p.haltRefsImported[item.TxOutItem.Chain][item.Key()]
	return ok
}

func (p *pipeline) markRefsImported(item TxOutStoreItem) {
	p.haltRefsMu.Lock()
	defer p.haltRefsMu.Unlock()
	chain := item.TxOutItem.Chain
	if p.haltRefsImported[chain] == nil {
		p.haltRefsImported[chain] = make(map[string]struct{})
	}
	p.haltRefsImported[chain][item.Key()] = struct{}{}
}

// logHaltTransitions logs a chain whose signing halt started or ended since the
// last pass, from successful readings only. A chain not read this pass (no
// queued items, or a failed read) keeps its last state. A chain whose halt ends
// forgets its imported spent refs, so the next halt imports them again.
func (p *pipeline) logHaltTransitions(haltedThisPass map[common.Chain]bool) {
	for chain, halted := range haltedThisPass {
		if halted == p.haltedChains[chain] {
			continue
		}
		if halted {
			log.Info().Stringer("chain", chain).Msg("signing is halted; retaining queued outbounds until it resumes")
			p.haltedChains[chain] = true
		} else {
			log.Info().Stringer("chain", chain).Msg("signing resumed; processing retained outbounds")
			delete(p.haltedChains, chain)
			p.haltRefsMu.Lock()
			delete(p.haltRefsImported, chain)
			p.haltRefsMu.Unlock()
		}
	}
}

// Wait will block until all pipeline signing routines have completed.
func (p *pipeline) Wait() {
	log.Info().Msg("waiting for signer pipeline routines to complete")
	p.wg.Wait()
	log.Info().Msg("signer pipeline routines complete")
}
