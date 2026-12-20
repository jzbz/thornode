package thorchain

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
)

// activateEnabledChains stamps a mimir-enabled chain onto the live vaults, so a
// chain whose client already ships in the binary can be turned on without waiting
// for a churn.
//
// Normally vault.Chains is written once, at keygen, from TssVoter.ConsensusChains()
// - a 2/3 vote over what each bifrost self-reported it runs (handler_tss.go). That
// vote is the network's proof that a supermajority can actually observe the chain.
// Here the equivalent proof is network-fee attestation: a node cannot report a fee for
// a chain it did not scan, so the signers recorded on the chain's ObservedNetworkFeeVoters
// are exactly the nodes that have demonstrated they run its client. Those signers are
// filtered to the currently-active set, then required to clear the same ceil(2n/3) bar
// both network-wide and within every individual Asgard's membership - the latter because
// TSS keysign is per-vault, so a network-wide quorum can still leave one vault unable to
// sign. See chainAttesters for how the signers are gathered.
//
// Bifrost needs no change: it starts chain clients from local config, and derives
// each vault's address per chain from the vault pubkey alone (pubkeymanager), so a
// node running the client already watches the right address.
func (vm *NetworkMgr) activateEnabledChains(ctx cosmos.Context, mgr Manager) error {
	k := vm.k

	// Cheap mimir reads first, so the overwhelmingly common case - no chain awaiting
	// activation - costs no vault-store scans at all. AllChains is a fixed array, so
	// this iteration is deterministic.
	requested := make(common.Chains, 0)
	for _, chain := range common.AllChains {
		if chainActivationRequested(ctx, k, chain) {
			requested = append(requested, chain)
		}
	}
	if len(requested) == 0 {
		return nil
	}

	active, err := k.GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return fmt.Errorf("fail to get active vaults: %w", err)
	}
	if len(active) == 0 {
		return nil
	}

	// G0: defer from keygen scheduling through init-vault rotation. A pending
	// regular keygen can omit the newly enabled chain when it rotates in.
	initVaults, err := k.GetAsgardVaultsByStatus(ctx, InitVault)
	if err != nil {
		return fmt.Errorf("fail to get init vaults: %w", err)
	}
	if len(initVaults) > 0 {
		return nil
	}

	retiring, err := k.GetAsgardVaultsByStatus(ctx, RetiringVault)
	if err != nil {
		return fmt.Errorf("fail to get retiring vaults: %w", err)
	}

	// Drop chains that are already fully stamped BEFORE running the gates. The enable
	// mimir persists after activation, so this routine keeps being entered for the rest
	// of the chain's life, and without this the full gate below would run on every
	// one of those blocks.
	//
	// Retiring vaults count too. One that missed the keysign quorum on the block the
	// active vaults activated would otherwise never be reconsidered - the chain drops out
	// of pending for good and stampChainsOnVaults, its only evaluation point, is never
	// reached again. Including them costs at most until they churn out, and only for
	// those that can address the chain at all, so a permanently unaddressable vault
	// still cannot hold the path open.
	//
	// A retiring vault that can address the chain but never assembles its keysign
	// quorum keeps the full gate running once per block until it churns out. That is
	// bounded per block: chainAttesters reads one pointed-to voter, not the history.
	pending := make(common.Chains, 0, len(requested))
	for _, chain := range requested {
		if chainNeedsStamping(ctx, k, chain, active) || retiringNeedsStamping(ctx, k, chain, retiring) {
			pending = append(pending, chain)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	pendingKeygen, err := hasPendingKeygen(ctx, k, AsgardKeygen)
	if err != nil {
		return fmt.Errorf("fail to check pending regular keygens: %w", err)
	}
	if pendingKeygen {
		return nil
	}

	// The readiness proof is re-tested against today's validators, so it has to be
	// today's validators that are read - not whoever was active when the fee was agreed.
	activeNodes, err := k.ListActiveValidators(ctx)
	if err != nil {
		return fmt.Errorf("fail to list active validators: %w", err)
	}

	ready := make(common.Chains, 0, len(pending))
	// proved[chain] is the node set that demonstrably observed that chain, carried
	// through so the retiring-vault pass can apply the same keysign bar. Only ever
	// indexed by chain, never ranged over, so it introduces no map-order dependence.
	proved := make(map[common.Chain]map[string]bool, len(pending))
	for _, chain := range pending {
		ok, signed, reason := chainActivationReady(ctx, k, chain, active, activeNodes, retiring)
		if !ok {
			// Info, not Debug: production runs at info level, and an operator who has
			// set the mimir and is waiting needs to see which gate is holding it. Only
			// reached while a chain is genuinely awaiting activation, so it is not
			// per-block noise for the rest of time.
			ctx.Logger().Info("chain activation not ready", "chain", chain, "reason", reason)
			continue
		}
		ready = append(ready, chain)
		proved[chain] = signed
	}
	if len(ready) == 0 {
		return nil
	}

	// One converge pass for all ready chains. Stamping them one at a time would read
	// stale vault copies on the second chain and write back a set missing the first.
	return stampChainsOnVaults(ctx, mgr, ready, active, retiring, proved)
}

// chainActivationRequested reports whether Enable<CHAIN>Chain is set and in effect.
// Same value convention as every halt key in keeper_halt.go, so unset, absent and 0
// all mean disabled through one path.
func chainActivationRequested(ctx cosmos.Context, k keeper.Keeper, chain common.Chain) bool {
	v, err := k.GetMimirWithRef(ctx, constants.MimirTemplateEnableChain, chain)
	if err != nil {
		return false
	}
	return v > 0 && v <= ctx.BlockHeight()
}

// chainNeedsStamping reports whether stamping the chain would actually change an
// eligible active vault - either because the vault lacks it, because its chain set is
// not yet in canonical order, or because an EVM router is still to be populated.
func chainNeedsStamping(ctx cosmos.Context, k keeper.Keeper, chain common.Chain, active Vaults) bool {
	for _, vault := range active {
		if isChainActivationExempt(vault) {
			continue
		}
		target := sortChainsForVault(append(vault.GetChains(), chain).Distinct())
		if !slices.Equal(vault.Chains, target.Strings()) {
			return true
		}
		existing := vault.GetContract(chain)
		if existing.IsEmpty() {
			if cc, err := k.GetChainContract(ctx, chain); err == nil && !cc.IsEmpty() {
				return true
			}
		}
	}
	return false
}

// retiringNeedsStamping reports whether a retiring vault could still take the chain.
// Only vaults that can derive an address qualify: the keysign quorum is the condition
// worth retrying, an underivable address never is.
func retiringNeedsStamping(ctx cosmos.Context, k keeper.Keeper, chain common.Chain, retiring Vaults) bool {
	for _, vault := range retiring {
		if isChainActivationExempt(vault) || vault.HasChain(chain) {
			continue
		}
		if _, err := vault.GetAddress(chain); err != nil {
			continue
		}
		return true
	}
	return false
}

// chainAttesters returns the currently-active nodes that have proved they can observe
// the chain: the signers of the chain's most recent consensus network-fee voter. Signing
// a fee is direct evidence: a node cannot report a fee for a chain it did not scan.
//
// Keyed rather than derived, because nothing else records which voter produced the
// stored NetworkFee. GetLastChainHeight cannot identify it: fee consensus is only one
// of its three writers - every observed inbound advances it too
// (handler_observed_tx_helpers.go) - so it drifts off the fee heights as soon as the
// chain sees any traffic, and anyone can push it off deliberately by sending dust to
// the derived pre-activation address. processNetworkFeeAttestation therefore records
// the voter's ID on every fee consensus (advanceLatestNetworkFeeVoter).
//
// That pointer is what bounds the cost. This runs every block for as long as a chain
// sits unconverged, and the voter store is never pruned, so reading the chain's voters
// would make EndBlock cost scale with its lifetime fee history. History is never
// scanned: with no pointer - the chain's last fee consensus predates the upgrade that
// introduced it - there are no attesters until the next fee consensus records one.
// Nodes that sign after consensus are appended to the same stored voter, so the pointer
// sees them too.
//
// No freshness window is applied to the voter itself. Bifrost posts MsgNetworkFee only
// when the rate *changes* (utxo/client_internal.go, xrp/block_scanner.go,
// gaia/cosmos_block_scanner.go), so on a stable-fee chain - XRP, Cosmos, TRON, precisely
// the chains this feature exists to turn on - there may be exactly one voter, written
// once and never refreshed. Any bar measured on voter age is therefore unsatisfiable
// there, not merely strict. On a volatile-fee chain the latest voter is replaced every
// few blocks, each by construction signed by a supermajority of the then-active set.
//
// The filter to activeNodes establishes who the attesters ARE, not that their
// attestation is still current - a node that scanned the chain a year ago, is still
// active, and has since dropped the client from its bifrost config counts the same as
// one scanning it now. G6a is what supplies currency, by deferring to the most recent
// keygen vote; this function deliberately supplies only identity. It also returns the
// height the voter reached consensus at, which is what G6a dates the proof by (0 when
// there is no usable voter).
//
// Known limit - the attester set cannot be refreshed on demand. Since a stable-fee chain
// posts a fee only when the rate changes and lastFee is per-process, the set is in
// practice frozen at the validators active when the fee last reached consensus: nodes
// churning in afterwards never join it (a standby node's MsgNetworkFee is rejected by
// isSignedByActiveNodeAccounts), so G6b and G7 decay monotonically across churns. Fine
// for the primary flow, where activation follows the first fee consensus immediately,
// but the guarded recovery after a keygen drop (G6a) may find the proof already
// unsatisfiable by the time it is needed. Where the scanner posts on a period-aligned height (XRP, Cosmos) a
// coordinated bifrost restart refreshes it; TRON has no alignment and so no
// operator-driven refresh at all - see docs/new-chains/new-chain-process.md.
func chainAttesters(ctx cosmos.Context, k keeper.Keeper, chain common.Chain, activeNodes NodeAccounts) (map[string]bool, int64) {
	attesters := make(map[string]bool, len(activeNodes))
	voter, found, err := k.GetLatestObservedNetworkFeeVoter(ctx, chain)
	if err != nil {
		ctx.Logger().Error("fail to get latest network fee voter", "chain", chain, "error", err)
		return attesters, 0
	}
	if !found {
		return attesters, 0
	}
	// BlockHeight is stamped only by the attestation that carried the voter to a
	// supermajority, so an unfinished vote is not proof of anything.
	if !voter.Chain.Equals(chain) || voter.BlockHeight <= 0 {
		return attesters, 0
	}

	isActive := make(map[string]bool, len(activeNodes))
	for _, na := range activeNodes {
		isActive[na.NodeAddress.String()] = true
	}
	for _, addr := range voter.GetSigners() {
		if isActive[addr.String()] {
			attesters[addr.String()] = true
		}
	}
	return attesters, voter.BlockHeight
}

// advanceLatestNetworkFeeVoter points chainAttesters at a voter that just reached
// consensus, on every fee consensus, so activation never has to scan the chain's
// never-pruned voter history. The pointer only moves forward in chain height: a voter
// for an older height can still complete late - a returning or syncing node re-reports
// an old block, completing a vote its other signers cast long ago - and its consensus
// height would otherwise date that old observation after a keygen drop that came in
// between, passing G6a on signatures that predate the drop. LastChainHeight is not the
// bound, because observed inbounds advance it too and an ordinary fee vote finishing a
// block behind them would never move the pointer. Fee votes for the same height tie
// forward, so a changed rate at one height still moves it.
func advanceLatestNetworkFeeVoter(ctx cosmos.Context, k keeper.Keeper, voter ObservedNetworkFeeVoter) {
	current, found, err := k.GetLatestObservedNetworkFeeVoter(ctx, voter.Chain)
	if err != nil {
		// an unreadable record cannot bound anything; replace it
		ctx.Logger().Error("fail to get latest network fee voter", "chain", voter.Chain, "error", err)
	} else if found && voter.ReportBlockHeight < current.ReportBlockHeight {
		return
	}
	k.SetLatestObservedNetworkFeeVoterID(ctx, voter.Chain, voter.ID())
}

// chainActivationReady applies the objective gates. On success it also returns the set
// of node addresses that proved the chain observable, so the retiring-vault pass can
// apply the same keysign bar without repeating the voter lookup. The returned string
// names the failing gate, for logging only.
func chainActivationReady(ctx cosmos.Context, k keeper.Keeper, chain common.Chain, active Vaults, activeNodes NodeAccounts, retiring Vaults) (bool, map[string]bool, string) {
	// G1: THORChain is implicit, and XMR is FROST/monovault-only - its address
	// needs PubKeyFrost, which only XMRMonovaultKeygen produces.
	if chain.IsTHORChain() || chain.Equals(common.XMRChain) {
		return false, nil, "chain not eligible"
	}

	// G2: a valid network fee means ObservedNetworkFeeVoter reached a 2/3
	// supermajority. Note GetNetworkFee never errors on absence - it returns a
	// zero-valued fee with a nil error - so gate on Valid(), never on the error.
	nf, err := k.GetNetworkFee(ctx, chain)
	if err != nil {
		return false, nil, "fail to get network fee"
	}
	if nf.Valid() != nil {
		return false, nil, "no network fee consensus"
	}

	// G3: the observation pipeline is producing heights. Written by
	// processNetworkFeeAttestation on fee consensus, before the chain is on any vault.
	height, err := k.GetLastChainHeight(ctx, chain)
	if err != nil || height <= 0 {
		return false, nil, "no observed chain height"
	}

	// G4: stamping a halted chain would hand it a network-wide churn kill switch
	// (manager_validator_current.go aborts rotation on any halted active chain that
	// still holds funds).
	if k.IsChainHalted(ctx, chain) {
		return false, nil, "chain halted"
	}

	// G5: an EVM chain needs its router before it can be advertised. GetChainContracts
	// silently omits an empty or unreadable contract, so without this the chain lands in
	// vault.Chains and queryInboundAddresses publishes it with router "" - bifrost will
	// not recognise router deposits, leaving the token path dead while the chain reads
	// as live. RouterUpgradeController cannot bootstrap an initial contract, so a
	// governance ordering mistake is enough to reach this.
	if chain.IsEVM() {
		cc, err := k.GetChainContract(ctx, chain)
		if err != nil {
			return false, nil, "fail to get chain contract"
		}
		if cc.IsEmpty() {
			return false, nil, "evm chain has no router contract"
		}
	}

	// The nodes that proved the chain observable, restricted to those still active. See
	// chainAttesters for how they are found and what that does and does not prove.
	signed, _ := chainAttesters(ctx, k, chain, activeNodes)

	// G6b: the proof still holds across the network as it stands today. Same ceil(2n/3)
	// bar ObservedNetworkFeeVoter.HasConsensus applies, but recomputed from the filtered
	// attester set, so a quorum assembled by validators who have since churned out - or
	// one propped up by members who have gone standby - no longer clears it.
	if !HasSuperMajority(len(signed), len(activeNodes)) {
		return false, nil, fmt.Sprintf("readiness proof lacks a current supermajority: %d of %d active nodes",
			len(signed), len(activeNodes))
	}

	// G6a: a chain a keygen dropped never comes back on a fee proof alone. It is
	// re-stamped only through the guarded recovery: with every user deposit path on the
	// chain held by its chain-specific halt, so the address is published as halted, and the
	// operator lifts the holds once a post-drop probe shows the chain is scanned again
	// (docs/new-chains/new-chain-process.md). Checked after G6b so a missing proof is
	// reported as missing rather than as a drop.
	//
	// vault.Chains is written at keygen from TssVoter.ConsensusChains(), a vote over the
	// chains each bifrost reports it is configured to run (keygenChainsForType: every
	// chain not Disabled or OptToRetire). So when a churn replaces a vault serving the
	// chain with one that does not, members reported they no longer run it: operators
	// disabled it in bifrost, say. No fee proof can show they run it again. A proof that
	// reached consensus after the drop may still carry signatures cast before it - a
	// MsgNetworkFeeQuorum batch is signed off-chain and can be delivered after the churn,
	// and the signed fee payload has no epoch to tell - so dating the proof against the
	// drop cannot establish that a supermajority scans the chain now. Only a fresh
	// observation of a transaction that did not exist before the drop does, which is what
	// the operator probe is.
	//
	// The drop is recorded by RotateVault (SetChainDroppedHeight) when it retires the
	// vault that served the chain, dated by the replacement's keygen height, so the
	// evidence outlives that vault's migration; genesis carries the record. A retiring
	// vault still holding the chain beside a newer active vault without it is read as the
	// same evidence (keygenDropHeight). Rotations that predate the record are covered by
	// Migrate22to23, which persists that reading at upgrade, before migration can mark the
	// vault inactive.
	//
	// Only a drop counts. A first activation is not held to it even when the active
	// vault's keygen postdates the proof: the keygen vote finalizes on the first 2/3 of
	// reports, so one early reporter without the client is enough to leave a chain off a
	// vault (see refreshInitVaultChains). For a chain never served that is the default
	// state this path exists to change, not a reversal. Nor does a stale record apply once
	// every active vault carries the chain again, by keygen or by activation.
	//
	// The holds are the per-chain keys chainDepositPathsOpen lists: Halt<CHAIN>Trading for
	// swaps and liquidity adds, HaltSecuredDeposit-<CHAIN> and HaltTradeDeposit-<CHAIN> for
	// secure+ and trade+, and no positive EnableSwitch-<CHAIN>-<SYMBOL>. Global halts do
	// not count: they are lifted for reasons unrelated to this chain, which would reopen its
	// deposits without anyone checking it is scanned. None of the holds touch migration,
	// signing or the churn - the churn stop in ValidatorMgr.BeginBlock reads IsChainHalted -
	// so a drop that stranded funds on a retiring vault recovers the same way: the re-stamp
	// gives migrateFunds its target and the funds move while deposits stay held. An
	// orderly chain removal is ragnarok first, which empties the vaults, so nothing is
	// stranded there.
	//
	// A fresh proof attests observability, not intent: OptToRetire leaves the client
	// running and posting fees, so a chain retired that way, and never dropped by a keygen,
	// is re-enabled by its next fee consensus for as long as the mimir stays set. Unset the
	// mimir to retire a chain. The signal is deliberately drawn from the vaults rather than
	// from the mimir's effective height: that value is routinely backdated to 1 to mean
	// "now", so it cannot date the operator's intent.
	lacking := false
	for _, vault := range active {
		if !isChainActivationExempt(vault) && !vault.HasChain(chain) {
			lacking = true
			break
		}
	}
	if lacking {
		droppedAt := keygenDropHeight(chain, active, retiring)
		recorded, err := k.GetChainDroppedHeight(ctx, chain)
		if err != nil {
			return false, nil, fmt.Sprintf("fail to get chain dropped height: %s", err)
		}
		droppedAt = max(droppedAt, recorded)
		if droppedAt > 0 {
			openPaths, err := chainDepositPathsOpen(ctx, k, chain)
			if err != nil {
				return false, nil, fmt.Sprintf("fail to read deposit halts: %s", err)
			}
			if len(openPaths) > 0 {
				return false, nil, fmt.Sprintf("chain dropped by keygen at %d; it returns only through guarded recovery: set %s to re-stamp it with deposits held",
					droppedAt, strings.Join(depositHoldSettings(openPaths), ", "))
			}
		}
	}

	// G7: every eligible active vault must derive an address *and* hold enough
	// chain-capable members to sign for it. The network-wide quorum in G6b is not sufficient
	// here: with multiple Asgards it can be concentrated outside one vault, and TSS
	// keysign needs a supermajority of *that vault's* membership. Publishing an inbound
	// address for a vault that cannot assemble a keysign party would strand deposits.
	eligible := 0
	for _, vault := range active {
		if isChainActivationExempt(vault) {
			continue
		}
		eligible++
		if _, err := vault.GetAddress(chain); err != nil {
			return false, nil, fmt.Sprintf("vault %s cannot derive address", vault.PubKey)
		}
		if ok, reason := vaultHasChainKeysignQuorum(ctx, k, vault, signed); !ok {
			return false, nil, reason
		}
	}
	if eligible == 0 {
		return false, nil, "no eligible active vaults"
	}

	return true, signed, ""
}

// chainDepositPathsOpen returns, for each user deposit path on the chain that credits
// the sender and is not currently held, the chain-specific mimir key that would hold it -
// empty when every such path is held. It backs the guarded recovery of a dropped chain
// in chainActivationReady, which publishes an inbound address no supermajority is shown to
// still scan, so it must not leave any path open that credits a user:
//   - swaps and liquidity adds (and savers), refunded under IsTradingHalt;
//   - secure+ (and STABLE+), refused by validateSecuredAssetDeposit;
//   - trade+, refused by TradeAccountDepositHandler.checkHalt;
//   - asset switches (EnableSwitch-<CHAIN>-<SYMBOL>), which mint the native token to the
//     sender and are not touched by any halt: any positive switch value counts as open,
//     including one scheduled for a later height, since it would enable the switch with
//     no further check once that height passes. It is reported by its EnableSwitch key.
//
// Only the per-chain keys count. A global halt (HaltTrading, HaltSecuredGlobal, trade
// accounts disabled) also holds these paths, but it is set and lifted for reasons that
// have nothing to do with this chain, and lifting it would silently reopen deposits here
// before anyone has checked that the chain is scanned again.
//
// Donations credit the pool, not the sender, and withdrawals or TCY claims sent as L1
// dust move nothing in; neither is a deposit stranded by an unscanned chain beyond what
// any inbound to such an address already risks.
func chainDepositPathsOpen(ctx cosmos.Context, k keeper.Keeper, chain common.Chain) ([]string, error) {
	var open []string
	for _, template := range []string{
		constants.MimirTemplateHaltTrading,
		constants.MimirTemplateSecuredAssetHaltDeposit,
		constants.MimirTemplateTradeAssetHaltDeposit,
	} {
		m, err := k.GetMimirWithRef(ctx, template, chain.String())
		if err != nil {
			return nil, err
		}
		if m <= 0 || m > ctx.BlockHeight() {
			open = append(open, fmt.Sprintf(template, chain))
		}
	}
	// Any positive value: SwitchHandler.checkEnabled enables the switch once the height
	// passes, so a scheduled switch would reopen deposits after the re-stamp. switchMap is
	// iterated in sorted key order so the reported list is deterministic.
	for _, key := range slices.Sorted(maps.Keys(switchMap)) {
		asset, err := common.NewAsset(key)
		if err != nil || !asset.Chain.Equals(chain) {
			continue
		}
		m, err := k.GetMimirWithRef(ctx, constants.MimirTemplateSwitch, asset.Chain.String(), asset.Symbol.String())
		if err != nil {
			return nil, err
		}
		if m > 0 {
			open = append(open, fmt.Sprintf(constants.MimirTemplateSwitch, asset.Chain, asset.Symbol))
		}
	}
	return open, nil
}

// seedLatestNetworkFeeVoters gives each chain with no latest-voter pointer the voter
// behind its stored fee, when that voter can be found without scanning the voter store,
// which is never pruned. It backs Migrate22to23: fee consensus before the upgrade wrote
// no pointer, so without this a stable-fee chain (TRON has no operator-driven refresh)
// would have no readiness proof until its fee changed, which could leave a dropped chain
// unrecoverable under its deposit holds. The candidate is keyed by the stored fee and the
// chain's last observed height, which is the voter's report height when fee consensus
// was the last writer of that height; when an observed inbound wrote it last the lookup
// misses and the chain keeps waiting for a fresh fee consensus, as before. Only a voter
// that reached consensus is used, through advanceLatestNetworkFeeVoter.
func seedLatestNetworkFeeVoters(ctx cosmos.Context, k keeper.Keeper) error {
	for _, chain := range common.AllChains {
		if chain.IsTHORChain() {
			continue
		}
		if _, found, err := k.GetLatestObservedNetworkFeeVoter(ctx, chain); err != nil || found {
			continue
		}
		nf, err := k.GetNetworkFee(ctx, chain)
		if err != nil {
			return fmt.Errorf("fail to get %s network fee: %w", chain, err)
		}
		if nf.Valid() != nil || nf.TransactionFeeRate > math.MaxInt64 || nf.TransactionSize > math.MaxInt64 {
			continue
		}
		height, err := k.GetLastChainHeight(ctx, chain)
		if err != nil {
			return fmt.Errorf("fail to get %s last chain height: %w", chain, err)
		}
		if height <= 0 {
			continue
		}
		voter, err := k.GetObservedNetworkFeeVoter(ctx, height, chain, int64(nf.TransactionFeeRate), int64(nf.TransactionSize))
		if err != nil {
			return fmt.Errorf("fail to get %s network fee voter: %w", chain, err)
		}
		if voter.BlockHeight <= 0 || len(voter.Signers) == 0 {
			continue
		}
		advanceLatestNetworkFeeVoter(ctx, k, voter)
	}
	return nil
}

// depositHoldSettings pairs each open path from chainDepositPathsOpen with the value that
// holds it: 1 for a halt, 0 for an asset switch, which is held by turning it off.
func depositHoldSettings(openPaths []string) []string {
	settings := make([]string, 0, len(openPaths))
	for _, key := range openPaths {
		value := "1"
		if strings.HasPrefix(key, strings.SplitN(constants.MimirTemplateSwitch, "%", 2)[0]) {
			value = "0"
		}
		settings = append(settings, key+"="+value)
	}
	return settings
}

// keygenDropHeight reads a keygen drop off the vault set itself: the keygen height of the
// newest active vault that left the chain off while an older retiring vault still carries
// it, 0 if there is none. The evidence lasts only until migration marks that retiring
// vault inactive.
func keygenDropHeight(chain common.Chain, active, retiring Vaults) int64 {
	// Newer than any holder is newer than the oldest one.
	oldestHolder := int64(-1)
	for _, retired := range retiring {
		if isChainActivationExempt(retired) || !retired.HasChain(chain) {
			continue
		}
		if oldestHolder < 0 || retired.BlockHeight < oldestHolder {
			oldestHolder = retired.BlockHeight
		}
	}
	if oldestHolder < 0 {
		return 0
	}
	droppedAt := int64(0)
	for _, vault := range active {
		if isChainActivationExempt(vault) || vault.HasChain(chain) {
			continue
		}
		if vault.BlockHeight > oldestHolder {
			droppedAt = max(droppedAt, vault.BlockHeight)
		}
	}
	return droppedAt
}

// recordVaultChainDrops persists every drop keygenDropHeight can read off the current
// vault set, for rotations that ran before RotateVault recorded drops itself. Without it
// such a drop is lost as soon as migration marks the drained retiring vault inactive,
// and a still-set enable mimir re-stamps the chain from the older proof the next block.
// Only ever raises a record, so it cannot weaken one RotateVault wrote.
func recordVaultChainDrops(ctx cosmos.Context, k keeper.Keeper) error {
	active, err := k.GetAsgardVaultsByStatus(ctx, ActiveVault)
	if err != nil {
		return fmt.Errorf("fail to get active vaults: %w", err)
	}
	retiring, err := k.GetAsgardVaultsByStatus(ctx, RetiringVault)
	if err != nil {
		return fmt.Errorf("fail to get retiring vaults: %w", err)
	}
	// AllChains is a fixed array, and the only chains activation can ever stamp.
	for _, chain := range common.AllChains {
		if chain.IsTHORChain() {
			continue
		}
		droppedAt := keygenDropHeight(chain, active, retiring)
		if droppedAt == 0 {
			continue
		}
		recorded, err := k.GetChainDroppedHeight(ctx, chain)
		if err != nil {
			return fmt.Errorf("fail to get %s dropped height: %w", chain, err)
		}
		if droppedAt > recorded {
			k.SetChainDroppedHeight(ctx, chain, droppedAt)
			ctx.Logger().Info("recorded keygen chain drop", "chain", chain, "height", droppedAt)
		}
	}
	return nil
}

// vaultHasChainKeysignQuorum reports whether enough of the vault's own members proved
// the chain observable to clear a TSS keysign.
//
// Only members in the party bifrost will actually sign with count. queryKeysignParty
// narrows the membership through keysignPolicyForVaultMembers - forced-to-leave members
// are dropped, and jailed ones are dropped whenever enough clean members remain - and
// bifrost treats that set as authoritative, so an attester outside it cannot help sign.
// The bar itself is still taken from the full membership, as queryKeysignParty does.
//
// requiredSigners is ceil(2n/3), the same figure as conversion.GetThreshold(n)+1. It is
// computed in integers here because GetThreshold reaches for math.Ceil on a float, which
// has no place in EndBlock consensus code.
func vaultHasChainKeysignQuorum(ctx cosmos.Context, k keeper.Keeper, vault Vault, signed map[string]bool) (bool, string) {
	members := vault.GetMembership()
	if len(members) == 0 {
		return false, fmt.Sprintf("vault %s has empty membership", vault.PubKey)
	}
	requiredSigners := (2*len(members) + 2) / 3

	// Fail closed on every read: a party that cannot be computed cannot be proved.
	party := members
	filteringDisabled, err := tssSignerFilteringDisabled(ctx, k)
	if err != nil {
		return false, fmt.Sprintf("fail to get tss signer filtering mimir: %s", err)
	}
	if !filteringDisabled {
		policy, err := keysignPolicyForVaultMembers(ctx, k, members, requiredSigners)
		if err != nil {
			return false, fmt.Sprintf("vault %s cannot form a keysign party: %s", vault.PubKey, err)
		}
		party = policy.signers
	}

	capable := 0
	for _, pk := range party {
		addr, err := pk.GetThorAddress()
		if err != nil {
			// Fail closed: an unreadable member counts as incapable, never as capable.
			ctx.Logger().Error("fail to get thor address for vault member",
				"pub_key", pk, "vault", vault.PubKey, "error", err)
			continue
		}
		if signed[addr.String()] {
			capable++
		}
	}

	if capable < requiredSigners {
		return false, fmt.Sprintf("vault %s below keysign threshold: %d of %d signing-party members proved the chain, %d required",
			vault.PubKey, capable, len(party), requiredSigners)
	}
	return true, ""
}

// isChainActivationExempt reports whether a vault must be left alone. The XMR
// monovault is pinned to {THOR, XMR} by xmrMonovaultChains(); adding a third chain
// would break keygenMatchesVault, which discriminates keygen families on
// HasChain(XMR), and the monovault accounting in the validator manager.
func isChainActivationExempt(vault Vault) bool {
	return vault.HasChain(common.XMRChain)
}

// stampChainsOnVaults converges every eligible vault onto the same chain set.
//
// Converge rather than append: a vault may already hold a chain via AddFunds (which
// appends on observing a coin for an unknown chain), in append order. A per-vault
// "append if missing" would skip exactly that vault, leaving it with a divergent
// ordering while its siblings get normalised.
func stampChainsOnVaults(ctx cosmos.Context, mgr Manager, chains common.Chains, active, retiring Vaults, proved map[common.Chain]map[string]bool) error {
	k := mgr.Keeper()

	pending := make(Vaults, 0, len(active)+len(retiring))
	changed := false

	// Active vaults are all-or-nothing on the gate, which chainActivationReady has
	// already applied: a partially stamped set would publish an inbound address for a
	// vault that cannot sign, and leaves Asgards asymmetric.
	for _, vault := range active {
		if isChainActivationExempt(vault) {
			continue
		}
		updated, dirty := applyChainsToVault(ctx, k, vault, chains)
		pending = append(pending, updated)
		changed = changed || dirty
	}

	// Retiring vaults are best-effort. They still sign migrations and outbounds, and
	// bifrost matches their address on any chain its client runs, so keeping them in
	// step keeps solvency and outbound routing coherent. But they must not be able to
	// block activation: a stale retiring vault on sub-dust, or one missing PubKeyEddsa,
	// would otherwise hold the chain back forever.
	for _, vault := range retiring {
		if isChainActivationExempt(vault) {
			continue
		}
		addable := make(common.Chains, 0, len(chains))
		for _, chain := range chains {
			if _, err := vault.GetAddress(chain); err != nil {
				ctx.Logger().Info("skipping retiring vault that cannot address chain",
					"chain", chain, "pub_key", vault.PubKey, "error", err)
				continue
			}
			// Same keysign bar the active vaults cleared. A retiring vault still signs
			// migrations and outbounds, so one whose own members never proved the chain
			// would be handed an address it cannot sign for - the active-vault harm in
			// miniature. Skipped rather than fatal, per the best-effort rule above.
			if ok, reason := vaultHasChainKeysignQuorum(ctx, k, vault, proved[chain]); !ok {
				ctx.Logger().Info("skipping retiring vault below keysign threshold",
					"chain", chain, "pub_key", vault.PubKey, "reason", reason)
				continue
			}
			addable = append(addable, chain)
		}
		if len(addable) == 0 {
			continue
		}
		updated, dirty := applyChainsToVault(ctx, k, vault, addable)
		pending = append(pending, updated)
		changed = changed || dirty
	}

	if !changed {
		return nil
	}

	// All-or-nothing has to survive a failed write, not just a failed gate. SetVault can
	// error (keeper_vault.go, via the asgard index writers), NetworkMgr.EndBlock only
	// logs what this returns, and there is no enclosing cache - so writing straight
	// through would leave one Asgard advertising an inbound address for the chain while
	// its sibling does not, which is the asymmetry the gate exists to prevent.
	cacheCtx, commit := ctx.CacheContext()
	stamped := make([]string, 0, len(pending))
	for _, vault := range pending {
		if err := k.SetVault(cacheCtx, vault); err != nil {
			return fmt.Errorf("fail to set vault %s: %w", vault.PubKey, err)
		}
		// Index the vault's address on the newly stamped chains, as RotateVault
		// does for its chains, so blank-memo vault-to-vault inbounds on them are
		// recognised as internal.
		storeVaultAddressMappings(cacheCtx, k, vault)
		stamped = append(stamped, vault.PubKey.String())
	}
	commit()

	// ponytail: log only, no event. EventSecurity is the obvious candidate but every
	// other emitter uses it for an anomaly, and tools/events pages the security channel
	// on EndBlock ones - a planned activation must not read as an incident. The
	// set_mimir event already records the intent on-chain. A dedicated event type would
	// mean proto changes; add one if operators need this machine-readable.
	ctx.Logger().Info("chains activated on live vaults",
		"chains", chains.Strings(), "vaults", strings.Join(stamped, ","))

	return nil
}

// applyChainsToVault returns the vault with chains present and its chain set in
// canonical form, plus whether anything actually changed. Also refreshes the
// router: the churn-time refresh in migrateFunds only fires when Routers is nil,
// so a live vault would otherwise never pick up a new EVM chain's contract.
func applyChainsToVault(ctx cosmos.Context, k keeper.Keeper, vault Vault, chains common.Chains) (Vault, bool) {
	target := sortChainsForVault(append(vault.GetChains(), chains...).Distinct())
	dirty := false

	if !slices.Equal(vault.Chains, target.Strings()) {
		vault.Chains = target.Strings()
		dirty = true
	}

	// Populate only a router the vault is missing, never replace one it already has.
	// A vault's router is pinned for its lifetime and rolls over at churn -
	// migrateFunds refreshes Routers only when nil, and RouterUpgradeController
	// deliberately leaves live vaults on the old address (its test asserts exactly
	// that). Overwriting here would break that invariant every time a chain with an
	// Enable<CHAIN>Chain mimir still set later has its router upgraded: the mimir
	// persists, so this pass runs forever. Worse on a retiring vault, where it would
	// point ERC20 migrations at a contract that never held that vault's funds.
	for _, cc := range k.GetChainContracts(ctx, chains) {
		existing := vault.GetContract(cc.Chain)
		if !existing.IsEmpty() {
			continue
		}
		vault.UpdateContract(cc)
		dirty = true
	}

	return vault, dirty
}

// sortChainsForVault puts a chain set in the same canonical form that
// TssVoter.ConsensusChains produces, so vault.Chains has one representation
// regardless of which producer wrote it.
func sortChainsForVault(chains common.Chains) common.Chains {
	sort.SliceStable(chains, func(i, j int) bool {
		return chains[i].String() < chains[j].String()
	})
	return chains
}
