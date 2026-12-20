# New Chain Integration Process

Integrating a new L1 chain into THORChain is a structured process involving proposal, development, testing, and mainnet rollout. This guide outlines the required phases, technical standards, and contributor responsibilities.

## Overview

Each new chain poses risk and operational cost to the network. Chains must be economically meaningful, decentralised, and technically sound to be considered for integration.

The process consists of:

1. [Proposal & Node Vote](#phase-i-proposal-and-approval)
2. [Development & Stagenet Testing](#phase-ii-development-and-stagenet-testing)
3. [Mainnet Rollout](#phase-iii-mainnet-release)

## Phase I: Proposal and Approval

### Chain Requirements

Before proposing, ensure the chain meets the minimum standards defined in [Evaluating New Chains](./evaluating-new-chains.md), including:

- Sufficient decentralization and ossification
- Meaningful trading volume and user base
- Healthy developer and community support

### Proposal Submission

- Share a proposal in `#propose-a-chain` on Discord
- A new channel will be created under “Community Chains” for discussion
- Follow the [Chain Proposal Template](#chain-proposal-template)

### Node Mimir Vote

- Prompt node operators to vote using:

  ```toml
  Halt<ProposedChain>Chain = 1
  ```

- If 50%+ consensus is reached, the chain may proceed to development

## Phase II: Development and Stagenet Testing

### Build the Chain Client

Develop a `ChainClient` implementation under:

```text
/bifrost/pkg/chainclients/<yourchain>
```

Reference existing implementations:

- [UTXO](../chain-clients/utxo.md)
- [EVM](../chain-clients/evm.md)
- [BFT](../chain-clients/bft.md)

Open PRs to:

- [`thornode`](https://gitlab.com/thorchain/thornode)
- [`node-launcher`](https://gitlab.com/thorchain/node-launcher)

Follow the [Chain Client Implementation Guide](./implementation-guide.md) for detailed requirements.

### Stagenet Testing Requirements

Test the following on stagenet:

- Swapping to/from the asset
- Add/withdraw liquidity
- Synth mint/burn
- THORName registration
- Vault funding and churning
- Inbound address responses
- Handling insolvency and unauthorized txs
- `HaltSigning<Chain>` behavior

Minimum usage targets:

- 100 inbound txs
- 100 outbound txs
- 100 RUNE in total adds
- 100 RUNE in total withdrawals

### Chain Client Audit

- An expert familiar with the chain (but not the author) must independently review the implementation
- Audit must be published in the PR under:

```text
/bifrost/pkg/chainclients/<yourchain>
```

## Phase III: Mainnet Release

Steps performed by the dev team:

1. **Admin Mimir**: Halt the chain and disable trading
2. **Daemon Install**: Node operators sync the new chain daemon (`make install`)
3. **Enable Scanning**: Final `node-launcher` PR merged and deployed
4. **Admin Mimir**: Unhalt to enable scanning
5. **Node Mimir vote**: `Enable<Chain>Chain = 1` to stamp the chain onto the live vaults.
   Unlike the `Halt*` keys in steps 1, 4 and 6, this is an economic mimir
   (`IsOperationalMimir` does not match it), so it takes a supermajority of active
   nodes each voting the key before it is set — and the same again voting it to `0` to
   turn it off (withdrawing votes leaves the agreed value in place)
6. **Admin Mimir**: Enable trading once scanning reaches chain tip

Step 5 replaces waiting for a churn. Historically `vault.Chains` was written only at
keygen, so a new chain went live no earlier than the next churn. `Enable<Chain>Chain`
adds it to the vaults already active, once the network has proven it can observe the
chain — a network fee must have reached consensus, and a supermajority of today's
active nodes (and of every Asgard's own membership, so TSS keysign can be assembled)
must be among the nodes that attested it. EVM chains additionally need their router
contract installed first. The chain must be unhalted, so step 4 comes before step 5.

Activation is silently deferred while an init vault or a pending, unresolved regular
keygen exists. Otherwise, failed readiness gates leave the chain unstamped and log
the reason each block (`chain activation not ready`). Leave the mimir set until the
chain is live; vote it to `0` afterwards: it is re-read every block whether or not the chain
is activated, and while any enable mimir is set the activation pass scans the vault
store each block too.

### Operational notes

**EVM routers must be installed before step 5.** The gate rejects an EVM chain until a
`ChainContract` exists for it, and `RouterUpgradeController` can only swap an existing
router, never create the first one. A net-new EVM chain therefore ships its initial
`ChainContract` in the enabling release, written from `processMigration`
(`manager_scheduled_migration_<network>.go`) or from genesis. Do this before setting
`Enable<Chain>Chain`, or the chain sits at `evm chain has no router contract` forever.

**Deposits sent before activation are not credited.** An inbound observed on a chain the
receiving vault does not yet carry is no-oped: quorum is recorded, nothing is credited
and nothing is refunded, and activating the chain later does not revisit it. Each one
emits an `EventSecurity` reading `inbound for unsupported chain no-oped: vault=<pubkey>`
with the external tx attached, so the affected deposits can be enumerated from the event
stream and credited case by case in a migration handler. There is no automatic refund:
signing an outbound would require the network to transact on a chain it has not yet
proved it can observe. Keep the chain halted until step 4 so this stays rare.

**Refreshing the readiness proof.** The attester set is drawn from the network-fee voters
that reached consensus. Bifrost posts `MsgNetworkFee` only when the fee rate _changes_,
and its last-posted value is per-process, so on a stable-fee chain (XRP, Cosmos, TRON)
the set is effectively frozen at the validators active when the fee last reached
consensus. Nodes churning in afterwards never join it — a standby node's `MsgNetworkFee`
is rejected — so the supermajority requirement decays across churns. If activation is
being retried long after the first fee consensus and the log reads `readiness proof lacks
a current supermajority`, the recovery depends on how the chain's scanner posts:

- **XRP, Cosmos** post only on a period-aligned chain height with a full fee cache. XRP
  gates on `height % FeeUpdatePeriodBlocks == 0` (20 blocks) and 200 cached fee samples;
  Cosmos on `height % GasUpdatePeriodBlocks == 0` (10 blocks) and 100. Both caches are
  in-memory, so a restarted node posts nothing until it has re-observed that many
  fee-asset transactions. Have at least two thirds of active nodes restart bifrost within
  the same fee-update window: the restart clears the in-memory last fee, and they all post
  again at the same aligned height and rate, forming one fresh voter that can reach
  consensus. Staggered restarts, or caches that refill at different times, land on
  different aligned heights, spreading the posts across several voter keys, and will not
  converge.
- **TRON** posts at whatever height it is scanning when the fee changes, with no
  alignment, so restarts do not put the nodes on a common voter key and there is no
  operator-driven refresh. The attester set there only advances when the fee genuinely
  changes network-wide.

A voter key is `CHAIN-height-rate-size`, which is why alignment is what decides whether
independent nodes land on the same one.

The proof is always the latest fee consensus, never older fee history. A chain whose
last fee consensus predates this upgrade has no proof until its next fee consensus;
refresh it as above. The upgrade points each chain at the consensus voter behind its
stored fee when that voter's report height is still the chain's last observed height;
otherwise the chain waits for its next fee consensus. A vote for an older chain height
that completes late never replaces
a newer one. Genesis export and import carry each chain's latest consensus voter and the
keygen-drop record described below, so an import keeps both the proof and the drop.

**A chain dropped by a keygen comes back only through guarded recovery.** Bifrost reports
every chain it is configured to run (not `Disabled`, not `OptToRetire`) at keygen. When a
churn retires a vault that served the chain in favour of one that does not, the rotation
records the replacement's keygen height as the drop. From then on no fee proof re-stamps
the chain on its own, however new it is. A proof that reached consensus after the drop
can still carry signatures cast before it: a `MsgNetworkFeeQuorum` batch is signed
off-chain and can be delivered after the churn, and the signed fee payload has no epoch
to tell. The log reads:

```text
chain dropped by keygen at <height>; it returns only through guarded recovery: set HaltLTCTrading=1, HaltSecuredDeposit-LTC=1, HaltTradeDeposit-LTC=1 to re-stamp it with deposits held
```

The record outlives the retiring vault, so the drop still holds after migration has
drained it and marked it inactive. A drop from a churn before this upgrade is recorded
by the upgrade itself, from any retiring vault that still carries the chain beside a
newer active vault without it. The rule only applies to a chain that was dropped. A chain
that no vault has served yet is never held to it, because a single early keygen reporter
without the client is enough to leave a chain off a new vault. It also stops applying
once every active vault carries the chain again.

To bring a dropped chain back, hold every user deposit path on it with its chain-specific
key:

- `Halt<Chain>Trading` for swaps and liquidity adds;
- `HaltSecuredDeposit-<Chain>` for `secure+`;
- `HaltTradeDeposit-<Chain>` for `trade+`;
- every `EnableSwitch-<Chain>-<Symbol>` set to `0` (GAIA today). A switch mints the native
  token to the sender and no halt touches it. Any positive value counts, including a
  height that has not arrived yet: once that height passes the switch opens with no
  further check. Check every `EnableSwitch-<Chain>-*` key in `/thorchain/mimir`.

Global halts (`HaltTrading`, `HaltSecuredGlobal`, trade accounts disabled) do not count.
They get lifted for reasons unrelated to this chain, and lifting one would reopen its
deposits without anyone checking the chain is scanned. With the holds in place and
`Enable<Chain>Chain` still set, the next block re-stamps the chain on the current proof
(the other gates still apply), and the inbound address is published as `halted`, with
every crediting deposit refunded. Migration, signing and the churn are not affected, so a
drop that stranded funds on a retiring vault recovers the same way: the re-stamp gives
migration its target, and the stranded funds move while deposits stay held. The log names
the keys still missing.

Activation does not check again when the holds are lifted, so lifting them is the operator's
call. Do not lift them on a fee consensus alone, for the reason above. Prove that the
current active set scans the chain with a transaction that did not exist before the drop:

1. Send a swap of the chain's gas asset, whose pool must have RUNE depth, to the chain's
   (halted) inbound address from `inbound_addresses`. Make it at least the `outbound_fee`
   plus the `dust_threshold` from `inbound_addresses`, so the refund left after fees is
   above dust; a smaller refund, or one in an asset with no RUNE-funded pool, is never
   sent. The trading halt refunds it.
2. Wait until `/thorchain/tx/details/<hash>` shows a `consensus_height`. Consensus needs a
   supermajority of active nodes, and none of them could have seen the transaction before it
   was sent, so this is the proof. Compare the signers in `txs[].signers` with the active
   nodes in `/thorchain/nodes` to see which nodes are not yet scanning.
3. Wait until the refund is signed and sent (`out_txs`). This shows that the paying vault can
   still assemble a keysign party on the chain, not just that the network observes it. It
   proves this for that vault only. For every other active vault serving the chain (the
   XMR monovault is exempt), read `/thorchain/vault/<pubkey>/keysign_party` and check that
   the signers from step 2 include at least `required_signers` of its `signers` (node
   public keys; map them to node addresses with `/thorchain/nodes`). Count only
   that list, not raw vault membership: nodes forced to leave, and some jailed nodes, are
   excluded from the signing party, as activation's own per-vault check excludes them. While
   `DisableTSSSignerFiltering` is in effect nothing is excluded and `signers` is the full
   membership, which activation then counts too.
4. Check that the `observe_chains` entry for the chain is at or above the inbound's block for
   the active nodes you expect to be scanning.

Only then lift the three holds, and restore any switch you set to `0`.

A fresh proof shows the network can observe the chain, not that it wants the chain.
`OptToRetire` leaves the client running and posting fees, so a chain retired that way
is re-enabled by its next fee consensus while `Enable<Chain>Chain` is still set. Vote the
mimir to `0` with a supermajority before retiring a chain.

## Technical Requirements

### Thornode PR

- Add mocknet service in `build/docker/docker-compose.yml`
- ≥70% unit test coverage
- Respect `<chain>_DISABLED` env var in `bifrost.sh`
- Host a live walkthrough with dev team
- Answer key safety questions:

  - Can value be spoofed?
  - Is asset whitelisting enforced?
  - Are decimals handled correctly?
  - Is gas reporting deterministic?
  - Is solvency reporting implemented?

### Node Launcher PRs

Three sequential PRs are required:

#### 1. Image PR

- Add Dockerfile under `ci/images/<chain>/Dockerfile`
- Pin all source versions to commit hashes

#### 2. Service PR

- Use a previous chain as a template
- Slightly over-provision resources (+20%)
- Add chain to:

  - `get_node_service` in `core.sh`
  - `deploy_fullnode` in `core.sh` with default `enabled=false`
  - `bifrost/values.yaml` with `<chain>_DISABLED`

#### 3. Enable PR

- Update `bifrost/values.yaml` to enable the chain

## Chain Proposal Template

```yaml
Chain Name:
Chain Type: EVM / UTXO / Cosmos / Other
Hardware Requirements: Memory and Storage
Year Started:
Market Cap:
CoinMarketCap Rank:
24hr Volume:
Current DEX Integrations:
Other relevant dApps:
Number of previous hard forks:
```
