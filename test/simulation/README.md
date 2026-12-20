# THORNode Simulation Testing Framework

While we have existing test frameworks (unit, regression, smoke), none are able to fully explore the boundaries of the system and the dynamic interactions between all components. Unit tests are narrowly focused with limited usefulness on the majority of logic which relies on complex interactions between components. Regression tests are one layer removed to perform discrete and deterministic tests against the Thornode state machine - they have proven useful, but remain insufficient to cover the full path from external L1s, through Bifrost, and into Thornode. Smoke tests were intended to cover this end to end testing, but they fail to capture the dynamic nature of the underlying chain states, making them brittle and difficult to extend. Smoke tests have additional barriers that have prevented ongoing extension to their coverage - namely the static and inter-dependent test definitions, as well as the system being built in Python which requires protobuf changes, mock additions, etcetera to add any new chains.

The goal of the simulation test framework is to provide a revised approach to the smoke test problem. Instead of attempting to replicate the state machine and compare it to a mocknet state, we define independent test sequences similar to regression tests. The simulation tests are not an extension or replacement of regression tests, but rather they are complementary - the delineation being simulation test operations are dynamic instead of discrete numerical checks (ex: get a swap quote for half the account BTC balance -> ETH, send the deposit, ensure the received amount is within some expected range based on the quote). The full test suite will be defined as an execution DAG of tests - operations in each test are executed sequentially, but there are a configurable number of tests run concurrently and the global ordering is intentionally random and interleaved.

The initial implementation will leverage a static actor DAG that runs to completion - like current smoke tests. Future work can extend these static tests with fuzzing to generate a random DAG of arbitrary length to further probe boundaries of the system over a longer duration.

## Running Simulation Tests

### Hermetic unit suite

The simulation code is a separate Go module, so a root `go test ./...` does not
run its unit tests. From the repository root, run:

```bash
scripts/test-simulation-unit.sh /tmp/simulation-unit.jsonl
```

The script runs every package in `test/simulation` with the `mocknet` build tag,
Go 1.26.12, limited build parallelism, and the shared test-quality build lock.
The JSON Lines report contains per-test results for CI or local inspection. It
rejects unexpected skips and clears integration RPC settings, so it never
connects to a live chain. `TestDogeStalledBroadcastIsNotDuplicated` and
`TestZecIsolatedFunding` require separately provisioned isolated daemons and
are the only expected skips. The `test-utxo-daemons` CI job runs them against
fresh mocknet daemons (see `make test-utxo-daemons`). To check test order isolation, run from
`test/simulation` with the same build lock:

```bash
flock -w 1200 /tmp/thornode-test-quality-build.lock env GOMAXPROCS=4 GOTOOLCHAIN=go1.26.12 go test -p 2 -tags mocknet -count=5 -shuffle=on ./pkg/types ./pkg/dag ./pkg/solana
flock -w 1200 /tmp/thornode-test-quality-build.lock env GOMAXPROCS=4 GOTOOLCHAIN=go1.26.12 go test -p 2 -tags mocknet -count=5 -run '^Test$' -v ./pkg/types -check.f NewUser
```

These commands use only local fixtures. The second command exercises the
gocheck account case by itself, without depending on other suite tests.

Simulation tests can be run with the following command from the repo root:

```bash
make test-simulation
```

This will internally build the simulation framework image, start mocknet, and run the tests from a Docker container with host mode networking to reach the local mocknet.

The `swaps` stage always schedules two required swaps to ZEC: one with a normal
transparent destination and one with a TEX destination. Mocknet uses `tm` and
`textest` in place of mainnet's `t1` and `tex`. Both swaps must complete, and their
outbound actions and observations must use the normal transparent address.

### Signing-halt retention

The `signing-halt` stage (single-node and cluster profiles) sets
`HaltSigningBTC`, swaps ETH to BTC, and holds the halt until the outbound has
been queued for 20 blocks. It then lifts the halt and waits until it reads as
lifted. The outbound must not sign during the halt, and must be observed
before `LackSigning` reschedules it, `SigningTransactionPeriod` blocks after it
was scheduled (120 on mocknet; the stage reads the live value, Mimir first):
an outbound Bifrost dropped under the halt is only signed once it is reissued
there. A reschedule does not move the height `/tx/stages` reports, so the stage
judges the age instead. It fails if the outbound is still pending at that age,
or if, when first seen signed, its observation reached consensus at or past it. An unfunded swap fails the stage. If the actor ends early, or an op is still waiting two minutes
before the actor timeout, the stage lifts the halt and confirms it reads as
lifted, and reports an error if it cannot. The stage covers the retention of
external outbounds; the MIGRATE window is covered by the signer unit tests.

### Insolvency simulation

