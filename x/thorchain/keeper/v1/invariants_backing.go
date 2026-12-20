package keeperv1

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// This file holds the invariants that tie the Asgard vault ledgers (the L1
// coins THORChain believes each vault holds) to what the protocol owes against
// them. The existing routes check RUNE and other native coins against module
// balances (asgard, bond, ...) and the bifrost solvency attestation checks the
// vault ledgers against the L1 chains, but nothing checked the vault ledgers
// against the pools, so a bug that credits a pool, or schedules an outbound,
// against coins the vaults do not hold stayed invisible until users could not
// be paid.
//
// Both invariants are read-only and run only at query time. The regression
// harness checks every route after each create-blocks op (not after every block
// within it) and the simulation watcher polls them every ten seconds, so a
// shortfall that clears between checks can be missed. They
// are kept out of the telemetry invariant sweep, see emitSolvencyTelemetry.

// livePendingOutbounds returns every unsigned outbound that still reserves vault
// funds, for all assets at once. Its windows are measured, like those of
// KVStore.GetPendingOutbounds (the helper outbound vault selection deducts from
// vault balances), in reference blocks of wall-clock time, so they hold across a
// BLOCKTIMEMS change. Each item counts for its own signing period back from the
// current block, as in GetPendingOutbounds. Stale migrate outbounds still
// referenced by a retiring vault's PendingTxBlockHeights count until
// types.PendingMigrateLapsed says they have lapsed.
//
// Two bounds are wider than GetPendingOutbounds, so the invariants see every
// payment still owed:
//   - scheduled heights count as far ahead as a payment can be stored under the
//     current settings or the constants: MaxTxOutOffset plus TxOutDelayMax (at
//     least TxOutQueueScanBlocks), and the coalesced reschedule height
//     LackSigning writes retries at, each the larger of mimir and constant.
//     Empty heights do not end the scan: lowering MaxTxOutOffset or
//     TxOutDelayMax leaves queued payments in place behind a gap, and a
//     coalesced retry can sit past one. A payment queued under a mimir larger
//     than both the current mimir and the constant, which was then lowered, is
//     out of reach until the queue comes back within it;
//   - stale migrate markers follow types.PendingMigrateLapsed, as in
//     migrateFunds and GetPendingOutbounds: past the SigningTransactionPeriod
//     constant's lifetime (whatever the mimir, including a mimir of 0), a marker,
//     and so the retiring vault's funds committed to it, still counts while
//     migration rounds run, until migrateFunds marks the migrate in the block
//     that replaces it. Without migration rounds it lapses at the lifetime.
//
// It is a separate walk, rather than a call to GetPendingOutbounds per asset, so
// that the consensus helper is untouched and the window is read once.
func livePendingOutbounds(ctx cosmos.Context, k KVStore) ([]TxOutItem, error) {
	refSigningPeriod := k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)
	startHeight := max(k.RefWindowStart(ctx, thortypes.MaxTxOutSigningTransactionPeriod(refSigningPeriod)), 1)
	windowStarts := make(map[int64]int64)
	itemWindowStart := func(item TxOutItem) int64 {
		period := item.SigningTransactionPeriod(refSigningPeriod)
		start, ok := windowStarts[period]
		if !ok {
			start = k.RefWindowStart(ctx, period)
			windowStarts[period] = start
		}
		return start
	}
	// the scheduled queue's full reach, as the scheduled outbound query scans it:
	// an outbound can be offset by up to MaxTxOutOffset and then delayed up to
	// TxOutDelayMax further, and lowering either leaves queued items in place
	// (in reference blocks, the larger of the mimir and the constant, so a
	// mimir lowered below the constant does not hide what the constant queued)
	refDelay := max(k.GetConfigInt64Ref(ctx, constants.TxOutDelayMax), 0)
	refOffset := max(k.GetConfigInt64Ref(ctx, constants.MaxTxOutOffset), 0)
	refCoalesce := k.GetConfigInt64Ref(ctx, constants.RescheduleCoalesceBlocks)
	if ca := k.GetConstants(); ca != nil {
		// analyze-ignore(unscaled-config): reference blocks, which RefWindowEnd takes
		refDelay = max(refDelay, ca.GetInt64Value(constants.TxOutDelayMax))
		// analyze-ignore(unscaled-config): reference blocks, which RefWindowEnd takes
		refOffset = max(refOffset, ca.GetInt64Value(constants.MaxTxOutOffset))
		// analyze-ignore(unscaled-config): reference blocks, which CoalesceReach takes
		refCoalesce = max(refCoalesce, ca.GetInt64Value(constants.RescheduleCoalesceBlocks))
	}
	scanEnd := max(k.RefWindowEnd(ctx, refDelay+refOffset), k.RefWindowEnd(ctx, constants.TxOutQueueScanBlocks))
	// LackSigning reschedules retries to the next multiple of
	// RescheduleCoalesceBlocks, as the pending outbound query reaches them
	scanEnd = max(scanEnd, k.GetBlockTimeHistory(ctx).CoalesceReach(ctx.BlockHeight(),
		refCoalesce, constants.ThorchainBlockTime.Milliseconds()))

	var outbounds []TxOutItem
	seen := make(map[string]struct{})
	for h := startHeight; h <= scanEnd; h++ {
		txOut, err := k.GetTxOut(ctx, h)
		if err != nil {
			return nil, fmt.Errorf("fail to get txout for height %d: %w", h, err)
		}
		for i, item := range txOut.TxArray {
			if !item.OutHash.IsEmpty() {
				continue
			}
			if h < itemWindowStart(item) {
				continue
			}
			seen[strconv.FormatInt(h, 10)+"/"+strconv.Itoa(i)] = struct{}{}
			outbounds = append(outbounds, item)
		}
	}

	// Durable migrate markers older than the rolling window, as GetPendingOutbounds:
	// the lifetime is the raw constant's, so neither a mimir of 0 nor one above
	// the constant changes which markers count.
	standardStartHeight := max(k.RefWindowStart(ctx, refSigningPeriod), 1)
	// analyze-ignore(unscaled-config): RefBlocksSince takes reference blocks
	staleMigratePendingBlocks := k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) * constants.StaleMigratePendingSigningPeriodMultiplier
	refMigrateInterval := sync.OnceValue(func() int64 { return k.GetConfigInt64Ref(ctx, constants.FundMigrationInterval) })
	retiring, err := k.GetAsgardVaultsByStatus(ctx, RetiringVault)
	if err != nil {
		return nil, fmt.Errorf("fail to get retiring vaults: %w", err)
	}
	staleVaults := make(map[int64]map[string]struct{})
	var staleHeights []int64
	for _, vault := range retiring {
		for _, h := range vault.PendingTxBlockHeights {
			if h < 1 || h >= standardStartHeight || thortypes.PendingMigrateLapsed(k.RefBlocksSince(ctx, h), staleMigratePendingBlocks, refMigrateInterval) {
				continue
			}
			if _, ok := staleVaults[h]; !ok {
				staleVaults[h] = make(map[string]struct{})
				staleHeights = append(staleHeights, h)
			}
			staleVaults[h][vault.PubKey.String()] = struct{}{}
		}
	}
	sort.Slice(staleHeights, func(i, j int) bool { return staleHeights[i] < staleHeights[j] })
	for _, h := range staleHeights {
		txOut, err := k.GetTxOut(ctx, h)
		if err != nil {
			return nil, fmt.Errorf("fail to get txout for height %d: %w", h, err)
		}
		for i, item := range txOut.TxArray {
			if !item.OutHash.IsEmpty() || !thortypes.IsMigrateMemoForHeight(item.Memo, h) {
				continue
			}
			if _, ok := staleVaults[h][item.VaultPubKey.String()]; !ok {
				continue
			}
			key := strconv.FormatInt(h, 10) + "/" + strconv.Itoa(i)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			outbounds = append(outbounds, item)
		}
	}
	return outbounds, nil
}

