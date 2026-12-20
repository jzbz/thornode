package keeperv1

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"

	storetypes "cosmossdk.io/store/types"

	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/constants"
	"gitlab.com/thorchain/thornode/v3/x/thorchain/keeper"
	kvTypes "gitlab.com/thorchain/thornode/v3/x/thorchain/keeper/types"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

type VaultSecurity struct {
	Vault      Vault
	TotalBond  cosmos.Uint
	TotalValue cosmos.Uint
	Diff       cosmos.Int
}

func (k KVStore) setVault(ctx cosmos.Context, key []byte, record Vault) {
	store := k.kvStore(ctx)
	buf := k.cdc.MustMarshal(&record)
	if buf == nil {
		store.Delete(key)
	} else {
		store.Set(key, buf)
	}
}

func (k KVStore) getVault(ctx cosmos.Context, key []byte, record *Vault) (bool, error) {
	store := k.kvStore(ctx)
	if !store.Has(key) {
		return false, nil
	}

	bz := store.Get(key)
	if k.memoDecodeVault(key, bz, record) {
		return true, nil
	}
	if err := k.cdc.Unmarshal(bz, record); err != nil {
		return true, dbError(ctx, fmt.Sprintf("Unmarshal kvstore: (%T) %s", record, key), err)
	}
	return true, nil
}

// GetVaultIterator only iterate vault pools
func (k KVStore) GetVaultIterator(ctx cosmos.Context) cosmos.Iterator {
	return k.getIterator(ctx, prefixVault)
}

// GetMostSecure with given list of vaults, find the vault that is most secure
func (k KVStore) GetMostSecure(ctx cosmos.Context, vaults Vaults, signingTransPeriod int64) Vault {
	vaults = k.SortBySecurity(ctx, vaults, signingTransPeriod)
	if len(vaults) == 0 {
		return Vault{}
	}
	return vaults[len(vaults)-1]
}

// GetMostSecureStrict given list of vaults, find the most secure.
// if the most secure vault's bond is less than securityBps * the vault's asset
// value in rune, it is considered insecure and no vault is returned
func (k KVStore) GetMostSecureStrict(ctx cosmos.Context, vaults Vaults, signingTransPeriod int64) Vault {
	vaultSecurity := k.getSortedVaultSecurity(ctx, vaults, signingTransPeriod)
	if len(vaults) == 0 {
		return Vault{}
	}

	mostSecure := vaultSecurity[len(vaults)-1]
	securityBps := k.GetConfigInt64(ctx, constants.MigrationVaultSecurityBps)

	if securityBps > 0 {
		bondNeeded := common.GetUncappedShare(
			cosmos.NewUint(uint64(securityBps)),
			cosmos.NewUint(10_000),
			mostSecure.TotalValue,
		)
		if mostSecure.TotalBond.LT(bondNeeded) {
			// vault does not meet security threshold
			// this is the most secure, so no vaults are secure
			return Vault{}
		}
	}

	return mostSecure.Vault
}

// GetLeastSecure with given list of vaults, find the vault that is least secure
func (k KVStore) GetLeastSecure(ctx cosmos.Context, vaults Vaults, signingTransPeriod int64) Vault {
	vaults = k.SortBySecurity(ctx, vaults, signingTransPeriod)
	if len(vaults) == 0 {
		return Vault{}
	}
	return vaults[0]
}

// SortBySecurity sorts a list of vaults in an order by how close the total
// value of the vault is to the total bond of the members of that vault. Sorts
// by least secure to most secure. signingTransPeriod is in reference blocks
// (the unscaled constant), as for GetMostSecure, GetMostSecureStrict and
// GetLeastSecure.
func (k KVStore) SortBySecurity(ctx cosmos.Context, vaults Vaults, signingTransPeriod int64) Vaults {
	if len(vaults) <= 1 {
		return vaults
	}

	vaultSecurity := k.getSortedVaultSecurity(ctx, vaults, signingTransPeriod)
	final := make(Vaults, len(vaultSecurity))
	for i, v := range vaultSecurity {
		final[i] = v.Vault
	}

	return final
}