The opt-in `insolvency` stage uses the node user's direct signer to change a
vault's external balance and verify halt/recovery. It excludes XMR even when
XMR is enabled for other stages: the node user's EdDSA key cannot spend the
FROST vault. XMR solvency reporting still has focused client and reporter
tests; this stage does not provide end-to-end XMR insolvency coverage.

### Inactive-vault refunds

The cluster profile runs `inactive-vault-refunds` after churn, when eligible
retired vaults exist. The scenario uses the same inactive-vault discovery as
Bifrost and fails if a selected chain has no eligible destination. The single-node
profile does not create retired vaults, so it excludes this scenario. To run it
explicitly, include `cluster-churn` or use a cluster that has already churned.
XMR registers a reference memo with an explicit refund address before depositing.

### XMR certificate recovery after churn

The optional `xmr-historical-refund` stage uses the five-node cluster after
`cluster-churn`. It selects a four-member inactive XMR vault with one departed
member, then temporarily jails one of its three active members using synthetic
keysign-failure votes. All five Bifrosts and XMR signers keep scanning. This leaves
an exact three-member signing party containing the departed member. The actor
checks the historical signing policy at the refund's actual outbound height,
finalized outbound bookkeeping, and absence of an inbound vault credit for the
refund transaction. A run with an all-active party fails the evidence check.

For a **fresh, dedicated cluster** (this command resets mocknet data):

```bash
JAIL_TIME_KEYSIGN=600 make test-simulation-cluster \
  TEST_SIMULATION_REQUIRE_XMR=1 \
  TEST_SIMULATION_CLUSTER_STAGES=seed,bootstrap,cluster-churn,xmr-post-churn,xmr-historical-refund,solvency
```

The longer jail is a mocknet-only environment override shared by THORNode and
Bifrost. The actor requires at least 120 blocks remaining before sending the
deposit, and verifies that the jail still selected the required party at the
payout height. It never stops a signer process or changes production selection.
Churning is halted for this isolated recovery scenario; use a fresh cluster for
subsequent churn scenarios. Other chains' jail fallback tests should run separately.

Save the actor's `signing_members` and `member_statuses` log fields. For the same
refund hash, preserve one non-signing Bifrost's logs showing, in order:

1. `skip incoming monero output carrying an outbound memo` (`txid`);
2. `applied spent output refs import` (`tx_hash`, with no missing refs);
3. `durably queued authenticated xmr payout source replay` (`txid`);
4. its outbound observation submission, followed by THORChain finalization.

A completed refund alone does not prove the late replay path: if proof arrived
before scanning, the filter/replay ordering was not exercised. Report that
separately. S29's focused tests force this ordering, disable the filter as a
negative control, cover Active/Retiring/Inactive source vaults, restart before
certificate delivery, high-value batches, pruned journals, and queue saturation.
The cluster supplements those tests; it does not replace their crash injection.

### TRON solvency slashing (#3098)

The default `make test-simulation-cluster` stages include
`tron-solvency-fragmentation`. To run just its setup and validator test, use:

```bash
make test-simulation-cluster \
  TEST_SIMULATION_CLUSTER_STAGES=seed,bootstrap,churn,tron-solvency-fragmentation
```

This rebuilds and **resets the local mocknet cluster**. Keep `churn` in this
focused stage selection so the validators are activated before the test.
Bootstrap creates pools but leaves the other validators on standby with churning
halted. The existing churn stage activates the cluster before the TRON actor
selects the active simulation clients. At least four validators must be active,
and each active validator must have exactly one matching client. Extra standby
clients are excluded from client locks and slash-point snapshots. Missing activation is a
setup error, not a five-minute wait or a successful slashing test. On an already
activated cluster the TRON stage can run alone; do not churn it again just to
satisfy a stage-name requirement.

The actor injects differing TRX/USDT solvency payloads at the same stale height,
checks that ordinary observations leave slash points unchanged, and verifies the
duplicate-message penalty. Slash points are compared only from the block before
to the block of each injected transaction. Bifrost observations in those blocks
can still change them, so a mismatch is measured again with fresh voters, up to
five attempts. It tests handler accounting, not historical TRON RPC
balances or Bifrost gossip/quorum dispatch. Other cluster readiness/keygen errors
can still prevent this test from running.

When both `cluster-churn` (or its `bond-yield` alias) and `tron-solvency-fragmentation` are selected, the TRON
assertions run inside the Bond Yield sequence, immediately after initial
activation and before target selection and voluntary leave. Bond Yield then
verifies the churn-out payout and completed migration, restores its Mimir
settings, and lets later stages proceed without waiting for the validator to
churn back in. This avoids an extra restoration churn solely for TRON's
requirement for at least four matching active validators. Selecting `churn` as well does not add a second
activation. Stage selection order does not override these dependencies.