// isL1OutboundCoin reports whether a pending outbound debits an L1 vault coin.
// Native outbounds (RUNE, synths, trade and secured assets) are paid from module
// accounts and are covered by AsgardInvariant.
func isL1OutboundCoin(item TxOutItem) bool {
	return !item.Coin.IsEmpty() && !item.Coin.Asset.IsNative() && !item.Chain.IsTHORChain()
}

// isStableReserveInternalSwap mirrors the swap handler's check of the same name:
// a deploy or rescue memo alone is not enough, anyone can write one, so the swap
// must also come from the Stable Reserve module.
func isStableReserveInternalSwap(swap MsgSwap, stableReserve common.Address) bool {
	if !strings.HasPrefix(swap.Tx.Memo, thortypes.StableReserveDeployMemoPrefix) &&
		!strings.HasPrefix(swap.Tx.Memo, thortypes.StableReserveRescueMemoPrefix) {
		return false
	}
	return swap.Tx.FromAddress.Equals(stableReserve)
}

// migrationsAwaitingCredit returns the coins of migrate outbounds from the
// given (recently retired) vaults that have been signed and observed, so they are
// off the source ledger, while their inbound has not yet credited the
// destination ledger. Outbound and inbound are separate observations (the signer
// reports the outbound right after broadcast), so they can reach quorum in
// different blocks. The coins are those of the outbound's consensus tx, which
// the outbound observation debited from the source and the inbound will credit.
//
// A migration that errata reverted (or, on XMR, committed against), or whose inbound
// reached consensus without crediting the destination, is not in flight: its
// coins will not arrive.
//
// Migrate items keep the txout height they were scheduled at, and
// MigrateHandler matches a migrate to its item however late it is observed,
// even after migrateFunds marked the item stale. The scan therefore starts at
// startHeight (migrationScanStart), before any migrate of the retired vaults
// could have been scheduled, rather than a window back from their retirement,
// and ends at the current block. Both ends are block heights, so a BLOCKTIMEMS
// change does not move them. The scan usually covers the churn that retired the
// vaults plus the time since, but it can cover a retired vault's whole active
// life: a keygen that splits the vault set can create a sibling vault in a
// later block than the retired one, and that sibling then counts as its
// successor. AssetBackingInvariant therefore runs it only when an asset would
// otherwise be reported short.
func migrationsAwaitingCredit(ctx cosmos.Context, k KVStore, retired map[string]struct{}, startHeight int64) (common.Coins, error) {
	var inFlight common.Coins
	seen := make(map[string]struct{})
	height := ctx.BlockHeight()
	for h := startHeight; h <= height; h++ {
		txOut, err := k.GetTxOut(ctx, h)
		if err != nil {
			return nil, fmt.Errorf("fail to get txout for height %d: %w", h, err)
		}
		for _, item := range txOut.TxArray {
			if item.OutHash.IsEmpty() || item.OutHash.IsBlank() || !thortypes.IsMigrateMemoForHeight(item.Memo, h) {
				continue
			}
			if _, ok := retired[item.VaultPubKey.String()]; !ok {
				continue
			}
			if _, ok := seen[item.OutHash.String()]; ok {
				continue
			}
			// still in flight only while the inbound has not reached consensus
			// and neither side was reverted or, on XMR, invalidated by a
			// committed errata: a reorged migration re-credits the inactive
			// source, and an inbound whose credit was refused at consensus will
			// never credit the destination. With only a partial inbound vote,
			// errata commits errataVoter.BlockHeight > 0 without setting
			// Reverted; only XMR then blocks the later destination credit
			// (applyCommittedXMRErrataToInboundConsensus), so other chains stay
			// in flight until the inbound reaches quorum
			inVoter, err := k.GetObservedTxInVoter(ctx, item.OutHash)
			if err != nil {
				return nil, fmt.Errorf("fail to get observed tx in voter %s: %w", item.OutHash, err)
			}
			if inVoter.UpdatedVault || inVoter.Height > 0 || inVoter.Reverted {
				continue
			}
			outVoter, err := k.GetObservedTxOutVoter(ctx, item.OutHash)
			if err != nil {
				return nil, fmt.Errorf("fail to get observed tx out voter %s: %w", item.OutHash, err)
			}
			// OutHash is set when the outbound reaches consensus, which also
			// stores the consensus tx on the out voter. Without it (for example
			// after a genesis round trip, which drops completed voters) nothing
			// shows the transfer is still outstanding, so it is not counted.
			if outVoter.Reverted || outVoter.Tx.IsEmpty() {
				continue
			}
			chain := item.Chain
			if chain.IsEmpty() {
				chain = item.Coin.Asset.GetChain()
			}
			if chain.Equals(common.XMRChain) {
				errataVoter, err := k.GetErrataTxVoter(ctx, item.OutHash, chain)
				if err != nil {
					return nil, fmt.Errorf("fail to get errata tx voter %s: %w", item.OutHash, err)
				}
				if errataVoter.BlockHeight > 0 {
					continue
				}
			}
			seen[item.OutHash.String()] = struct{}{}
			inFlight = inFlight.Add(outVoter.Tx.Tx.Coins...)
		}
	}
	return inFlight, nil
}

