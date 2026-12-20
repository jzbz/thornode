<!-- markdownlint-disable MD041 -->

[![pipeline status](https://gitlab.com/thorchain/thornode/badges/develop/pipeline.svg)](https://gitlab.com/thorchain/thornode/commits/develop)
[![coverage report](https://gitlab.com/thorchain/thornode/badges/develop/coverage.svg)](https://gitlab.com/thorchain/thornode/-/commits/develop)
[![Go Report Card](https://goreportcard.com/badge/gitlab.com/thorchain/thornode)](https://goreportcard.com/report/gitlab.com/thorchain/thornode)

# THORChain

THORChain is a decentralised liquidity network built with [CosmosSDK](https://cosmos.network) and [tss-lib-private](https://gitlab.com/thorchain/tss/tss-lib-private)

## THORNodes

Learn how to be a Node Operator:
https://docs.thorchain.org/thornodes/overview

## Features

THORChain offers various features that wallets, exchanges, services and individuals can interact with.
There is no frontend to THORChain; THORChain responds only to layer-1 transactions posted to the following addresses, which churn regularly:
https://gateway.liquify.com/chain/thorchain_api/thorchain/inbound_addresses

## Integrations

Learn how to integrate THORChain here:
https://dev.thorchain.org/

## Ecosystem

Learn about the ecosystem here:
https://thorchain.org/ecosystem

======================================

## Setup

Install dependencies, you may skip packages you already have.

Linux:

```bash
apt-get update
apt-get install -y git make golang-go protobuf-compiler
```

Mac:

```bash
brew install golang coreutils binutils diffutils findutils gnu-tar gnu-sed gawk grep make git protobuf

# Follow post-setup instructions...
# Your $PATH should look something like this
export PATH=/opt/homebrew/opt/make/libexec/gnubin:/opt/homebrew/opt/gnu-sed/libexec/gnubin:opt/homebrew/opt/libpq/bin:/opt/homebrew/opt/findutils/libexec/gnubin:$GOPATH/bin:/usr/local/bin:$PATH
```

On recent Mac machines, you may need to set a higher-priority path to replace `awk` with `gawk`:

```bash
ln -sf $(which gawk) /usr/local/bin/awk
```

Install [Docker and Docker Compose V2](https://docs.docker.com/engine/install/).

This project must be built with **Go `1.26.12`** (see `go.mod` and `.go-version`).<br/>
If your workspace has multiple Go versions, set:

```bash
go env -w GOTOOLCHAIN=go1.26.12
```

Ensure go modules are enabled.<br/>
Add `GOBIN` to your `PATH`.

```bash
export GOBIN=$GOPATH/bin
```

### Automated Install Locally

Clone repo

```bash
git clone https://gitlab.com/thorchain/thornode.git
cd thornode
```

Install via this `make` command.

```bash
make go-generate openapi proto-gen install
```

Once you've installed `thornode`, check that they are there.

```bash
thornode help
```

### Start Standalone Full Stack

For development and running a full chain locally (your own separate network), use the following command on the project root folder:

```bash
make run-mocknet
```

See [build/docker/README.md](./build/docker/README.md) for more detailed documentation on the THORNode images and local mocknet environment.

### Simulate Local Churn

```bash
# reset mocknet cluster
make reset-mocknet-cluster

# increase churn interval as desired from the default 60 blocks
make cli-mocknet
> thornode tx thorchain mimir CHURNINTERVAL 1000 --from dog $TX_FLAGS

# bootstrap vaults from simulation test add liquidity transactions
make bootstrap-mocknet

# verify vault balances
curl -s localhost:1317/thorchain/vaults/asgard | jq '.[0].coins'

# watch logs for churn
make logs-mocknet

# verify active nodes
curl -s localhost:1317/thorchain/nodes | jq '[.[]|select(.status=="Active")]|length'

# disable future churns if desired
make cli-mocknet
> thornode tx thorchain mimir CHURNINTERVAL 1000000 --from dog $TX_FLAGS
```

See [build/docker/README.md](./build/docker/README.md) for more detailed documentation on the THORNode images and local mocknet environment.

### Simulation Tests

More details on simulation tests can be found in the [Simulation Test README](./test/simulation/README.md).

```bash
make test-simulation
```

### Format code

```bash
make format
```

### Pre-push checks

About half of the failures CI catches are lint, format or generated-file failures.
Install a git pre-push hook that runs `make lint-ci`, the checks of CI's `lint` job, before every push:

```bash
make install-git-hooks
```

It usually takes under a minute once its caches are warm; the first run in a new checkout takes a few minutes.
`PRE_PUSH_GENERATE=1 git push` also runs CI's `generate` check: `make generate` must leave the tree unchanged. That needs Docker and takes about 30 seconds once its images are pulled.
Skip the hook once with `SKIP_PRE_PUSH=1 git push` or `git push --no-verify`.

### Test

Run tests

```bash
make test
```

By default, computationally-expensive tests like those for `go-tss` are excluded from this target. To fully test the _entire_ codebase, leverage:

```bash
make test-all
```

To tests _only_ `go-tss` run:

```bash
make test-go-tss
```

### Regression Tests

We expose a testing framework that allows the definition of test cases and suites using a DSL in YAML. Providing a regular expression to the `RUN` environment variable will match against files in `test/regression/suites` to filter tests to run.

```bash
make test-regression

# with more detailed logs
DEBUG=1 make test-regression

# with specific test filters
RUN=core make test-regression
RUN=mimir/deprecate-ilp test-regression

# overwrite export state
EXPORT=1 make test-regression
```

The `test-integrity` CI job, the last job in a merge request pipeline, fails when the merge request changes or deletes the exports or blocks under `test/regression/mnt/`, deletes a test file or a regression suite, or leaves a test file with fewer tests. Exports and blocks added together with a new suite are fine. A reviewer clears it by confirming the change with the `goldens-reviewed` label and running a new pipeline.
Before adding the label, read the field summary the job prints and saves as the "golden diff summary" artifact (`scripts/golden-diff-summary.py`): it groups the changed values by JSON field and lists the most surprising first.

The `fix-repro` CI job checks that a bug fix ships with a test that fails without it. For a merge request that looks like a fix (a `fix:` or `fix(scope):` title or commit, a title starting with "Fix", `[fix]`, `hotfix`, or the `bug`, `security` or `caused-mainnet-issue` label) and changes Go code, it runs the Go tests the merge request adds or changes, or that name a test fixture it changes (by its file name or a directory holding it, plus every test of the package whose `testdata/` holds it), under the build tags CI tests them with, at its head and again with every other changed file put back to the merge base, and fails unless one of them passes with the fix and fails without it. A test that only compiles with the fix counts when it calls exported API the fix adds, not when it calls a new unexported helper. A new or changed regression suite also counts, but is not yet run without the fix. It does not follow a fixture read through a name built at run time in shared code, such as the UTXO RPC mocks' `getblockhash-%d`: change a test that names the fixture too, or the job fails until a reviewer adds the `no-repro-test` label. Run the same check locally with `python3 scripts/fix-repro-guard.py --title "fix: ..."`. When no test can reproduce the bug, a reviewer clears the job with the `no-repro-test` label and a new pipeline.

### Ledger CLI Support

```bash
cd cmd/thornode
go build -tags cgo,ledger
./thornode keys add ledger1 --ledger
```

=====================

# Contributions

## Devs

- Create an issue or find an existing issue on https://gitlab.com/thorchain/thornode/-/issues
- About to work on an issue? Start a conversation at #thornode-dev channel on [discord](https://discord.gg/qrnnXqnWYt)
- Assign the issue to yourself
- Create a branch using the issue id, for example if the issue you are working on is 600, then create a branch call `600-issue`, this way, GitLab will link your PR with the issue
- Raise a PR, Once your PR is ready for review, post a message in #thornode-dev channel in discord, tag `@thornode-team` for review
- If you do not have the required permissions, the pipeline will not be able to run. In this instance you will need to setup & register a [local runner](https://docs.gitlab.com/runner/register/)
- If you have completed this step (or have the required permissions to use the shared runners) make sure the pipeline completes and all is green
- Once the PR gets all required approvals by other contributors, it can be merged

Current active branch is `develop`, so when you open a PR, make sure your target branch is `develop`

## ADRs

THORChain follows a Architectural Decision Record process outlined here:
https://gitlab.com/thorchain/thornode/-/blob/develop/docs/architecture/PROCESS.md?ref_type=heads

## Upgrades

The network soft-forks once a month (asynchronous upgrades), and hard-forks once a year (synchronous upgrade).

## Vulnerabilities and Bug Bounties

If you find a vulnerability in THORNode, please submit it for a bounty according to these [guidelines](bugbounty.md).

## the semantic version and release

THORNode manage changelog entry the same way like Gitlab, refer to (https://docs.gitlab.com/ee/development/changelog.html) for more detail. Once a merge request get merged into master branch,
if the merge request upgrades the [version](https://gitlab.com/thorchain/thornode/-/blob/develop/version), then a new release will be created automatically, and the repository will be tagged with
the new version by the release tool.

## New Chain Integrations

The process to integrate a new chain into THORChain is multifaceted. As it requires changes to multiple repos in multiple languages (`golang`, `python`, and `javascript`).

To learn more about how to add a new chain, follow [this doc](docs/newchain.md)

To learn more about creating your own private chain as a testing and development environment, follow [this doc](docs/private_mock_chain.md)