### Divergent validators

Every validator of the default cluster has the same local view: one daemon per
chain, the same token whitelist, a fresh token-metadata store. Mainnet bugs where
validators disagreed (!4800 EVM solvency coin sets, !5254 BTC relay-fee floor,
!5136 and !5099 divergent UTXO views, !5340 XRP sequence) could not show here.

`build/docker/docker-compose.divergence.yml` perturbs one validator, `cat`, and
leaves the other four at the default apart from one setting all five share:

- `bifrost-cat` uses its own BTC and LTC daemons (`bitcoin-cat`, `litecoin-cat`),
  peered with the shared ones. BTC uses Bitcoin Core 29.1's 100 sat/kvB relay fee
  (`DIVERGENCE_BTC_MINRELAYTXFEE`), LTC a 10x stricter one
  (`DIVERGENCE_LTC_MINRELAYTXFEE`; set it empty for the default policy). Each also
  has its own mempool and UTXO view. Mocknet LTC outbounds pay 78k-210k sats, so
  the default 10000-sat floor never changes them; `DIVERGENCE_LTC_MINRELAYTXFEE=0.003`
  makes the daemon-derived LTC floor change the transaction.
- `bifrost-cat`'s BASE token whitelist lacks the simulation TKN token, so its
  token-metadata store never learns a token its peers know.
- Every bifrost, `cat`'s included, checks BASE solvency every 10 blocks (30 s at
  mocknet's 3 s BASE block time) instead of the default 100, so the stage's window
  holds enough BASE report heights.

The `divergence` stage checks the daemons are in effect. It then waits up to ten
minutes for `cat` to churn in: the `churn` stage adds only three of the four
standby validators, and with equal bonds they join in node-address order, where
`cat` comes last. If `cat` never becomes eligible, the error quotes THORNode's
preflight reason as a divergence finding. The stage then halts churning, sends two
rounds of concurrent BTC, LTC and BASE.TKN swaps, and requires the outbound queue
for those chains to drain. Bifrost sends a solvency report only for a vault it
finds insolvent, so a healthy vault has none. For two minutes after the queue
drains, the stage requires that `cat` attest no more insolvency reports for its own
vaults that never reached on-chain consensus than the noisiest peer, plus two.
Consensus needs a third of the active validators (two of five here), so with
five validators an unconfirmed report is one that no peer matched. It also
requires that no validator be jailed, then resumes churning. Reports for older
vaults are only logged: bifrost imports a UTXO vault address into its daemon
wallet only for vaults it learns after its chain clients start, so with its own
daemon `cat` reads a zero balance for them. The stage also starts the `KeysignFailures`
watcher, which fails the run on any agreed keysign failure. The Make target then
checks `bifrost-cat`'s log for the refused BASE token.

```bash
make test-simulation-cluster-divergence PARALLELISM=8 CI=1
make stop-mocknet-cluster-divergence   # also removes bitcoin-cat and litecoin-cat
```

It needs the cluster's host ports plus 18453 and 38453. CI runs it on demand as
the manual `test-simulation-divergence` job. The stage is never selected by `all`.

### Faster reruns

`make test-simulation` rebuilds the mocknet images and resets chain state on every invocation, so the first run is expensive. When iterating, reuse the running mocknet instead of rebuilding it:

```bash
make reset-mocknet           # reset chain state without rebuilding images
make test-simulation-no-reset # rebuild only the framework image, then run
```

For background or non-interactive runs, set `CI=1` so Docker is not started with an interactive TTY. This also makes it easy to follow the output in another terminal:

```bash
CI=1 make test-simulation-no-reset > sim.log 2>&1 &
tail -f sim.log
```

### XMR keygen timeout recovery

Run the dedicated regression on a disposable local mocknet cluster:

```bash
CI=1 COMPOSE_PROJECT_NAME=xmr-keygen-recovery make test-simulation-xmr-keygen-recovery
```

This resets that Compose project's cluster. It completes seed/bootstrap before
adding 500 ms network delay on the Bifrost P2P port, and gives only pig a 100 ms
mocknet round-3 deadline. The delay must still allow the regular Asgard keygen to
finish. Override these with `XMR_KEYGEN_RECOVERY_NETEM_DELAY_MS` and
`XMR_KEYGEN_RECOVERY_ROUND3_TIMEOUT_MS` if necessary; increasing the deadline can
prevent the fault and must cause the regression to fail.

