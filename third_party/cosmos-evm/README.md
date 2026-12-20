# Vendored Cosmos EVM signing codecs

This directory contains the Cosmos EVM packages used by THORNode's EIP-712
queries, Ethereum public-key signature verification, and codec registration.
The root module and `test/simulation` replace `github.com/cosmos/evm` with this
local module so all callers share the same encoding configuration and code.
Keep the original module/import paths and protobuf type names intact.

## Source

- Baseline: `github.com/cosmos/evm v1.0.0-rc2`, THORNode's existing dependency.
- JSON message support: [cosmos/evm PR #1248](https://github.com/cosmos/evm/pull/1248),
  merged as `045a6efd11b353385686730ac5c71ea134983dd3`.
  `ethereum/eip712/message.go` and `message_test.go` are copied from that
  merge. Structured `msg` fields become strings in the EIP-712 payload,
  including nested authz messages; transaction execution retains its original JSON.
- THORNode changes to `message.go` (keep them when updating, with their tests):
  every `msg` value is stringified, strings included, so an object message and
  a string message with the same text sign differently; and object keys are
  escaped for all SJSON path syntax (`gjson.Escape` plus `:`), so keys with
  wildcards or modifiers cannot overwrite sibling fields.
- License: Apache-2.0; the upstream license is included in `LICENSE`.

Only `ethereum/eip712`, `crypto/ethsecp256k1`, `crypto/codec`, `encoding/codec`,
and `types` are vendored. The supporting packages ensure signature verification
uses the same EIP-712 implementation as the query, without changing key types
or codec registrations. Other upstream changes since rc2 are deliberately not
included. The upstream module manifest and production files are otherwise
unchanged. Generated protobuf files and their source definitions are included.
Upstream tests requiring unvendored EVM application/test utilities are omitted
(`preprocess_test.go` and `validation_test.go`).

## Validation and updates

Run from the repository root, using THORNode's dependency versions and replacements:

```sh
go test github.com/cosmos/evm/ethereum/eip712 github.com/cosmos/evm/crypto/ethsecp256k1 github.com/cosmos/evm/crypto/codec github.com/cosmos/evm/encoding/codec github.com/cosmos/evm/types
go test -tags=mocknet ./test/eip712
```

The root integration test signs bank, CosmWasm, and nested authz payloads and
verifies signatures against the original sign document, including rejection
of altered payloads. It runs with the normal root-module tests. `./...` does
not reach this nested module, so `make test-network-specific` runs its tested
packages in CI; `scripts/test-quality-inventory.py` fails if a vendored test
file is left out.

For future updates, compare the baseline and patch revisions, retain the license
and provenance, and run both commands. Update both module replacements and Docker
build inputs if moving this directory.