// getNodeStatusBondByPubKey returns the Status and Bond of
// GetNodeAccountByPubKey(ctx, pk), with the same store access (Has, then Get
// of the node account key, through store, the gas-metered store of ctx),
// without copying out the rest of the node account:
// node accounts rarely change, so both are read from the decoding memoized
// under the exact stored bytes, shared with GetNodeAccount and the validator
// listings.
func (k KVStore) getNodeStatusBondByPubKey(ctx cosmos.Context, store storetypes.KVStore, pk common.PubKey) (NodeStatus, cosmos.Uint, error) {
	addr, err := pk.GetThorAddress()
	if err != nil {
		return NodeUnknown, cosmos.ZeroUint(), err
	}
	key := k.GetKey(prefixNodeAccount, addr.String())
	if !store.Has(key) {
		return NodeUnknown, cosmos.ZeroUint(), nil
	}
	bz := store.Get(key)
	if na := nodeAccountDecodeMemo.shared(k, key, bz); na != nil {
		return na.Status, cloneUint(na.Bond), nil
	}
	// bytes that do not decode: the full decode returns the error
	emptyPubKeySet := common.PubKeySet{
		Secp256k1: common.EmptyPubKey,
		Ed25519:   common.EmptyPubKey,
	}
	record := NewNodeAccount(addr, NodeUnknown, emptyPubKeySet, "", cosmos.ZeroUint(), "", ctx.BlockHeight())
	if err := k.cdc.Unmarshal(bz, &record); err != nil {
		return record.Status, record.Bond, dbError(ctx, fmt.Sprintf("Unmarshal kvstore: (%T) %s", &record, key), err)
	}
	return record.Status, record.Bond, nil
}

// unsentWindowKey names, on a TxOutCache, the unsent items of the txout
// heights [lo, hi] as getSortedVaultSecurity collects them.
type unsentWindowKey struct{ lo, hi int64 }

// txOutMemo is a TxOut decoded by getSortedVaultSecurity, with the bytes it
// was decoded from; it is only read.
type txOutMemo struct {
	bz    []byte
	txOut *TxOut
}

// poolMemo is an asset's pool key, and the pool last decoded by getPoolMemo
// with the bytes it was decoded from. The key is built once and never written
// again, as the store may keep the keys it is given.
type poolMemo struct {
	key     []byte
	decoded bool
	bz      []byte
	pool    Pool
}

// getPoolMemo is GetPool with the same store access (Has, then Get of the
// pool key, through store, the gas-metered store of ctx), returning the pool
// decoded earlier from memo when the stored bytes are the same rather than
// unmarshalling them again. Callers share the returned pool's Uints, so they
// must not modify them.
func (k KVStore) getPoolMemo(ctx cosmos.Context, store storetypes.KVStore, asset common.Asset, memo map[common.Asset]*poolMemo) (Pool, error) {
	m := memo[asset]
	if m == nil {
		m = &poolMemo{key: k.GetKey(prefixPool, asset.String())}
		memo[asset] = m
	}
	if !store.Has(m.key) {
		return NewPool(), nil
	}
	bz := store.Get(m.key)
	if m.decoded && bytes.Equal(m.bz, bz) {
		return m.pool, nil
	}
	record := NewPool()
	if err := k.cdc.Unmarshal(bz, &record); err != nil {
		return record, dbError(ctx, fmt.Sprintf("Unmarshal kvstore: (%T) %s", &record, m.key), err)
	}
	m.decoded, m.bz, m.pool = true, bz, record
	return record, nil
}