// migrationScanStart returns a height at or below that of every migrate item of
// the retired vaults, given the creation heights (Vault.BlockHeight) of all
// Asgard vaults and the earliest creation height among the retired ones.
// migrateFunds schedules a vault's migrates only while it is retiring, which
// starts when the churn activates the vault's successors, and those were
// created (at keygen) after the vault itself and before that activation. So no
// migrate of a retired vault predates the first Asgard vault created after it.
// Vaults created in between (a later round of the same keygen, or one never
// activated) only move the start earlier. With no such vault, the retired
// vault's own creation height is used. The earliest retired vault gives the
// earliest start: every other retired vault is itself an Asgard vault created
// no earlier, so its successor (or itself) is no earlier than the earliest
// one's successor.
func migrationScanStart(height, earliestRetired int64, created []int64) int64 {
	successor := earliestRetired
	for _, h := range created {
		if h > earliestRetired && (successor == earliestRetired || h < successor) {
			successor = h
		}
	}
	return max(min(height, successor), 1)
}

// VaultCommitmentsInvariant every Asgard vault must hold, on its ledger, at
// least the coins of the unsigned outbounds already assigned to it.
//
// Outbound vault selection deducts a vault's pending outbounds before assigning
// it another one, so this only breaks when a path assigns an outbound without
// that check, or debits a vault that still has outbounds committed. When the
// committed outbounds are later signed and observed, the vault ledger is debited
// past zero: SubFunds used to clamp silently, leaving phantom credit on the
// vault, and today the overflow is booked as a deficit, raises a security
// event and, past the reason's halt threshold, halts signing on the chain.
// This invariant fires as soon as the over-commitment exists, before any
// outbound is signed.
//
// Every outbound commits its reserved MaxGas in the chain's gas asset on top of
// its coin, since the vault pays the fee from its gas balance, and the line
// shows the total. What breaks the invariant is narrower:
//   - the coins of the payments, plus the MaxGas of token payments (an ERC-20
//     transfer, say) in the gas asset: the EVM signer refuses a token payment
//     whose fee the gas balance cannot cover, and a token's gas is never
//     deducted from the token;
//   - not the MaxGas of a gas-asset payment's own fee. MaxGas is a cap, not the
//     fee paid: the signer pays the actual fee, and EndBlock can reprice a
//     delayed payment's cap above what was reserved when it was queued. A
//     ragnarok or migrate payment of a gas asset is queued net of its MaxGas
//     (prepareTxOutItem deducts it when no outbound fee is taken), so it
//     commits no more than the balance until such a reprice. A shortfall made
//     only of those caps is reported with "(own gas cap, not compared)".
//
// A token's gas is excused too, but only while the chain's signing is halted
// with a deficit booked in the gas asset: that shortfall has already been found
// (debitVault booked it, raised a security event, and the halt stops these
// payments from signing). When the outbound coins alone are covered and only
// their gas leaves the vault short, the line is reported with the deficit but
// does not break the invariant. A deficit without a signing halt (a gas deficit
// below the halt threshold, say) leaves signing enabled, so it excuses nothing.
func VaultCommitmentsInvariant(k KVStore) common.Invariant {
	return func(ctx cosmos.Context) (msg []string, broken bool) {
		pending, pendingErr := livePendingOutbounds(ctx, k)
		if pendingErr != nil {
			return []string{pendingErr.Error()}, true
		}

		// committed coins per vault pubkey, in first-seen order, matched by
		// Asset.Equals (case-insensitive, ticker included) as the debit is
		var pubKeys []common.PubKey
		committed := make(map[string]common.Coins)      // coins and all their MaxGas
		committedCoins := make(map[string]common.Coins) // without gas
		paidOthers := make(map[string]common.Coins)     // coins and other assets' gas (token gas)
		for _, item := range pending {
			if !isL1OutboundCoin(item) {
				continue
			}
			key := item.VaultPubKey.String()
			if _, ok := committed[key]; !ok {
				pubKeys = append(pubKeys, item.VaultPubKey)
			}
			committed[key] = committed[key].Add(common.NewCoin(item.Coin.Asset, item.Coin.Amount))
			committedCoins[key] = committedCoins[key].Add(common.NewCoin(item.Coin.Asset, item.Coin.Amount))
			paidOthers[key] = paidOthers[key].Add(common.NewCoin(item.Coin.Asset, item.Coin.Amount))
			for _, gas := range item.MaxGas {
				if gas.IsEmpty() || gas.Asset.IsNative() {
					continue
				}
				committed[key] = committed[key].Add(common.NewCoin(gas.Asset, gas.Amount))
				if !gas.Asset.Equals(item.Coin.Asset) {
					paidOthers[key] = paidOthers[key].Add(common.NewCoin(gas.Asset, gas.Amount))
				}
			}
		}

		for _, pubKey := range pubKeys {
			vault, err := k.GetVault(ctx, pubKey)
			if err != nil {
				broken = true
				msg = append(msg, fmt.Sprintf("fail to get vault %s with pending outbounds: %s", pubKey, err))
				continue
			}
			held := common.Coins{}.Add(vault.Coins...)
			coins := committed[pubKey.String()]
			sort.SliceStable(coins, func(i, j int) bool {
				return coins[i].Asset.String() < coins[j].Asset.String()
			})
			for _, coin := range coins {
				holding := held.GetCoin(coin.Asset).Amount
				if coin.Amount.LTE(holding) {
					continue
				}
				line := fmt.Sprintf(
					"overcommitted: %s %s vault %s holds %s, pending outbounds %s",
					common.NewCoin(coin.Asset, coin.Amount.Sub(holding)), vault.Status, pubKey, holding, coin.Amount,
				)
				// only the fee caps of the gas-asset payments themselves are
				// short: MaxGas is a cap, not the fee paid, and ragnarok and
				// EndBlock repricing can leave a payable payment above it
				if paidOthers[pubKey.String()].GetCoin(coin.Asset).Amount.LTE(holding) {
					msg = append(msg, line+" (own gas cap, not compared)")
					continue
				}
				// only gas is short, in an asset the vault was already debited
				// past zero in, on a chain whose signing is halted: found and
				// stopped, so reported only
				deficit := vault.GetDeficit(coin.Asset).Amount
				if !deficit.IsZero() && committedCoins[pubKey.String()].GetCoin(coin.Asset).Amount.LTE(holding) &&
					isSigningHalted(ctx, k, coin.Asset.GetChain()) {
					msg = append(msg, line+fmt.Sprintf(" (deficit %s booked, not compared)", deficit))
					continue
				}
				broken = true
				msg = append(msg, line)
			}
		}
		return msg, broken
	}
}