The `xmr-keygen-recovery` stage requires pig's existing structured logs through
`XMR_KEYGEN_RECOVERY_LOG`, mounted read-only by the target. It requires the
override, actual round-3 timeout, and quorum-result adoption with a locally
finalized keyshare for the **same ceremony**. The adopted address must match a
new active four-member XMR vault with exactly the active node membership, and
all four nodes must have submitted successful keygen results for that vault.
These conditions must remain true for 30 seconds. Any observed
`failed to vote keygen in time` jail fails immediately, even before activation.
The actor has a 20-minute deadline; running the stage without its log source
fails before triggering churn.

This replaces the obsolete jail-positive reproduction. It covers keygen timeout
recovery, not attributed keysign failure or keysign jailing. No production
consensus or penalty policy is changed.

The target leaves its cluster available for inspection. Remove only that
project's resources when finished:

```bash
COMPOSE_PROJECT_NAME=xmr-keygen-recovery make stop-mocknet-cluster
```

## Design

The simulation test framework will accept a test suite defined as a DAG of actors. Each actor defines operations that are executed sequentially, but may be randomly delayed and interleaved with operations from other concurrently running actors. Unlike regression tests where operations are structs, in the dynamic world of simulation tests every operation is a function which receives config and a mutable state, and returns an error, a bool whether to continue to the next operation in the test, and a bool to mark the test as finished.

Separate from the test actors, we allow definition of watchers. These watchers run asynchrously to check things like invariants and trigger test failure independent of any actor execution.

### Structure

```none
actors/   # one file per actor definition
cmd/      # the executable entry point for the simulation framework
pkg/      # internal packages
suites/   # suites of actors
watchers/ # one file per watcher
```

### Actors

```golang
// Actor is a node in the actor tree, which is processed as a DAG. Each actor has a set
// of operations to execute and a set of children. The actor will execute each operation
// in order until the operation returns Continue = false. If the operation returns
// Finish = true, the actor will stop executing and return the error. Once an actor has
// finished, the children of the actor will be executed. Actors may be appended to other
// actors, which results in the final descendants of the actor being parents of the
// appended actor - blocking the execution of the appended actor until all parents have
// completed, allowing for "fan in" of the execution DAG.
type Actor struct {
	// Name is the name of the actor.
	Name string

	// Timeout is the maximum amount of time the actor is allowed to execute.
	Timeout time.Duration

	// Interval is the amount of time to wait between operations.
	Interval time.Duration

	// Ops is the set of operations to execute.
	Ops []Op `json:"-"`

	// Children is the set of children to execute after the operations have completed.
	Children []*Actor
}

// OpResult is the result of an operation.
type OpResult struct {
	// Continue indicates that actor should continue to the next operation.
	Continue bool

	// Finish indicates that the actor should stop executing and return the error.
	Finish bool

	// Error is the error returned by the operation.
	Error error
}

// Op is an operation that can be executed by an actor.
type Op func(config *OpConfig) OpResult
```

### Watchers

```golang
// Watcher wraps a function that will be executed on some interval in the background for
// the duration of the simulation. The function is passed the same OpConfig as the
// operations in the actor tree so it is able to access the clients and accounts used by
// the actors. If it returns an error or panics, the simulation will be aborted.
type Watcher struct {
	// Name is the name of the watcher.
	Name string

	// Interval is the interval at which the watcher will be executed.
	Interval time.Duration

	// Fn is the function to execute.
	Fn func(config *OpConfig) error
}
```

## Mocknet Master Accounts

The following accounts derive from the `master` mnemonic:

```bash
$ go run -tags mocknet tools/pubkey2address/pubkey2address.go -p tthorpub1addwnpepqwutw9cpacdkgnduh7e6cgd8ar7v5rgqkemxffuxdauzw3nlfq7sxtymlzs

BSC Address: 0xee4eaa642b992412f628ff4cec1c96cf2fd0ea4d
ETH Address: 0xee4eaa642b992412f628ff4cec1c96cf2fd0ea4d
BTC Address: bcrt1qf4l5dlqhaujgkxxqmug4stfvmvt58vx2h44c39
LTC Address: rltc1qf4l5dlqhaujgkxxqmug4stfvmvt58vx2fc03xm
BCH Address: qpxh73huzlhjfzcccr03zkpd9nd3wsasegmrreet72
DOGE Address: mnaioCtEGdw6bd6rWJ13Mbre1kN5rPa2Mo
THOR Address: tthor1f4l5dlqhaujgkxxqmug4stfvmvt58vx2tspx4g
GAIA Address: cosmos1f4l5dlqhaujgkxxqmug4stfvmvt58vx2fqfdej
AVAX Address: 0xee4eaa642b992412f628ff4cec1c96cf2fd0ea4d
BASE Address: 0xee4eaa642b992412f628ff4cec1c96cf2fd0ea4d
TRON Address: TXhG4Vhrxyu8htL8tBdCmndF66D1jyKgJW
```
