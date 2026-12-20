# TRON signer-cache recovery

TRON recovery requires an expired signer-cache entry and
`SkipSignerCacheTRON > 0`. Set `BIFROST_CHAINS_TRON_SOLIDITY_API_HOST`
(`bifrost.chains.tron.solidity_api_host`) to the solidity HTTP API base URL.
Node-launcher sets it to `http://tron-daemon:8091`; the ordinary API remains on
port 8090 for scanning, transaction construction and broadcast. JSON-RPC keeps
its separate endpoint.

The setting is optional and defaults to empty. When it is missing, or the
endpoint is unavailable, failed-payment recovery stays blocked. Bifrost never
falls back to a latest-head receipt. The solidity endpoint must serve
`/walletsolidity/gettransactioninfobyid`. A matching receipt at a positive block
height must explicitly report `result: FAILED` and a recognized execution failure.
Successful execution, missing history, empty responses, unknown results and RPC
errors keep the payment blocked. A single empty lookup does not prove absence.
The scanner continues to use latest-head receipts for gas accounting.

Local signing and broadcasting are serialized by the cross-vault payment cache
identity, including saved signed retries. Locks exist only while a caller holds
or waits for them; unrelated payments do not share a lock. Existing UTXO vault
locks still cover consolidation and ordinary outbounds. Local lock acquisition
order does not establish network-wide keysign order; conflicting cross-vault
attempts may still require timeout and retry under existing scheduling rules.

The failed cache entry remains until an accepted replacement is recorded. A
checkpoint matching the proven failed transaction is retired locally without an
automatic observation; THORChain still owns the owed outbound and its rescheduling.
A distinct checkpoint keeps its exact bytes, including after partial signature
exposure. This applies to user outbounds and scheduled internal vault transfers.
TRON has no consolidation scheduler; UTXO consolidation decisions are unchanged.

Saved signed payloads bypass `SignTx`. Bifrost verifies the signed transaction
ID against `raw_data_hex` before submission. The locally verified ID identifies
the payment even if a node reports a different ID. Broadcast retry also checks
whether a duplicate is positively proven failed before treating it as accepted.
Such failures retire the local attempt without renewing its cache or emitting its
sign-time observation as success.

If an accepted transaction conflicts with a different cached transaction, the
previous transaction must be positively proven failed before replacing its record.
Otherwise Bifrost persists a non-expiring conflict hold and reports
`reconciliation required`. The hold survives restart and blocks fresh signing
for this payment on the affected node. The signer retires the accepted local
attempt without treating it as a successful observation. Even a temporary RPC
failure during a conflict can require reconciliation. `SkipSignerCacheTRON`
only applies after cache expiry.

A routine recovery reuses the solidified failure verified under the same
payment lock. The proof is valid only for the unchanged cache record and the
exact replacement transaction ID. Saved signed retries skip `SignTx` and
require a new receipt lookup before replacing an expired payment.

Before submitting a TRON or XRP transaction, the signer saves the transaction
ID, signed bytes and a cross-vault guard in one synchronous queue write. If
that write fails, the signer stops before submission. An explicit rejection
such as TRON `SERVER_BUSY` allows a retry of the same bytes. A timeout,
truncated reply or provisional XRP result keeps the guard across vaults.
While signing is allowed and the original window remains open, the same
signer retries the exact signed bytes on the next pass. A later rejection
cannot undo an earlier uncertain submission. A validated XRP failure or
proof that a different payout consumed the sequence lets THORChain reschedule
the payment. A missing receipt alone leaves the guard in place.

After acceptance with a failed cache write, the next pass repairs only the
cache. A restart or closed signing window also restricts pending submissions
to cache repair. A signing halt never lets a pending submission be broadcast.
While the halt can be read, the submission is held with its guard until the
halt lifts, then retried or repaired as above. If the halt cannot be read, or
starts at the item's own height, a submission that cannot be retried (after a
restart) may be repaired during the halt instead. The signer waits for the
cache database to sync the payment or conflict hold to disk before removing
the queue guard.

During cache repair the client can check an earlier payment's receipt but
never resubmits the pending transaction or reports it as paid. A durable
conflict hold also completes local repair.
A crash immediately before the network call can therefore block an unsent
payment on that node. Check the exact ID and chain history before requesting
reconciliation.

## Reconcile a held payment

1. Find the first `signer cache conflict, reconciliation required` warning in
   the affected Bifrost logs. Record `txout_hash`, `transaction_hash` and
   `previous_owner`. If ownership was unclear, also check `embedded_hash` and
   `forward_hash`. Record the matching outbound from the signer's `tx` log
   fields, including height, inbound hash if present, recipient, asset and
   amount, memo, and vault.
2. Query each ID with `/walletsolidity/gettransactioninfobyid` on a synced TRON
   node that retains the incident's history. Verify the receipt matches the ID
   at a positive block height. Check the actual transfer's recipient, asset and
   amount against the outbound. For TRC-20 transfers, check the token contract
   and transfer event. If either attempt paid, keep the hold and check whether
   THORChain observed that payment. Escalate any missing observation or
   duplicate payment.
3. Before requesting a retry, account for both IDs and any other exposed
   attempts for the same outbound. A matching, solidified execution failure as
   described above proves that attempt did not pay. For an attempt with no
   receipt, verify `raw_data.expiration` in the payload that matches the ID.
   Verify the ID is absent from complete solidified block history, from the
   earliest possible inclusion through a block timestamped after expiration.
   If any result is unresolved, keep the hold and escalate with the evidence
   available.
   See [TRON transaction expiration](https://developers.tron.network/docs/tron-protocol-transaction#expiration-and-timestamps).
4. Once you have proven that no attempt paid or can still pay, verify that the
   exact outbound is still owed on THORChain. Give the Bifrost maintainers the
   affected nodes, outbound details, transaction IDs, and receipt or expiration
   and block evidence. The record is `signed-v6-<CacheHash>` in the affected
   node's TRON scanner database.
   Find it in the `signer-cache` debug logs or use
   [`TxOutItem.CacheHash()`](../../bifrost/thorclient/types/tx_out.go) on the
   logged outbound. The single byte `0x02` marks a conflict. The retained
   `txout-map-v1-` value, receipt mappings and any cancellation companions
   are historical evidence. If the record is unreadable or the stored IDs
   disagree, Bifrost leaves it intact and writes the hold to
   `txout-conflict-v1-<CacheHash>`. This hold takes precedence over all
   original keys. None authorizes release. Even a finalized observation
   cannot restore an owner. Bifrost has no automatic reconciliation or operator
   command to clear this hold. **Never clear these keys manually.** Keep the
   database intact for maintainers to review a targeted repair of the payment
   record and its transaction mappings. Let THORChain handle any retry through normal
   scheduling.

Use the same evidence checks for an ordinary expired cache entry when the
recorded transaction has no receipt. A later solidified execution failure can
still allow automatic recovery with `SkipSignerCacheTRON > 0`. An accepted
transaction that expired without inclusion yields no failed receipt and needs
the same escalation if the outbound remains unpaid.