func (k KVStore) getSortedVaultSecurity(ctx cosmos.Context, vaults Vaults, signingTransPeriod int64) []VaultSecurity {
	vaultSecurity := make([]VaultSecurity, len(vaults))
	// signingTransPeriod is in reference blocks: the window is wall-clock time,
	// so it still covers outbounds scheduled before a block time change
	windowStart := k.RefWindowStart(ctx, signingTransPeriod)

	// recent unsent txout items count towards each vault's value
	h := windowStart
	if h < 1 {
		h = 1
	}
	// Every vault re-reads the pending txout window, as it always has: inside a
	// tx those store reads are gas, and gas_used is consensus-visible. Only the
	// keys, the store and cache lookups and the decoding are shared, the last
	// keyed by the exact bytes read.
	window := k.newTxOutWindow(ctx, h, ctx.BlockHeight())
	txOuts := make(map[int64]txOutMemo)
	getTxOutItems := func(height int64) ([]TxOutItem, error) {
		key, bz, present := window.get(height)
		if !present {
			return nil, nil
		}
		if m, ok := txOuts[height]; ok && bytes.Equal(m.bz, bz) {
			return m.txOut.TxArray, nil
		}
		record := NewTxOut(height)
		if err := k.cdc.Unmarshal(bz, record); err != nil {
			return nil, dbError(ctx, fmt.Sprintf("Unmarshal kvstore: (%T) %s", record, key), err)
		}
		txOuts[height] = txOutMemo{bz: bz, txOut: record}
		return record.TxArray, nil
	}

	// the vaults hold, and the pending window pays out, the same few dozen
	// pools many times over: build each pool key and decode each stored pool
	// once
	pools := make(map[common.Asset]*poolMemo)
	// every member and pool read below goes through one opening of the store
	store := k.kvStore(ctx)

	// With a live TxOutCache (API quotes only) every vault after the first
	// reads the window from the cache, touching no store, so one walk for all
	// vaults makes the same store access: the first vault's walk collects the
	// unsent items, in the order it visits them, and later vaults reuse them.
	// Nothing in this function writes txouts, so the cache stays live
	// throughout. The collected items are kept on the cache for later sorts
	// over the same window: they derive from cached reads only, which a
	// repeat walk would make again without touching the store.
	var unsent []*TxOutItem
	cache := keeper.TxOutCacheFromContext(ctx)
	sharedWindow := cache.Live()
	windowKey := unsentWindowKey{lo: h, hi: ctx.BlockHeight()}
	collected := false
	if memo, ok := cache.Derived(windowKey); sharedWindow && ok {
		unsent, collected = memo.([]*TxOutItem)
	}

	for i, vault := range vaults {
		// get total bond
		totalBond := cosmos.ZeroUint()
		for _, pk := range vault.GetMembership() {
			status, bond, err := k.getNodeStatusBondByPubKey(ctx, store, pk)
			if err != nil {
				ctx.Logger().Error("failed to get node account by pubkey", "error", err)
				continue
			}
			if status == NodeActive {
				totalBond = totalBond.Add(bond)
			}
		}

		// get total value
		totalValue := cosmos.ZeroUint()
		for _, coin := range vault.Coins {
			if coin.IsRune() {
				continue
			} else {
				pool, err := k.getPoolMemo(ctx, store, coin.Asset, pools)
				if err != nil {
					ctx.Logger().Error("failed to get pool", "error", err)
					continue
				}
				totalValue = totalValue.Add(pool.AssetValueInRune(coin.Amount))
			}
		}

		addUnsent := func(item *TxOutItem) {
			toAddress, err := vault.GetAddress(item.Coin.Asset.GetChain())
			if err != nil {
				ctx.Logger().Error("failed to get address of chain", "error", err)
				return
			}
			if item.VaultPubKey.Equals(vault.PubKey) {
				if item.Coin.IsRune() {
					totalValue = common.SafeSub(totalValue, item.Coin.Amount)
				} else {
					var pool Pool
					pool, err = k.getPoolMemo(ctx, store, item.Coin.Asset, pools)
					if err != nil {
						ctx.Logger().Error("failed to get pool", "error", err)
						return
					}
					totalValue = common.SafeSub(totalValue, pool.AssetValueInRune(item.Coin.Amount))
				}
			} else if item.ToAddress.Equals(toAddress) {
				if item.Coin.IsRune() {
					totalValue = totalValue.Add(item.Coin.Amount)
				} else {
					var pool Pool
					pool, err = k.getPoolMemo(ctx, store, item.Coin.Asset, pools)
					if err != nil {
						ctx.Logger().Error("failed to get pool", "error", err)
						return
					}
					totalValue = totalValue.Add(pool.AssetValueInRune(item.Coin.Amount))
				}
			}
		}

		// add recent unsent txout items to totalValue
		if sharedWindow && collected {
			for _, item := range unsent {
				addUnsent(item)
			}
		} else {
			for height := h; height <= ctx.BlockHeight(); height += 1 {
				items, err := getTxOutItems(height)
				if err != nil {
					ctx.Logger().Error("unable to get txout", "error", err)
					continue
				}
				for j := range items {
					if items[j].OutHash.IsEmpty() {
						addUnsent(&items[j])
						if sharedWindow {
							unsent = append(unsent, &items[j])
						}
					}
				}
			}
			collected = true
			if sharedWindow {
				cache.SetDerived(windowKey, unsent)
			}
		}

		if totalValue.GT(totalBond) {
			diff := totalValue.Sub(totalBond).BigInt()
			vaultSecurity[i] = VaultSecurity{
				Vault:      vault,
				TotalBond:  totalBond,
				TotalValue: totalValue,
				Diff:       cosmos.NewIntFromBigInt(diff).MulRaw(-1),
			}
		} else {
			diff := totalBond.Sub(totalValue).BigInt()
			vaultSecurity[i] = VaultSecurity{
				Vault:      vault,
				TotalBond:  totalBond,
				TotalValue: totalValue,
				Diff:       cosmos.NewIntFromBigInt(diff),
			}
		}
	}

	// sort by how far total bond and total value are from each other
	sort.SliceStable(vaultSecurity, func(i, j int) bool {
		return vaultSecurity[i].Diff.LT(vaultSecurity[j].Diff)
	})

	return vaultSecurity
}

