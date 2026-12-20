# Network Halts

```admonish warning
If the network is halted, do not send funds. The easiest check to do is if `halted = true` on the inbound addresses endpoint.
```

```admonish info
In most cases funds won't be lost if they are sent when halted, but they may be significantly delayed.
```

```admonish danger
In the worse case if THORChain suffers a consensus halt the `inbound_addresses` endpoint will freeze with `halted = false` but the network is actually hard-halted. In this case running a fullnode is beneficial, because the last block will become stale after 6 seconds and interfaces can detect this.
```

Interfaces should provide more feedback to the user what specifically is paused.

There are levels of granularity the network has to control itself and chains in the event of issues. Interfaces need to monitor these settings and apply appropriate controls in their interfaces, inform users and prevent unsupported actions.

All activity is controlled within [Mimir](https://gateway.liquify.com/chain/thorchain_api/thorchain/mimir) and needs to be observed by interfaces and acted upon. Also, see a description of [Constants and Mimir](../mimir.md).

Halt flags are Boolean. For clarity `0` = false, no issues and `> 0` = true (usually 1), halt in effect.

## Halt/ Pause Management

Each chain has granular control allowing each chain to be halted or resumed on a specific chain as required. Network-level halting is also possible.

### Chain Halt Types

The four primary chain-level halts node operators use:

| Halt Type         | Mimir Key             | Example           | Effect                                                                             |
| ----------------- | --------------------- | ----------------- | ---------------------------------------------------------------------------------- |
| **Trading Halt**  | `HALT<CHAIN>TRADING`  | `HALTETHTRADING`  | Stops swaps; inbound observations continue; outbounds processed; Bifrost online    |
| **Signing Halt**  | `HALTSIGNING<CHAIN>`  | `HALTSIGNINGETH`  | Stops outbound signing; outbounds queued; swaps/quotes still active                |
| **Outbound Halt** | `HALTOUTBOUND<CHAIN>` | `HALTOUTBOUNDETH` | Stops external outbounds; churn migrations and consolidations still sign           |
| **Chain Halt**    | `HALT<CHAIN>CHAIN`    | `HALTETHCHAIN`    | Full halt; chain not observed; Bifrost offline; requires majority resync to resume |

```admonish info
When issues arise, halt **both trading and signing**. Halting only signing keeps quoting active, potentially allowing integrations to send funds that won't process.
```

```admonish warning
A chain halt (`HALT<CHAIN>CHAIN`) blocks ALL swap activity involving that chain - including L1, Trade Account, and Secured Asset swaps. Halting the chain also stops all scanning, so should only be used in emergencies (lest the chain scanner fall behind and require significant time to catch up).
```

### XMR Scanner Activation

`HaltScannerXMR` is a Bifrost-only activation switch for the XMR block scanner and spent-reference catch-up. Set it to `0` to explicitly enable scanning. Any positive value pauses scanning. A missing or negative value, or a Mimir lookup error, fails closed and keeps the scanner paused.

This switch does not control keygen admission, enter THORNode's XMR chain-halt path, set the inbound-address `halted` field, or directly pause churn. A paused scanner also blocks normal XMR signing through the scanner-health check. Funded XMR vault migrations can therefore stall, and a retiring vault with funds above dust subsequently blocks churn. An unseeded pool or trading halt does not guarantee that the vault is unfunded; trading halts still permit observations.

Only Bifrost builds containing this scanner gate honor the key. Keep `HaltXMRChain` in effect during deployment until every intended participant runs the same reviewed Bifrost and signer build. Keep `HaltScannerXMR` positive until economic activation is approved, then explicitly vote it to `0`; deleting the key does not enable scanning. Production activation runbooks and node-launcher notes must include this step. Before funding the pool or enabling deposits, confirm that the effective value is `0`, the existing pause checks permit scanning, and the scanner is healthy and progressing.

`HaltScannerXMR` is an operational Mimir. `OperationalVotesMin` defaults to three active-node votes, but the chosen value must also have strictly more votes than every competing value. Three votes are not necessarily sufficient to replace an existing halt; a tie leaves the effective value unchanged.

Operators should monitor the XMR `healthy` field from Bifrost's `/status/scanner` endpoint. A paused scanner reports `healthy: false`, but that health value does not distinguish this switch from other scanner failures. An unset switch is logged only at Debug level. Lookup errors are logged at Error level.

### Chain-Specific Halts (Detailed)

1. **Signing Halt** - Allows inbound transactions but stops the signing of outbound transactions. Outbound transactions are [queued](https://gateway.liquify.com/chain/thorchain_api/thorchain/queue). This is the least impactful halt.
   - Mimir setting: `HALTSIGNING<CHAIN>`, e.g., `HALTSIGNINGETH`
   - Bifrost keeps queued items through the halt and signs them when it lifts, as long as they are still inside their signing window: THORChain's per-item lifetime (`SigningTransactionPeriod`, or 3× for XMR and EVM token or aggregator outbounds; for the signer an aggregator outbound is one that names an aggregator contract, since one with only a target asset or limit is sent and observed as a plain transfer) less the signer's `reschedule_buffer_blocks` (150 by default). As in `LackSigning`, the period is the `SIGNINGTRANSACTIONPERIOD` Mimir when one above 0 is set, so the signer stops before THORChain reschedules the outbound even when the Mimir shortens the period; while the Mimir can't be read, the item waits unsigned. An item gets no window once its own window (that period, or 3× it) is no longer than the buffer as a duration: the period is converted to blocks at the current block time, rounding up, so a period equal to the buffer can still leave a few seconds. A Mimir of `0` is not a short period: `LackSigning` reschedules nothing, so the constant applies. A positive Mimir at or below the buffer therefore stops ordinary outbounds until it is raised, but not XMR or EVM token and aggregator outbounds whose 3× window is still longer than the buffer, nor `MIGRATE`s (which keep the constant), signed XMR payloads or terminal-round retries (below). A churn's migration rounds leave the funds such an item needs in its retiring vault until its own lifetime ends, so a migrate never takes them while the item can still be signed. That reservation is consensus code, so the 3× window for EVM token and aggregator outbounds and a Mimir longer than the constant wait for the same gate as the `MIGRATE` window (below): until then the signer keeps the window it had before, the constant (3× for XMR), and applies only a shorter Mimir. A `MIGRATE` keeps the constant (below). The longer windows below are for items that are only waiting.
     - **Failure clock.** Once an item's signing attempt fails on its own account (a keysign failure, a build or gas error on that item, or an attempt that reached signing and outlived the signer's 5-minute timeout, but not a halt or a pending state), it is dropped one `SigningTransactionPeriod` (3× for XMR), less the buffer, after both its height and that first failure, as before the longer windows existed, so an item that keeps failing does not hold its vault's queue on that chain.
     - A signing halt restarts that clock: a failure before the halt says nothing about the item after it, so a halted item is judged on its longer window alone and resumes on it.
     - Each node records the failure from its own attempts. Where the chain client reports a node that was not selected for the keysign as an error, that node records no failure and keeps the item for the longer window while the failing parties drop it earlier, which can leave a later keysign short of parties until the item clears (a liveness cost, not a slash). The Ethereum and UTXO clients instead report such a node as done, with no signed bytes and no error, so it drops the item at once, as before this change.
     - **`MIGRATE` window.** Once THORChain runs the release that nets pending migrates in solvency for the migrate lifetime (its `/thorchain/constants` then lists `MigrateSigningWindow`), a `MIGRATE` keeps most of THORChain's migrate lifetime instead: `SigningTransactionPeriod` × 9, less the same buffer (2,550 blocks by default). Once a pending migrate is older than `SigningTransactionPeriod` × 10, the churn reissues it at its next migration tick that can (not while that chain is solvency-halted) and marks the old one stale in the same block, so a halt that lifts within the window delays the migration instead of dropping it, and a longer one still waits for that reissue.
     - While this window is open, a `MIGRATE` keysign that fails after its party formed (its blame names a TSS round) does not start the failure clock, nor does an attempt that outlives the 5-minute timeout (a UTXO migrate with many inputs waits on several TSS keysign batches, up to 15 messages each, and can be slow without failing). This is the signer's retry policy: the failure is charged to the party, not the item, so the migrate keeps retrying for the window and holds its vault's queue on that chain meanwhile. A failure to form the party still starts it, since members that built different messages only recover by rebuilding them.
     - **Late migrates.** The window ends a full period plus the buffer before the stale mark so that a late-signed migrate normally confirms and is observed before the reissue. Its fee budget (`MaxGas`) is fixed when it is scheduled. A UTXO migrate is also signed at the scheduled gas rate, so a fee rise since then slows its confirmation. An EVM migrate is priced again at signing, at the current gas price but no less than two thirds of the scheduled rate; if the fixed budget cannot cover that, the client skips the transfer before broadcast and the migrate waits for the reissue. The transfer never reaches the mempool, but an ERC-20 migrate may already have broadcast its router approval (when the allowance check is on and the allowance is short). The approval spends a nonce and gas only if it is mined. On Ethereum the client waits a fixed time after sending it, not for its receipt, so the transfer can be skipped while the approval is still pending; check its receipt. On AVAX, BSC, BASE and POL the client keeps the approval and moves on to the transfer only after a successful receipt, so the transfer stays pending across retries while the approval is unconfirmed. A migrate observed after the mark still matches the item it replaced, so its vault is not slashed, unless the chain state is exported and re-imported (`thornode export`) in between: marking the item stale also clears its pending height, and the export keeps an older txout only while a retiring vault still lists its height, so the marked item can be lost and the late migrate then matches nothing.
     - Solvency nets the old migrate until that mark and the reissue from the same block on, so a migrate broadcast but still unobserved at the mark leaves no gap in which a solvency report could halt the chain. While a chain is solvency-halted its stale migrates are neither marked nor reissued: the halted scanner can't observe them, and a reissue scheduled during the halt would fall after the halt's cutoff, so the halt nets the old migrate at the cutoff instead and can lift. A tick that can't reissue the migrate (no active vault serves the chain, or an EVM gas asset waits for its tokens to leave) leaves it unmarked and netted until one can.
     - The reissue was sized with those funds still on the vault's ledger. A reissue for the rest of the balance (the final migration round) cannot then be paid in full: a UTXO build fails for lack of inputs, an EVM transfer fails to broadcast or reverts (spending gas), and nothing partial is sent. It is dropped and reissued after its own lifetime for what is left. A reissue from an earlier round takes only a fraction of the recorded balance, so it can still fit what is left, and both transfers can land: each matches its own item, so neither is slashed, and the destination is credited for both. Operators reconciling the vault should expect both observations.
     - **Solvency and vault selection.** Solvency checks count a retiring vault's pending migrates until they are reissued, and vault selection reserves their funds until then. With `FundMigrationInterval` at `0` nothing reissues them, so both stop at the lifetime. The lifetime uses the raw `SigningTransactionPeriod` constant, as the signer and the reissue do, whatever a Mimir override of the period says, including `0`.
     - **Signed retries.** The lifetime applies to unsigned attempts only, so dead bytes cannot hold the lane for the whole lifetime: a signed retry keeps the base window. A signed outbound other than a `MIGRATE` is also dropped one `SigningTransactionPeriod` (3× for XMR), less the buffer, after both its height and the height its signing attempt started at, so an EVM token transfer whose bytes cannot land does not hold the lane until 3×; one signed late, after a halt, still gets that span, but never past its 3× window: one first signed 100 blocks before that window ends gets only those 100 blocks. A slow keysign uses part of the span. A record saved before the signer stored that height keeps its base window. A signed `MIGRATE` keeps one base window counted from the height its first broadcast ended at when that broadcast failed (the attempt's start height if that read fails), capped at the same `MIGRATE` window. A failed broadcast or a restart therefore gets the same retry span however late the migrate was signed.
     - A signed XMR payload is exempt from both: Bifrost rebroadcasts it whatever its age, because its durable claim prevents a second signing of the same outbound.
     - **Unreadable gate.** While Bifrost cannot read whether its THORNode lists `MigrateSigningWindow`, an item between its closed-gate window and its extended one (a `MIGRATE` between its base window and the `MIGRATE` window, an EVM token or aggregator outbound past one period, an outbound under a longer Mimir past the constant) is kept unsigned until it can, and one past it is dropped as usual. A signed retry is dropped only once it is stale under both answers; one that is stale only if the window is closed is kept, and not broadcast, until the gate can be read. This assumes the signer could read its clock: every window check first needs the block time and period from `/thorchain/constants`, so while that endpoint can't be read no item is judged at all, and queued items, expired ones included, wait unsigned until it can.
     - A terminal-round retry (a `Round7Retry` marker on a vault that is not inactive) skips these window checks, as before this change, so it can still be rebroadcast while the gate is unreadable.
     - **TRON and Solana.** A TRON or Solana `MIGRATE` keeps only the base window. A TRON transaction expires 20 minutes after its block. Solana's durable-nonce gate learns of a vault's earlier outbounds from the outbound queue, which lists an item only within its base period, so a durable migrate signed later could take the same nonce as a later outbound from that vault; a recent-blockhash migrate expires with its blockhash anyway.
     - Solvency's pending-migrate netting stops for these migrates after the same base window, the raw `SigningTransactionPeriod` constant. The ordinary rolling window still nets them for their own period, as before.
     - **ZEC.** A ZEC `MIGRATE` is limited by its own transaction expiry: at most 40 ZEC blocks after the ZEC height agreed at the item's height, about 500 THORChain blocks at today's ZEC block time. It is shorter if a ZEC network upgrade activates within those 40 blocks, since the expiry is then capped at the block before it, even at a steady block time, and fewer THORChain blocks if an upgrade shortens the ZEC block time. A halt longer than that still drops it on resume, and it waits for the reissue.
   - **Solvency masking.** Solvency nets a retiring vault's pending ZEC `MIGRATE` out for the full migrate lifetime, although it expires sooner. Once it can no longer land, a real shortfall on that vault of up to the migrate's amount goes unreported until the reissue is scheduled or lands. A larger shortfall still halts once what is left of it, after the migrate's amount and its reserved gas are netted out, exceeds the usual permitted solvency gap. The masking is kept on purpose: ZEC expiry counts ZEC blocks, so a cap counted in THORChain blocks could stop netting a migrate that can still land while ZEC blocks run slow, and that would halt a solvent vault.
   - While an active Asgard vault holds a coin on the chain that a migration would have to sign out (any amount of a non-gas token, or more than dust of the gas asset), a signing halt (or `HALTSIGNING`) also pauses the churn, because the churn's migrations could not sign. It only stops a new churn from starting: a churn whose keygen is already scheduled completes as before. Set `PauseChurnOnSigningHalt` to `0` to churn anyway.
2. **Outbound Halt** - Stops value leaving the network while keeping the churn running. Bifrost refuses every outbound to an external address (swaps, refunds, withdrawals, ragnarok) but still signs internal vault-to-vault transfers: a `MIGRATE` or `CONSOLIDATE` memo whose destination is an active or retiring Asgard vault on that chain. Anything else, including Solana durable-nonce provisioning, is blocked. An EVM cancel of a stuck outbound is still signed, because it is a zero-value self-send that moves no value. Bifrost drops a blocked outbound from its signing queue (so it cannot hold up a `MIGRATE` behind it) and THORChain reschedules it after `SigningTransactionPeriod`, but it still counts toward `MaxOutboundAttempts`: when that is above `0` and reached, a swap, refund or ragnarok outbound goes to reverse-swap or treasury recovery instead of waiting for the halt to lift. Raise or clear `MaxOutboundAttempts` before a long halt. It does not pause the churn.
   - Mimir setting: `HALTOUTBOUND<CHAIN>`, e.g., `HALTOUTBOUNDETH`, or `HALTOUTBOUND` for every chain
3. **Liquidity Provider Pause** - Addition and withdrawal of liquidity are suspended but swaps and other transactions are processed.
   - Mimir setting: `PAUSELP<CHAIN>`, e.g., `PAUSELPBCH` for BCH
4. **Trading Halt** - Transactions on external chains are observed but not processed, only [refunds](memos.md#refunds) are given. THORNode's Bifrost is running, nodes are synced to the tip therefore trading resumption can happen very quickly.
   - Mimir setting: `HALT<CHAIN>TRADING`, e.g., `HALTBCHTRADING` for BCH
5. **New-Swap Halt** - New swaps whose source or target is the chain are refused, while swaps already queued stay eligible to execute under the usual scheduling rules: market swaps complete, streaming swaps keep sub-swapping, and limit swaps fill or expire. Use it to drain the swap queue before a full trading halt, and judge the drain from the queue itself rather than a block count. `StreamingSwapMaxLength` and `StreamingSwapMaxLengthNative` (native-to-native swaps) cap how long a streaming swap is scheduled to run, not how long it takes: the advanced swap queue runs no swaps on a pool-cycle block, and a sub-swap that misses its block waits for its next interval, so a stream can finish later than scheduled. External-chain inbounds are refunded like any other refund: less the outbound fee, and an inbound that cannot pay that fee, or whose refund cannot be scheduled, is added to the pool instead. Native swaps sent with `MsgDeposit` (RUNE, trade and secured assets) fail. Swaps the protocol queues itself are not refused: affiliate fees, stable reserve swaps, and a withdrawal to the asset, which can still swap against the paused pool. THORChain has no per-chain key; `HALTNEWSWAPS` pauses native assets too. Inbound addresses report `new_swaps_paused` for `HALTNEWSWAPS` and the chain's own key, not for other chains' keys: under `HALTETHNEWSWAPS` a BTC to ETH swap is refunded while the BTC address reports `false`, so check the flag on every external chain the swap touches (for a trade, secured or synthetic asset, the chain it is backed by), or use `/quote/swap`. THORChain itself has no inbound address: for a swap between assets that both live on THORChain itself, such as RUNE and TCY, check the `HALTNEWSWAPS` mimir or use `/quote/swap`. `/quote/swap` and `/quote/limit` refuse quotes (`new swaps are halted`) under `HALTNEWSWAPS` or when either chain of the pair is paused, so a client that quotes before every swap stops sending. If signing is suspect, combine it with a signing or outbound halt so drained swaps queue their payouts instead of signing them. A payout is signed on the chain it pays out on, so halt that chain: a queued BTC to ETH swap pays out on ETH, and `HALTOUTBOUNDBTC` does not hold it. It does not protect a pool whose state is wrong: use a trading halt for that.
   - Mimir setting: `HALT<CHAIN>NEWSWAPS`, e.g., `HALTETHNEWSWAPS`, or `HALTNEWSWAPS` for every chain
6. **Chain Halt** - Serious halt where transactions on that chain are no longer observed and THORNodes will not be synced to the chain tip, usually with their Bifrost offline. Resumption will require a majority of nodes syncing to the tip before trading can commence.
   - Mimir setting: `HALT<CHAIN>CHAIN`, e.g., `HALTBCHCHAIN` for BCH
7. **Pool Deposit Pause** - Suspends deposits into a specific Liquidity Pool.
   - Mimir setting: `PAUSELPDEPOSIT-<ASSET>`, e.g., `PAUSELPDEPOSIT-BTC-BTC` for BTC pool
8. **Streaming Swap Pause** - Pauses streaming swaps, affecting user slip protection.
   - Mimir setting: `StreamingSwapPause`

```admonish warning
Chain specific halts do occur and need to be monitored and reacted to when they occur. Users should not be able to send transactions via an interface when a halt is in effect.
```

### **Network Level Halts**

- **Network Pause LP** `PAUSELP = 1` Addition and withdrawal of liquidity are suspended for all pools but swaps and other transactions are processed.
- **Network Trading Halt** `HALTTRADING = 1` Will stop all trading for every connected chain. The THORChain blockchain will continue and native RUNE transactions will be processed.
- **Global Chain Halt** `HaltChainGlobal = 1` Halts all external chains simultaneously. Single key that causes `IsChainHalted()` to return true for any chain. Does not set individual chain halt keys.

A chain halt is possible in which case Mimir or Midgard will not return data. This can happen if the chain suffers consensus failure or more than 1/3 of nodes are switched off. If this occurs the Dev Discord Server `#interface-alerts` will issue alerts.

```admonish warning
While very rare, a network level halt is possible and should be monitored for.
```

### Secured Asset Halt Management

1. **Global Secured Asset Halt** - Disables deposits and withdrawals of all secured assets across base and App Layers.
   1. Mimir setting is `HaltSecuredGlobal`, set to `1` to disable all operations.
2. **Specific Secured Asset Deposit Halt** - Disables deposits of secured assets in base and App Layer for the specified chain.
   1. Mimir setting is `HaltSecuredDeposit-<CHAIN>`, e.g., `HaltSecuredDeposit-ETH = 1` disabled deposits for ETH-ETH and all ERC20 secured assets.
3. **Specific Secured Asset Withdrawal Halt** - Same as `HaltSecuredDeposit-<CHAIN>` except for Secured Asset Withdrawal.
   1. Mimir setting is `HaltSecuredWithdraw-<CHAIN>`, e.g., `HaltSecuredWithdraw-ETH = 1` disables withdrawals for ETH-ETH and all ERC20 secured assets.

### Smart Contract Halt Management

Smart contract halts control CosmWasm contract execution in the App Layer. These halts pause specific or all contract activities during vulnerabilities. Ordered by scope:

1. **Global Smart Contract Halt** - Disables all CosmWasm contract executions.
   - Mimir setting: `HaltWasmGlobal`, set to `1` to disable; `0` to enable.
2. **Deployer Halt** - Disables all contracts deployed by a specific address.
   - Mimir setting: `HaltWasmDeployer-<ADDRESS>`, e.g., `HaltWasmDeployer-tthor1abc...xyz`
3. **Contract Code Halt** - Disables all instances of a contract by its code checksum.
   - Mimir setting: `HaltWasmCs-<CHECKSUM>`, e.g., `HaltWasmCs-4UMPB3...`
4. **Specific Contract Halt** - Disables a single contract instance by address suffix (last 6 characters).
   - Mimir setting: `HaltWasmContract-<SUFFIX>`, e.g., `HaltWasmContract-w58u9f`

### Oracle

- `HaltOracle`: Disables oracle price feeds used by smart contracts for lending and perps.

### TCY Management

Claiming and Staking of $TCY can be enabled and disabled using flags.

- `HaltTCYTrading`: Halts all TCY trading/swaps.
- `TCYClaimingSwapHalt`: Disables RUNE-to-TCY swaps in the claiming module (default: 1, halted).
- `TCYStakeDistributionHalt`: Disables distribution of RUNE revenue to TCY stakers (default: 1, halted).
- `TCYStakingHalt`: Disables staking of TCY tokens (default: 1, halted).
- `TCYUnstakingHalt`: Disables unstaking of TCY tokens (default: 1, halted).
- `TCYClaimingHalt`: Disables claiming of TCY tokens for THORFi deposits (default: 1, halted).

### Trade Accounts

**Trade Accounts Pause** `TradeAccountsEnabled = 1` - Adding to and withdrawing from the Trade Account is enabled.

### RUNEPool Halts

- `RUNEPoolHaltDeposit`: Disables RUNEPool deposits.
- `RUNEPoolHaltWithdraw`: Disables RUNEPool withdrawals.

### Memoless Transactions

**Memoless Halt** `HaltMemoless = 1` - Emergency halt that disables all memoless transaction functionality, including both registration of new reference memos and usage of existing ones. When enabled, transactions using reference memos will be rejected.

### Node Operator Halts

These halts affect node operations rather than trading:

- `PauseBond`: Disables bonding.
- `PauseUnbond`: Disables unbonding.
- `HaltRebond`: Halts rebond operations.
- `HaltOperatorRotate`: Halts operator rotation during churn.

## Monitoring Mimir Keys

```bash
curl https://thornode.thorchain.org/thorchain/mimir
```

- **Integration**: App Layer interfaces must poll Mimir settings to detect halts and adjust functionality
- **Alerts**: Subscribe to Dev Discord `#interface-alerts` channel for updates

## Quick Reference Table

### Chain Halts

| Key                      | Example                  | Effect                                            |
| ------------------------ | ------------------------ | ------------------------------------------------- |
| `HALTSIGNING<CHAIN>`     | `HALTSIGNINGETH`         | Outbound txs queued, no broadcast                 |
| `HALTOUTBOUND<CHAIN>`    | `HALTOUTBOUNDETH`        | External outbounds queued; migrations still sign  |
| `PAUSELP<CHAIN>`         | `PAUSELPBCH`             | LPs cannot add/remove liquidity                   |
| `HALT<CHAIN>TRADING`     | `HALTBCHTRADING`         | Refunds only, no swaps (includes TA/SA swaps)     |
| `HALT<CHAIN>NEWSWAPS`    | `HALTETHNEWSWAPS`        | New swaps refused; queued swaps still run         |
| `HALT<CHAIN>CHAIN`       | `HALTBCHCHAIN`           | Full halt, Bifrost offline (includes TA/SA swaps) |
| `PAUSELPDEPOSIT-<ASSET>` | `PAUSELPDEPOSIT-BTC-BTC` | LP deposits disabled for specific pool            |
| `StreamingSwapPause`     | -                        | Streaming swaps paused, affects user slip         |

### Global Halts

| Key               | Effect                           |
| ----------------- | -------------------------------- |
| `PAUSELP`         | All pools pause LP adds/removals |
| `HALTTRADING`     | No swaps across any chain        |
| `HALTNEWSWAPS`    | No new swaps; queue drains       |
| `HaltChainGlobal` | All external chains halted       |
| `HALTSIGNING`     | No outbound signing on any chain |
| `HALTOUTBOUND`    | No external outbounds; churn on  |

### Secured Assets

| Key                           | Example                   | Effect                                 |
| ----------------------------- | ------------------------- | -------------------------------------- |
| `HaltSecuredGlobal`           | -                         | All secured asset operations disabled  |
| `HaltSecuredDeposit-<CHAIN>`  | `HaltSecuredDeposit-ETH`  | Secured deposits disabled for chain    |
| `HaltSecuredWithdraw-<CHAIN>` | `HaltSecuredWithdraw-ETH` | Secured withdrawals disabled for chain |

### Smart Contracts (CosmWasm)

| Key                          | Example                            | Effect                                  |
| ---------------------------- | ---------------------------------- | --------------------------------------- |
| `HaltWasmGlobal`             | -                                  | All contract execution disabled         |
| `HaltWasmDeployer-<ADDRESS>` | `HaltWasmDeployer-tthor1abc...xyz` | All contracts by deployer disabled      |
| `HaltWasmCs-<CHECKSUM>`      | `HaltWasmCs-4UMPB3...`             | All instances of contract code disabled |
| `HaltWasmContract-<SUFFIX>`  | `HaltWasmContract-w58u9f`          | Specific contract instance disabled     |
| `HaltOracle`                 | -                                  | Oracle price feeds disabled             |

### TCY

| Key                        | Effect                                        |
| -------------------------- | --------------------------------------------- |
| `HaltTCYTrading`           | TCY trading/swaps disabled                    |
| `TCYClaimingSwapHalt`      | RUNE→TCY swaps in claiming module disabled    |
| `TCYStakeDistributionHalt` | RUNE revenue distribution to stakers disabled |
| `TCYStakingHalt`           | TCY staking disabled                          |
| `TCYUnstakingHalt`         | TCY unstaking disabled                        |
| `TCYClaimingHalt`          | TCY claims from THORFi deposits disabled      |

### RUNEPool

| Key                    | Effect                        |
| ---------------------- | ----------------------------- |
| `RUNEPoolHaltDeposit`  | RUNEPool deposits disabled    |
| `RUNEPoolHaltWithdraw` | RUNEPool withdrawals disabled |

### Trade Accounts & Memoless

| Key                    | Effect                                      |
| ---------------------- | ------------------------------------------- |
| `TradeAccountsEnabled` | `0` = disabled, `1` = enabled               |
| `HaltMemoless`         | Memoless tx registration and usage disabled |

### Node Operator

| Key                  | Effect                   |
| -------------------- | ------------------------ |
| `PauseBond`          | Bonding disabled         |
| `PauseUnbond`        | Unbonding disabled       |
| `HaltRebond`         | Rebond operations halted |
| `HaltOperatorRotate` | Operator rotation halted |
