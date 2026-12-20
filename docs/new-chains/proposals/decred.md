# Decred (DCR) Chain Integration Proposal

## Overview

This proposal integrates **Decred (`DCR`)** as a native L1 chain on THORChain using a dedicated Bifrost client (`bifrost/pkg/chainclients/decred/`) backed by a single-container `dcrd` `release-v2.1.7` (`e07b56553d6d6af84aa139e33b4f6368c55c9d2d`) `--txindex` full node over HTTPS TLS (`rpc.cert`) and an embedded LevelDB `VaultUTXOStore` (with automatic cold-join `BackfillVaults`) verified via O(1) consensus `gettxout`.

## Key Protocol Parameters

| Parameter | Value | Rationale |
| --- | --- | --- |
| Chain / Gas Asset | `DCR` / `DCR.DCR` | Native 8-decimal coin (`1 DCR = 10^8 atoms`) |
| Asset Short Code | `dc` | Registered in `common/asset.go` |
| Signing Algorithm | `secp256k1` (TSS ECDSA) | Native Decred ECDSA secp256k1 (`stdaddr.AddressPubKeyHashEcdsaSecp256k1V0`), Low-S normalized |
| Address Derivation | BLAKE-256r14 + RIPEMD-160 | `Ds`/`Dc` (mainnet/stagenet/chainnet), `Rs`/`Rc` (mocknet); rejects `Dk`, `De`, `DS` |
| Max Memo Length | `250` bytes | Fits in a single native `OP_RETURN` (`OP_PUSHDATA1`) within `dcrd`'s 256-byte `MaxDataCarrierSizeV0` |
| Dust Threshold | `10,000` atoms (`0.0001 DCR`) | Above `dcrd`'s `6,030`-atom P2PKH dust relay limit at `10 atoms/B` |
| Estimated Tx Size | `1,500` bytes | Gives `MaxGas = (3/2) * 1500 * 10 = 22,500` atoms, covering 10-input P2PKH outbounds |
| Block Time | `300,000` ms (5 min) | Matches Decred's target block spacing |
| Default Coinbase | `5.0` DCR | Approximate total block emission (PoW + PoS + Treasury) for quote confirmation estimates |
| Solvency Cadence | `2` blocks (~10 min) | Matches BTC/BCH cadence; implements `blockscanner.SolvencyHeightSource` (`SolvencyReportHeight`) because `GetAccount` queries live consensus UTXOs |
| Activation Path | `EnableDCRChain` Mimir | Disabled by default (`disabled: true`); aligned 20-block `MsgNetworkFee` heartbeat keeps readiness proofs fresh |

## Hybrid PoW/PoS `VoteBits` Security Architecture

Decred blocks are mined by PoW miners and validated by PoS ticket voters in the **next** block's header (`VoteBits & 0x0001`). If voters disapprove the previous block (`VoteBits & 0x0001 == 0`), `dcrd` rolls back its regular transaction tree (`TxTreeRegular`) from the UTXO set, while `dcrd --txindex` still returns `Confirmations >= 2` for disapproved transactions once evicted from the mempool.

The Decred client defends against this across two independent layers:

1. **Layer 1 — Approval-Bound Block Scanner (`core/scanner.go`):**
   - `GetHeight()` reports `max(0, bestHeight - 1)` so unvoted tip blocks are never scanned.
   - `BlockMeta[h]` persists `hash(B[h+1])` (the voting block) as `BlockHash`, detecting both PoW reorgs and same-parent voting-block replacements (`B[h+1] -> B[h+1]'`) and triggering `ErrataBlock` + `VaultUTXOStore` rollback.
   - Only `TxTreeRegular` (`tree == 0`) outputs with `ScriptVersion == 0` are parsed; stake-tree transactions (`RawSTx`) are ignored.
   - `GetVerifiedUTXOs` requires consensus `gettxout(txid, vout, 0, false)` with `Confirmations >= 2` so unvoted tip UTXOs (`confirmations == 1`) are never spent or counted in solvency.

2. **Layer 2 — Live `VoteBits` Finality, Checkpoints & Signer-Cache Verification (`core/finality.go`, `signer.go`):**
   - `ConfirmationCountReady` re-verifies every ready observation against live `dcrd` headers (`hdrC.NextHash.VoteBits & 0x0001 != 0`) using a 1-second-bounded async lookup cache, detecting both mempool-reinjected and post-eviction `--txindex` disapprovals and emitting `ErrataBlock`.
   - `VerifyTxPresence` applies the same `VoteBits` check (plus a mempool re-check on disapproval) during `SkipSignerCache-DCR` verification so disapproved outbounds are never misclassified as canonical.
   - Round-7 checkpoints strictly verify every checkpointed input via `gettxout` and abort `SignTx` if any input is spent rather than rebuilding a replacement transaction.

## Testing & Verification

- Unit tests (`go test -race`) for `common/` (mocknet + mainnet + address fuzzers), `config/`, `decred/rpc/` (**`95.8%`** coverage), `decred/core/` (**`85.5%`** coverage; **`86.9%`** combined), and `test/simulation/pkg/decred/wallet`.
- Live 7-scenario regnet `VoteBits` disapproval suite against source-built `dcrd v2.1.7` (`--regnet --txindex` over HTTPS TLS) covering direct disapproval, voting-block replacement (`B[h+1] -> B[h+1]'` with `--txindex Confirmations=4` and `VerifyTxPresence == TxPresenceNotFound`), re-mining of disapproved inbounds, disapproved vault outbounds, unvoted tip UTXO exclusion, forced High-S normalized multi-input outbound signing (`250`-byte `OP_PUSHDATA1` memo), cold-join `BackfillVaults` parity, and live 3-input `TxModeConsolidate`.
- Live mocknet `regnet-voter` + `test/simulation/pkg/decred/wallet` E2E against `dcrd --regnet --txindex` (bootstrapping past `StakeValidationHeight = 144`, testing `POST /disapprove-next`, and settling `250`-byte `OP_RETURN` transfers) plus `test/regression/suites/dcr/` YAML suites (`dcr-enable`, `dcr-swaps`, `dcr-liquidity`).
- Live read-only mainnet SDK smoke tests against `https://data.dcr.pw` and `https://dcrdata.org` covering `@xchainjs/xchain-decred` and SwapKit `Chain.Decred` (`getBalance`, UTXO fetch, `getFeeRates`, read-only `OP_RETURN` tx construction, rawtx roundtrip, and primary-to-secondary failover).
- Remaining gates before mainnet: THORNode CI build with `tss-lib-private`, full Docker mocknet simulation run, independent security audit, and Stagenet burn-in.