// GetPendingOutbounds selects txouts in the outbound and scheduled outbound queues (for deduction to leave only 'available' balances),
// as the amounts of both types of txout items are yet to be deducted from the vault balances.
func (k KVStore) GetPendingOutbounds(ctx cosmos.Context, asset common.Asset) []TxOutItem {
	// GetChain reports THOR for synth, trade, and secured assets, so use the L1
	// chain to retain any EVM/XMR-backed liabilities conservatively.
	return k.getPendingOutbounds(ctx, asset.GetLayer1Asset().Chain, func(item TxOutItem) bool {
		return item.Coin.Asset.Equals(asset)
	})
}

// GetPendingOutboundsByChain is GetPendingOutbounds for every outbound on the
// given chain, whatever its asset. Vault selection uses it to see the gas that
// queued outbounds of other assets on the chain will spend. It reads the same
// store keys as GetPendingOutbounds for any asset on that chain.
func (k KVStore) GetPendingOutboundsByChain(ctx cosmos.Context, chain common.Chain) []TxOutItem {
	return k.getPendingOutbounds(ctx, chain, func(item TxOutItem) bool {
		return item.Chain.Equals(chain)
	})
}

func (k KVStore) getPendingOutbounds(ctx cosmos.Context, chain common.Chain, match func(TxOutItem) bool) []TxOutItem {
	// Windows are measured in wall-clock time via the reference period, so
	// outbounds scheduled before a block time change stay covered until
	// LackSigning reschedules them; without a change these are the plain
	// now - period and now + offset bounds.
	refSigningPeriod := k.GetConfigInt64Ref(ctx, constants.SigningTransactionPeriod)
	standardStartHeight := k.RefWindowStart(ctx, refSigningPeriod)
	if standardStartHeight < 1 {
		standardStartHeight = 1
	}
	// Use the longest period the requested chain can contain.
	startHeight := k.RefWindowStart(ctx, thortypes.MaxTxOutSigningTransactionPeriodForChain(chain, refSigningPeriod))
	if startHeight < 1 {
		startHeight = 1
	}
	// the first height still inside each item period, by reference period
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
	scanEnd := k.RefWindowEnd(ctx, k.GetConfigInt64Ref(ctx, constants.TxOutDelayMax))
	offsetEnd := k.RefWindowEnd(ctx, k.GetConfigInt64Ref(ctx, constants.MaxTxOutOffset))
	var outbounds []TxOutItem
	seen := make(map[string]struct{})
	// The rolling window spans the longest timing class, while each item retains
	// only its own signing period. Durable stale migrate markers are added below.
	appendPendingOutbounds := func(blockOut *TxOut) {
		for i, txOutItem := range blockOut.TxArray {
			// only need to look at the outbounds the caller asked for
			if !match(txOutItem) {
				continue
			}
			// only still outstanding txout will be considered
			if !txOutItem.OutHash.IsEmpty() {
				continue
			}
			if blockOut.Height < itemWindowStart(txOutItem) {
				continue
			}
			itemKey := strconv.FormatInt(blockOut.Height, 10) + "/" + strconv.Itoa(i)
			seen[itemKey] = struct{}{}
			outbounds = append(outbounds, txOutItem)
		}
	}
	walk := k.newTxOutWalk(ctx)
	for height := startHeight; height <= scanEnd; height++ {
		blockOut, err := k.getTxOutWalk(ctx, walk, height)
		if err != nil {
			ctx.Logger().Error("fail to get block tx out", "error", err)
		}
		if height > offsetEnd && (blockOut == nil || len(blockOut.TxArray) == 0) {
			// we've hit our max offset, and an empty block, we can assume the
			// rest will be empty as well
			break
		}
		if blockOut != nil {
			appendPendingOutbounds(blockOut)
		}
	}

	// The migrate lifetime is the raw constant's, as in migrateFunds (the
	// signer's MIGRATE window is based on the same constant): a
	// SigningTransactionPeriod override shortens the rolling window above,
	// not how long a migrate can still be signed and broadcast. That holds
	// for an override of 0 too, which empties the rolling window, so this
	// step does not depend on the Mimir period. It is in reference blocks of
	// wall-clock time, compared with RefBlocksSince below.
	// analyze-ignore(unscaled-config): RefBlocksSince takes reference blocks
	staleMigratePendingBlocks := k.GetConstants().GetInt64Value(constants.SigningTransactionPeriod) * constants.StaleMigratePendingSigningPeriodMultiplier
	refMigrateInterval := sync.OnceValue(func() int64 { return k.GetConfigInt64Ref(ctx, constants.FundMigrationInterval) })
	// Build a unique set of old pending migrate heights before loading txouts.
	// The same height can appear multiple times for multi-asset migration, but
	// processing a txout block more than once would double-deduct availability.
	stalePendingVaultsByHeight := make(map[int64]map[common.PubKey]struct{})
	stalePendingHeights := make([]int64, 0)
	retiring, err := k.GetAsgardVaultsByStatus(ctx, RetiringVault)
	if err != nil {
		ctx.Logger().Error("fail to get retiring vaults for pending outbounds", "error", err)
		return outbounds
	}
	for _, vault := range retiring {
		for _, height := range vault.PendingTxBlockHeights {
			if height < 1 || height >= standardStartHeight {
				continue
			}
			// Pending migrate heights are durable references beyond the rolling
			// signing window. migrateFunds removes one when it schedules the
			// migrate's reissue and marks it stale (types.PendingMigrateLapsed);
			// without migration rounds nothing does, so it lapses at the lifetime
			// rather than reserve funds forever.
			if thortypes.PendingMigrateLapsed(k.RefBlocksSince(ctx, height), staleMigratePendingBlocks, refMigrateInterval) {
				continue
			}
			eligibleVaults, ok := stalePendingVaultsByHeight[height]
			if !ok {
				eligibleVaults = make(map[common.PubKey]struct{})
				stalePendingVaultsByHeight[height] = eligibleVaults
				stalePendingHeights = append(stalePendingHeights, height)
			}
			eligibleVaults[vault.PubKey] = struct{}{}
		}
	}
	// Sort for deterministic accounting. This helper feeds vault-selection logic,
	// so consensus-sensitive callers must not depend on map iteration order.
	sort.Slice(stalePendingHeights, func(i, j int) bool {
		return stalePendingHeights[i] < stalePendingHeights[j]
	})
	for _, height := range stalePendingHeights {
		blockOut, err := k.GetTxOut(ctx, height)
		if err != nil {
			ctx.Logger().Error("fail to get stale pending migrate tx out", "error", err, "height", height)
			continue
		}
		eligibleVaults := stalePendingVaultsByHeight[height]
		for i, txOutItem := range blockOut.TxArray {
			if !match(txOutItem) || !txOutItem.OutHash.IsEmpty() {
				continue
			}
			if _, ok := eligibleVaults[txOutItem.VaultPubKey]; !ok {
				continue
			}
			// Only count the exact migrate item referenced by the durable marker.
			// Other old txouts at the same height should not reserve this vault's funds.
			if !thortypes.IsMigrateMemoForHeight(txOutItem.Memo, height) {
				continue
			}
			itemKey := strconv.FormatInt(blockOut.Height, 10) + "/" + strconv.Itoa(i)
			if _, ok := seen[itemKey]; ok {
				continue
			}
			seen[itemKey] = struct{}{}
			outbounds = append(outbounds, txOutItem)
		}
	}
	return outbounds
}