// poolUnowned reports whether no one has a claim on the pool's BalanceAsset:
// no liquidity provider units, no synth units, and no synths in supply.
func poolUnowned(ctx cosmos.Context, k KVStore, pool Pool) bool {
	return pool.GetPoolUnits().IsZero() && k.GetTotalSupply(ctx, pool.Asset.GetSyntheticAsset()).IsZero()
}

// migrateRefSigningPeriod is the SigningTransactionPeriod, in reference blocks,
// that bounds a migration's lifetime: the larger of the mimir and the constant,
// as migrateFunds keeps a migrate for the constant even when mimir lowers it.
// It bounds the window in which a retired vault's migrations are checked.
func migrateRefSigningPeriod(ctx cosmos.Context, k KVStore) int64 {
	refPeriod := k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)
	if ca := k.GetConstants(); ca != nil {
		// analyze-ignore(unscaled-config): reference blocks, which RefWindowStart takes
		refPeriod = max(refPeriod, ca.GetInt64Value(constants.SigningTransactionPeriod))
	}
	return refPeriod
}

// isSigningHalted reports whether outbound signing is halted on chain, globally
// or for the chain, as the churn signing-halt check reads the mimirs.
func isSigningHalted(ctx cosmos.Context, k KVStore, chain common.Chain) bool {
	height := ctx.BlockHeight()
	for _, key := range []string{"HALTSIGNING", fmt.Sprintf(constants.MimirTemplateHaltSigning, chain)} {
		if v, err := k.GetMimir(ctx, key); err == nil && v > 0 && v <= height {
			return true
		}
	}
	return false
}

