# Vault Accounting Invariants

Two invariant routes tie the Asgard vault ledgers (the L1 coins THORChain
believes each vault holds) to what the protocol owes against them. Both are
read-only and run only at query time, at `/thorchain/invariant/<route>`. By
default the regression harness checks every route after each `create-blocks`
op; an op can skip all of them with `skip_invariants`, or named ones with
`skip_invariant_routes`. The simulation watcher polls them. They are not part of
the telemetry invariant sweep. The code is in `x/thorchain/keeper/v1/invariants_backing.go`.

## vault_commitments

Every Asgard vault must hold, on its ledger, at least the coins of the unsigned
outbounds already assigned to it. Outbound vault selection deducts pending
outbounds before assigning another one, so the route only breaks when a path
assigns an outbound without that check, or debits a vault that still has
outbounds committed.

- Every outbound also commits its MaxGas in the chain's gas asset, since the
  vault pays the fee from its gas balance, and the reported amounts include it.
- What breaks the route is the payments' coins plus the MaxGas of token
  payments (an ERC-20 transfer, say), whose fee is never taken from the token.
- A gas-asset payment's own MaxGas is reported but not compared: the line ends
  `(own gas cap, not compared)`. MaxGas is a fee cap, not the fee paid. The
  signer pays the actual fee, and EndBlock can reprice a delayed payment's cap
  above what was reserved when it was queued. A ragnarok or migrate payment of
  a gas asset is queued net of its MaxGas (`prepareTxOutItem` deducts it when no
  outbound fee is taken), so a final sweep commits no more than the balance
  until such a reprice. On XMR `migrateFunds` also leaves a dust buffer, and on
  XRP and SOL an account reserve, so a residual stays on the vault there. This
  trade-off means the route does not catch a path that queues gas-asset
  payments without reserving their fees.
- A token's gas shortfall is reported without breaking only while signing is
  halted on that chain (`HaltSigning<chain>` or `HALTSIGNING`) and the vault has
  a booked deficit in the gas asset. A deficit always raises a security event,
  but signing halts only once the deficit reaches or exceeds the reason's
  threshold: a smaller gas deficit leaves signing enabled, and then the
  shortfall breaks the route. For an outbound's gas deficit (and its
  correction) the threshold is `VaultDeficitGasHaltMaxGasMultiplier` times the
  chain's MaxGas: a multiplier of zero or less never halts, and a MaxGas read
  error halts at any amount. A vault-slash gas deficit always halts. The
  outbound coins themselves are always compared.
- Payments are found wherever they are queued: back to each one's own signing
  period (extended for XMR and EVM token and aggregator payments), and forward
  past empty heights to the scheduled queue's full reach and the coalesced
  reschedule height, each under the larger of the mimir and the constant. That
  is wider than what outbound vault selection deducts, so the route can also
  flag a commitment selection never saw. A payment queued under a mimir larger
  than both the current mimir and the constant, which was then lowered, is out
  of reach until the queue comes back within it. So is a retry coalesced under
  a shorter `RescheduleCoalesceBlocks` that lands beyond the next multiple of a
  longer interval set since.
- A Bitcoin payment with an extended memo also funds memo continuation outputs,
  which are not committed.

## asset_backing

For every L1 asset with a pool, trade or secured depth, or a pending payment,
the coins on active Asgard vault ledgers must cover everything owed in it: the
pool's asset depth and pending inbound, trade and secured depth, queued swaps,
and the unsigned outbounds of active vaults. Surplus is never flagged; a
shortfall is, with no tolerance. Persisted vault deficits are not compared;
they appear only on the line of an asset that is short anyway. Pools on a chain
that no Asgard vault lists, and whose asset no vault has ever carried, are
skipped without a message (that state only exists in hand-written genesis). So
an empty result does not prove that every vault deficit is zero.

A pool with no pool units and no synths in supply owes its asset depth to no
one, so only its pending inbound counts. When the last provider leaves a
gas-asset pool (in a ragnarok, say), the withdraw keeps MaxGas in the pool for
the final outbound's fee. With the pool's RUNE gone, the gas manager cannot
price that fee, so it never takes it from the pool, even though the vault pays
it. The queued payouts are still owed in full.

The gas manager also skips the pool debit for every pool while a network-wide
ragnarok is in progress, and for a pool that fails validation. The vault still
pays the fee, so in those states the route reports that gas as a shortfall:
the vault really does hold less than the pool records.

### During and after a churn

A migration debits the source vault when its outbound is observed and credits
the destination when the inbound is, so between the two observations the coins
are on neither ledger.

- While a vault is retiring, the assets on its chains (those it lists or holds
  coins of) are not measured. The route still checks every other asset. It
  names the skipped ones in a `skipped:` message, so a skipped measurement can
  be told apart from a verified one. Skipping alone leaves `broken` false; a
  shortfall on a measured asset still breaks the route alongside the message.
- Once a source vault has retired, its signed migrate outbounds count as held
  for their own asset until their inbound reaches consensus, while that vault is
  within the extended signing window of its retirement, whether or not another
  vault is still retiring. Windows are measured in reference blocks of
  wall-clock time, as `migrateFunds` measures them, so they hold across a
  `BLOCKTIMEMS` change, and use the larger of the mimir and constant
  `SigningTransactionPeriod`, as `migrateFunds` keeps a migration for the
  constant.

### Known bounded false negative

A migration outbound reorged out after only part of the inbound vote arrived
commits an errata without reverting either voter. On XMR the committed errata
blocks the later destination credit, so the migration stops counting at once.
On every other chain a later inbound can still credit the destination, so the
amount keeps counting as in flight. It stops when the inbound reaches consensus,
or when the source vault leaves the retirement window, the extended signing
period after it turned inactive. Until then, a real shortfall of up to that
amount in that asset is hidden. After that, the shortfall is reported.

### Across a genesis export

Genesis export leaves out the queued outbounds of inactive vaults, so an
in-flight migration from a vault that retired just before the export is not
counted after the import. Until its inbound credits the destination, the route
reports the migrating amount as a shortfall. On XMR the inbound credits the
destination only when it matches a queued migration, so if the export dropped
that record the shortfall stays until the ledgers are corrected. Export keeps a
whole height's outbounds when any of them is still pending on an active vault,
so the record can also survive.