// SetVault save the Vault object to store
func (k KVStore) SetVault(ctx cosmos.Context, vault Vault) error {
	if vault.IsAsgard() {
		if err := k.addAsgardIndex(ctx, vault.PubKey); err != nil {
			return err
		}
		if !vault.PubKeyEddsa.IsEmpty() {
			if err := k.addAsgardEDDSAIndex(ctx, vault.PubKeyEddsa, vault.PubKey); err != nil {
				return err
			}
		}
		if !vault.PubKeyFrost.IsEmpty() {
			if err := k.addAsgardFrostIndex(ctx, vault.PubKeyFrost, vault.PubKey); err != nil {
				return err
			}
		}
	}

	k.setVault(ctx, k.GetKey(prefixVault, vault.PubKey.String()), vault)
	return nil
}

// VaultExists check whether the given pubkey is associated with a vault
func (k KVStore) VaultExists(ctx cosmos.Context, pk common.PubKey) bool {
	if k.has(ctx, k.GetKey(prefixVault, pk.String())) {
		return true
	}
	eddsaPubKey, err := k.getAsgardEDDSAIndex(ctx, pk)
	if err != nil {
		ctx.Logger().Error("fail to getAsgardEDDSAIndex", err)
		return false
	}
	if !eddsaPubKey.IsEmpty() {
		return true
	}
	frostPubKey, err := k.getAsgardFrostIndex(ctx, pk)
	if err != nil {
		ctx.Logger().Error("fail to getAsgardFrostIndex", err)
		return false
	}
	return !frostPubKey.IsEmpty()
}