// assetBacking accumulates one L1 asset's side of AssetBackingInvariant.
type assetBacking struct {
	// served is set when any Asgard vault lists the asset's chain or has ever
	// carried the asset; an unserved pool exists only in hand-written genesis.
	served bool
	// held is the sum of the asset over active vault ledgers; deficit is the
	// sum of persisted vault deficits, reported but not compared.
	held, deficit cosmos.Uint
	// migrating is the asset in migrate outbounds from recently retired vaults
	// that left the source ledger but have not credited the destination yet; it
	// counts as held
	migrating cosmos.Uint
	// what is owed against the vaults
	pool, trade, secured, swaps, outbounds cosmos.Uint
}

func (b assetBacking) owed() cosmos.Uint {
	return b.pool.Add(b.trade).Add(b.secured).Add(b.swaps).Add(b.outbounds)
}

// AssetBackingInvariant for every L1 asset with a pool, or with trade or
// secured depth (deposits need no pool), the coins on active Asgard vault
// ledgers must cover everything owed in that asset: the pool's
// BalanceAsset and PendingInboundAsset (which also back its synths and savers),
// trade and secured asset depth, the unswapped deposits and unsettled outputs
// of queued swaps, and the unsigned outbounds of active vaults.
//
// Persisted vault deficits are not compared; they appear only on the line of
// an asset that is short anyway. A deficit is a shortfall that has already been
// found (debitVault books it, emits a security event and, past the reason's
// halt threshold, halts signing and trading on the chain), and the
// vault_deficit route checks its bookkeeping. Comparing it again would break
// every suite that drives a vault past zero on purpose. The network solvency
// calculation does subtract deficits. A deficit that is later settled out of
// new inbounds still shows here, because the pool is credited with the full
// inbound while the vault ledger only gains what is left after the deficit.
//
// Pools on a chain that no Asgard vault lists, and whose asset no vault has
// ever carried, are skipped: that state only exists in hand-written genesis.
//
// Surplus is not flagged: vaults legitimately hold more than is owed (dust
// inbounds, donations, outbound gas left over), and over-solvency clearing
// sweeps it periodically. Only a shortfall is broken, with no tolerance: every
// path that credits a liability also credits a vault ledger in the same block,
// and outbound gas debits the vault and (through the gas manager) the pool in
// the same block, so the reserved MaxGas of pending outbounds is not owed here.
// The gas manager skips that pool debit during a network-wide ragnarok and for
// an invalid pool, so there the fee shows as a shortfall.
//
// A pool with no pool units and no synth supply owes its BalanceAsset to no
// one, so only its PendingInboundAsset is counted. When the last provider
// leaves a gas-asset pool, the withdraw keeps MaxGas back in BalanceAsset for
// the final outbound's fee. With the pool's RUNE gone, the gas manager cannot
// price that fee (AssetValueInRune is zero), so it never debits the pool. The
// vault pays the fee, and BalanceAsset keeps a reserve that has already been
// spent. Its outbounds are still owed in full. The network solvency
// calculation still counts such a balance, which only understates the surplus
// it clears.
//
// Coins on inactive vaults do not count. An inactive vault can only refund
// inbounds that reached it, so a pool credited with coins only an inactive vault
// holds is unbacked (the ETH.RAZE insolvency, !3408). Outbounds assigned to an
// inactive vault are not owed against the active vaults either.
//
// While an Asgard vault is retiring, the assets on its chains (those it lists or
// holds coins of) are not checked, as the network solvency calculation does not
// measure during a churn: a migration debits the retiring vault when its
// outbound is observed and credits the active vault when the inbound is, and the
// coins are on neither ledger in between. Assets on other chains are still
// checked, and the skipped ones are named in a "skipped:" message while broken
// stays false, so a skipped measurement is not mistaken for a verified one. A
// retiring vault turns inactive as soon as its final outbound is observed, so
// for every vault retired within the extended signing window, whether or not
// another vault is still retiring, its signed migrate outbounds that have not
// yet credited their destination count as held for their own asset (see
// migrationsAwaitingCredit).
//
// That allowance has a bounded false negative: a migration whose outbound was
// reorged out after only part of the inbound vote arrived (errata committed, but
// neither voter reverted) still counts as in flight on chains other than XMR,
// where a later inbound can still credit the destination. It stops counting when
// the inbound reaches consensus, or when the source vault leaves the retirement
// window (the extended signing period after it turned inactive), after which a
// real shortfall shows again.
//
// This is an independent implementation of the liability model in the network
// solvency calculation (NetworkMgr.calculateNetworkSolvency) that drives
// over-solvency clearing, except that it does not reserve MaxGas. If that
// calculation overstates the surplus, the clearing swap credits the pool with
// coins that back other liabilities and this invariant fires.
func AssetBackingInvariant(k KVStore) common.Invariant {
	return func(ctx cosmos.Context) (msg []string, broken bool) {
		// assets with an L1 pool, sorted for deterministic messages
		var assets []common.Asset
		backing := make(map[string]*assetBacking) // keyed by Asset.String(): stored records may spell an asset differently
		pools, poolsErr := k.GetPools(ctx)
		if poolsErr != nil {
			return []string{fmt.Sprintf("fail to get pools: %s", poolsErr)}, true
		}
		addAsset := func(asset common.Asset) *assetBacking {
			if b, ok := backing[asset.String()]; ok {
				return b
			}
			b := &assetBacking{
				held:      cosmos.ZeroUint(),
				migrating: cosmos.ZeroUint(),
				deficit:   cosmos.ZeroUint(),
				pool:      cosmos.ZeroUint(),
				trade:     cosmos.ZeroUint(),
				secured:   cosmos.ZeroUint(),
				swaps:     cosmos.ZeroUint(),
				outbounds: cosmos.ZeroUint(),
			}
			assets = append(assets, asset)
			backing[asset.String()] = b
			return b
		}
		for _, pool := range pools {
			if pool.Asset.IsNative() {
				continue
			}
			if _, ok := backing[pool.Asset.String()]; ok {
				continue
			}
			owedPool := pool.PendingInboundAsset
			if !poolUnowned(ctx, k, pool) {
				owedPool = owedPool.Add(pool.BalanceAsset)
			}
			addAsset(pool.Asset).pool = owedPool
		}
		// trade and secured depth (deposits need no pool, so an L1 asset with
		// depth but no pool is still owed)
		tradeIter := k.GetTradeUnitIterator(ctx)
		defer tradeIter.Close()
		for ; tradeIter.Valid(); tradeIter.Next() {
			var tu TradeUnit
			if err := k.Cdc().Unmarshal(tradeIter.Value(), &tu); err != nil {
				return []string{fmt.Sprintf("fail to unmarshal trade unit: %s", err)}, true
			}
			if l1 := tu.Asset.GetLayer1Asset(); !l1.IsNative() && !tu.Depth.IsNil() && !tu.Depth.IsZero() {
				b := addAsset(l1)
				b.trade = b.trade.Add(tu.Depth)
			}
		}
		securedIter := k.GetSecuredAssetIterator(ctx)
		defer securedIter.Close()
		for ; securedIter.Valid(); securedIter.Next() {
			var sa SecuredAsset
			if err := k.Cdc().Unmarshal(securedIter.Value(), &sa); err != nil {
				return []string{fmt.Sprintf("fail to unmarshal secured asset: %s", err)}, true
			}
			if l1 := sa.Asset.GetLayer1Asset(); !l1.IsNative() && !sa.Depth.IsNil() && !sa.Depth.IsZero() {
				b := addAsset(l1)
				b.secured = b.secured.Add(sa.Depth)
			}
		}
		// unsigned outbounds: an asset whose last liability is a pending
		// payment (a full trade withdrawal, say) is still owed
		pending, pendingErr := livePendingOutbounds(ctx, k)
		if pendingErr != nil {
			return []string{pendingErr.Error()}, true
		}
		for _, item := range pending {
			if isL1OutboundCoin(item) {
				addAsset(item.Coin.Asset)
			}
		}
		if len(assets) == 0 {
			return nil, false
		}
		sort.SliceStable(assets, func(i, j int) bool {
			return assets[i].String() < assets[j].String()
		})

		// vault ledgers
		vaultStatus := make(map[string]VaultStatus)
		churning := make(map[string]struct{}) // chains of retiring vaults, not measured
		retired := make(map[string]struct{})
		// Asgard creation heights, and the earliest among the retired vaults,
		// for migrationScanStart
		var created []int64
		earliestRetired := ctx.BlockHeight()
		// vaults retired within the extended signing window, in reference
		// blocks of wall-clock time as migrateFunds measures it
		retiredSince := k.RefWindowStart(ctx, thortypes.MaxTxOutSigningTransactionPeriod(migrateRefSigningPeriod(ctx, k)))
		unserved := len(assets)
		markServed := func(b *assetBacking) {
			if !b.served {
				b.served = true
				unserved--
			}
		}
		iter := k.GetVaultIterator(ctx)
		defer iter.Close()
		for ; iter.Valid(); iter.Next() {
			var vault Vault
			if err := k.Cdc().Unmarshal(iter.Value(), &vault); err != nil {
				return []string{fmt.Sprintf("fail to unmarshal vault: %s", err)}, true
			}
			if !vault.IsAsgard() {
				continue
			}
			created = append(created, vault.BlockHeight)
			if vault.Status == RetiringVault {
				// churn in progress: this vault's migrations are in flight
				for _, chain := range vault.GetChains() {
					churning[chain.String()] = struct{}{}
				}
				for _, coin := range vault.Coins {
					churning[coin.Asset.GetChain().String()] = struct{}{}
				}
				continue
			}
			vaultStatus[vault.PubKey.String()] = vault.Status
			if vault.Status == InactiveVault && vault.StatusSince >= retiredSince {
				retired[vault.PubKey.String()] = struct{}{}
				earliestRetired = min(earliestRetired, vault.BlockHeight)
			}
			if unserved > 0 {
				chains := vault.GetChains()
				for _, asset := range assets {
					b := backing[asset.String()]
					if b.served {
						continue
					}
					if chains.Has(asset.GetChain()) {
						markServed(b)
					}
				}
			}
			for _, coin := range vault.Coins {
				b, ok := backing[coin.Asset.String()]
				if !ok {
					continue
				}
				markServed(b)
				if vault.Status == ActiveVault {
					b.held = b.held.Add(coin.Amount)
				}
			}
			for _, coin := range vault.Deficit {
				if b, ok := backing[coin.Asset.String()]; ok {
					markServed(b)
					b.deficit = b.deficit.Add(coin.Amount)
				}
			}
		}

		// queued swaps: the unswapped part of an L1 deposit is still owed to the
		// swapper, and swapped output has left the pool but is owed until the swap
		// settles (except synth output, which never leaves the L1 pool)
		//
		// Stable Reserve deploy and rescue swaps are the exception: the swap
		// handler deposits each sub-swap's output straight into the reserve's
		// secured balance (settleStableReserveInternalSwap), so it is already in
		// the secured depth and is not owed a second time.
		stableReserve, srErr := k.GetModuleAddress(StableReserveName)
		if srErr != nil {
			return []string{fmt.Sprintf("fail to get stable reserve address: %s", srErr)}, true
		}
		owe := func(asset common.Asset, amount cosmos.Uint) {
			if amount.IsNil() || amount.IsZero() {
				return
			}
			if b, ok := backing[asset.String()]; ok {
				b.swaps = b.swaps.Add(amount)
			}
		}
		addSwap := func(swap MsgSwap, deposit, in, out cosmos.Uint) {
			if len(swap.Tx.Coins) == 0 {
				return
			}
			if !swap.TargetAsset.IsSyntheticAsset() && !isStableReserveInternalSwap(swap, stableReserve) {
				owe(swap.TargetAsset.GetLayer1Asset(), out)
			}
			coin := swap.Tx.Coins[0]
			if coin.Asset.IsNative() {
				return
			}
			if !deposit.IsNil() && !deposit.IsZero() {
				owe(coin.Asset, common.SafeSub(deposit, in))
				return
			}
			owe(coin.Asset, coin.Amount)
		}
		zero := cosmos.ZeroUint()
		swapIter := k.GetSwapQueueIterator(ctx)
		defer swapIter.Close()
		for ; swapIter.Valid(); swapIter.Next() {
			var swap MsgSwap
			if err := k.Cdc().Unmarshal(swapIter.Value(), &swap); err != nil {
				return []string{fmt.Sprintf("fail to unmarshal swap: %s", err)}, true
			}
			if swap.IsLegacyStreaming() {
				ss, err := k.GetStreamingSwap(ctx, swap.Tx.ID)
				if err != nil {
					return []string{fmt.Sprintf("fail to get streaming swap %s: %s", swap.Tx.ID, err)}, true
				}
				if ss.TxID.Equals(swap.Tx.ID) {
					addSwap(swap, ss.Deposit, ss.In, ss.Out)
					continue
				}
			}
			addSwap(swap, zero, zero, zero)
		}
		advIter := k.GetAdvSwapQueueItemIterator(ctx)
		defer advIter.Close()
		for ; advIter.Valid(); advIter.Next() {
			var swap MsgSwap
			if err := k.Cdc().Unmarshal(advIter.Value(), &swap); err != nil {
				return []string{fmt.Sprintf("fail to unmarshal advanced swap: %s", err)}, true
			}
			if swap.State == nil {
				addSwap(swap, zero, zero, zero)
				continue
			}
			deposit, in, out := swap.State.Deposit, swap.State.In, swap.State.Out
			// older streaming swaps can keep their progress in a separate record
			if (deposit.IsNil() || deposit.IsZero()) && swap.IsStreaming() {
				ss, err := k.GetStreamingSwap(ctx, swap.Tx.ID)
				if err != nil {
					return []string{fmt.Sprintf("fail to get streaming swap %s: %s", swap.Tx.ID, err)}, true
				}
				if ss.TxID.Equals(swap.Tx.ID) {
					deposit, in, out = ss.Deposit, ss.In, ss.Out
				}
			}
			addSwap(swap, deposit, in, out)
		}

		// unsigned outbounds of active vaults
		for _, item := range pending {
			if !isL1OutboundCoin(item) {
				continue
			}
			status, ok := vaultStatus[item.VaultPubKey.String()]
			if !ok || status == InactiveVault {
				continue
			}
			if b, ok := backing[item.Coin.Asset.String()]; ok {
				b.outbounds = b.outbounds.Add(item.Coin.Amount)
			}
		}

		// a migration observed out but not yet in is on neither ledger: count
		// it as held for its own asset only, so other assets are still checked.
		// Finding one reads every txout height since migrationScanStart, so
		// the scan runs only when a checked asset is short without it.
		if len(retired) > 0 && slices.ContainsFunc(assets, func(asset common.Asset) bool {
			b := backing[asset.String()]
			_, churn := churning[asset.GetChain().String()]
			return b.served && !churn && b.owed().GT(b.held)
		}) {
			start := migrationScanStart(ctx.BlockHeight(), earliestRetired, created)
			inFlight, err := migrationsAwaitingCredit(ctx, k, retired, start)
			if err != nil {
				return []string{err.Error()}, true
			}
			for _, coin := range inFlight {
				if b, ok := backing[coin.Asset.String()]; ok {
					b.migrating = b.migrating.Add(coin.Amount)
				}
			}
		}

		var skipped []string
		for _, asset := range assets {
			b := backing[asset.String()]
			if _, ok := churning[asset.GetChain().String()]; ok {
				skipped = append(skipped, asset.String())
				continue
			}
			owed := b.owed()
			held := b.held.Add(b.migrating)
			if !b.served || owed.LTE(held) {
				continue
			}
			broken = true
			line := fmt.Sprintf(
				"insolvent: %s vaults hold %s deficit %s, owe %s (pool %s trade %s secured %s swaps %s outbounds %s)",
				common.NewCoin(asset, owed.Sub(held)), b.held, b.deficit, owed,
				b.pool, b.trade, b.secured, b.swaps, b.outbounds,
			)
			if !b.migrating.IsZero() {
				line += fmt.Sprintf(" migrating %s", b.migrating)
			}
			msg = append(msg, line)
		}
		if len(skipped) > 0 {
			msg = append(msg, fmt.Sprintf("skipped: %s (Asgard vault retiring, migration in flight)", strings.Join(skipped, ", ")))
		}
		return msg, broken
	}
}