// GetVault get Vault with the given pubkey from data store
func (k KVStore) GetVault(ctx cosmos.Context, pk common.PubKey) (Vault, error) {
	record := Vault{
		BlockHeight: ctx.BlockHeight(),
		PubKey:      pk,
	}
	ok, err := k.getVault(ctx, k.GetKey(prefixVault, pk.String()), &record)
	if !ok {
		ecdsaPubKey, eddsaErr := k.getAsgardEDDSAIndex(ctx, pk)
		if eddsaErr != nil {
			return record, fmt.Errorf("unable to getAsgardEDDSAIndex for %s: %w", pk, kvTypes.ErrVaultNotFound)
		}
		if !ecdsaPubKey.IsEmpty() {
			return k.GetVault(ctx, ecdsaPubKey)
		}
		frostPubKey, frostErr := k.getAsgardFrostIndex(ctx, pk)
		if frostErr != nil {
			return record, fmt.Errorf("unable to getAsgardFrostIndex for %s: %w", pk, kvTypes.ErrVaultNotFound)
		}
		if !frostPubKey.IsEmpty() {
			return k.GetVault(ctx, frostPubKey)
		}
		return record, fmt.Errorf("vault with pubkey(%s) doesn't exist: %w", pk, kvTypes.ErrVaultNotFound)
	}
	if record.PubKey.IsEmpty() {
		record.PubKey = pk
	}
	// Maintains pre-sdk v0.50 behavior where the current block height is set if the vault's block height is 0
	if record.BlockHeight == 0 {
		record.BlockHeight = ctx.BlockHeight()
	}
	return record, err
}

// HasValidVaultPools check the data store to see whether we have a valid vault
func (k KVStore) HasValidVaultPools(ctx cosmos.Context) (bool, error) {
	iterator := k.GetVaultIterator(ctx)
	defer iterator.Close()
	for ; iterator.Valid(); iterator.Next() {
		var vault Vault
		if !k.memoDecodeVault(iterator.Key(), iterator.Value(), &vault) {
			if err := k.cdc.Unmarshal(iterator.Value(), &vault); err != nil {
				return false, dbError(ctx, "fail to unmarshal vault", err)
			}
		}
		if vault.HasFundsOrDeficit() {
			return true, nil
		}
	}
	return false, nil
}

func (k KVStore) getAsgardIndex(ctx cosmos.Context) (common.PubKeys, error) {
	record := make([]string, 0)
	_, err := k.getStrings(ctx, k.GetKey(prefixVaultAsgardIndex, ""), &record)
	if err != nil {
		return nil, err
	}
	pks := make(common.PubKeys, len(record))
	for i, s := range record {
		pks[i], err = common.NewPubKey(s)
		if err != nil {
			return nil, err
		}
	}
	return pks, nil
}

func (k KVStore) addAsgardIndex(ctx cosmos.Context, pubkey common.PubKey) error {
	pks, err := k.getAsgardIndex(ctx)
	if err != nil {
		return err
	}
	for _, pk := range pks {
		if pk.Equals(pubkey) {
			return nil
		}
	}
	pks = append(pks, pubkey)
	k.setStrings(ctx, k.GetKey(prefixVaultAsgardIndex, ""), pks.Strings())
	return nil
}

func (k KVStore) addAsgardEDDSAIndex(ctx cosmos.Context, pubKeyEDDSA, pubkeyECDSA common.PubKey) error {
	k.setStrings(ctx, k.GetKey(prefixVaultAsgardEDDSAIndex, pubKeyEDDSA.String()), []string{pubkeyECDSA.String()})
	return nil
}

func (k KVStore) getAsgardEDDSAIndex(ctx cosmos.Context, pubKeyEDDSA common.PubKey) (common.PubKey, error) {
	record := make([]string, 0)
	exists, err := k.getStrings(ctx, k.GetKey(prefixVaultAsgardEDDSAIndex, pubKeyEDDSA.String()), &record)
	if err != nil || !exists {
		return common.EmptyPubKey, err
	}
	return common.PubKey(record[0]), nil
}

func (k KVStore) addAsgardFrostIndex(ctx cosmos.Context, pubKeyFrost, pubkeyECDSA common.PubKey) error {
	k.setStrings(ctx, k.GetKey(prefixVaultAsgardFrostIndex, pubKeyFrost.String()), []string{pubkeyECDSA.String()})
	return nil
}

func (k KVStore) getAsgardFrostIndex(ctx cosmos.Context, pubKeyFrost common.PubKey) (common.PubKey, error) {
	record := make([]string, 0)
	exists, err := k.getStrings(ctx, k.GetKey(prefixVaultAsgardFrostIndex, pubKeyFrost.String()), &record)
	if err != nil || !exists {
		return common.EmptyPubKey, err
	}
	return common.PubKey(record[0]), nil
}

func (k KVStore) RemoveFromAsgardIndex(ctx cosmos.Context, pubkey common.PubKey) error {
	pks, err := k.getAsgardIndex(ctx)
	if err != nil {
		return err
	}

	newPks := common.PubKeys{}
	for _, pk := range pks {
		if !pk.Equals(pubkey) {
			newPks = append(newPks, pk)
		}
	}

	k.setStrings(ctx, k.GetKey(prefixVaultAsgardIndex, ""), newPks.Strings())
	return nil
}

// GetAsgardVaults return all asgard vaults
func (k KVStore) GetAsgardVaults(ctx cosmos.Context) (Vaults, error) {
	pks, err := k.getAsgardIndex(ctx)
	if err != nil {
		return nil, err
	}

	var asgards Vaults
	for _, pk := range pks {
		var vault Vault
		vault, err = k.GetVault(ctx, pk)
		if err != nil {
			return nil, err
		}
		if vault.IsAsgard() {
			asgards = append(asgards, vault)
		}
	}

	return asgards, nil
}

// GetAsgardVaultsByStatus get all the asgard vault that have the given status
func (k KVStore) GetAsgardVaultsByStatus(ctx cosmos.Context, status VaultStatus) (Vaults, error) {
	all, err := k.GetAsgardVaults(ctx)
	if err != nil {
		return nil, err
	}

	var asgards Vaults
	for _, vault := range all {
		if vault.Status == status {
			asgards = append(asgards, vault)
		}
	}

	return asgards, nil
}

// DeleteVault remove the given vault from data store
func (k KVStore) DeleteVault(ctx cosmos.Context, pubkey common.PubKey) error {
	vault, err := k.GetVault(ctx, pubkey)
	if err != nil {
		if errors.Is(err, kvTypes.ErrVaultNotFound) {
			return nil
		}
		return err
	}

	if vault.HasFundsOrDeficit() {
		return errors.New("unable to delete vault: it still contains funds or deficit")
	}

	if vault.IsAsgard() {
		if err = k.RemoveFromAsgardIndex(ctx, pubkey); err != nil {
			ctx.Logger().Error("fail to remove vault from asgard index", "error", err)
		}
	}
	// delete the actual vault
	k.del(ctx, k.GetKey(prefixVault, vault.PubKey.String()))
	return nil
}
