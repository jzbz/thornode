########################################################################################
# Build
########################################################################################

ARG DOCKER_MIRROR=
FROM ${DOCKER_MIRROR}golang:1.26.12-trixie AS build

ENV GOBIN=/go/bin
ENV GOPATH=/go
ENV GOOS=linux
# tss-lib-private is a private GitLab subgroup repo; skip proxy.golang.org/sumdb
# so `go mod download` resolves it via the git insteadOf below.
ENV GOPRIVATE=gitlab.com/thorchain/tss/tss-lib-private.git

WORKDIR /app
COPY go.mod go.sum ./
COPY third_party/cosmos-evm third_party/cosmos-evm
# Authenticate the private fetch with the go_private_auth BuildKit secret
# ("user:token", chosen by scripts/ci-go-private-auth.sh in CI).
# required=false keeps local `make` builds working without it.
# File-based mount instead of env= so hadolint 2.12.1-beta can parse the RUN.
RUN --mount=type=secret,id=go_private_auth,required=false \
    if [ -s /run/secrets/go_private_auth ]; then \
      git config --global url."https://$(cat /run/secrets/go_private_auth)@gitlab.com/thorchain/tss/".insteadOf "https://gitlab.com/thorchain/tss/"; \
    fi && \
    go mod download && \
    rm -f /root/.gitconfig

COPY api api
COPY app app
COPY bifrost bifrost
COPY build/garble build/garble
COPY cmd cmd
COPY common common
COPY config config
COPY constants constants
COPY log log
COPY openapi openapi
COPY scripts/check-env.sh scripts/check-env.sh
COPY x x
COPY Makefile Makefile
COPY version version
COPY tools/thorscan tools/thorscan
COPY tools/recover-keyshare-backup tools/recover-keyshare-backup
COPY tools/check-garble tools/check-garble

ARG TAG=mainnet
ARG COMMIT=unknown
# Obfuscate thornode and tss-lib-private function names (see GARBLE in the
# Makefile); install fails if a binary still exposes them.
ARG GARBLE=1

RUN make install GARBLE=$GARBLE

# Fail the build if the node binary is not a position-independent executable.
# hadolint ignore=DL4006
RUN readelf -h /go/bin/thornode | grep -q "Type:.*DYN" && readelf -l /go/bin/thornode | grep -q INTERP

########################################################################################
# Runtime
########################################################################################

# Separate stage so CI's test-simulation can build it alone (--target runtime) and
# COPY natively built binaries onto it (build/docker/Dockerfile.native).
FROM ${DOCKER_MIRROR}debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS runtime

RUN apt-get update && \
  apt-get install -y --no-install-recommends \
  ca-certificates=20250419+deb13u1 \
  curl=8.14.1-2+deb13u* \
  jq=1.7.1-6+deb13u* \
  libffi-dev=3.4.8-2 \
  libssl-dev=3.5.* \
  openssl=3.5.* \
  procps=2:4.0.4-9 \
  python3=3.13.5-1 \
  python3-pip=25.1.1+dfsg-1 && \
  rm -rf /var/lib/apt/lists/* && \
  pip3 install --no-cache-dir --break-system-packages requests==2.32.3 web3==7.5.0 retry==0.9.2

########################################################################################
# Deploy
########################################################################################

FROM runtime

# Copy the compiled binaries over.
COPY --from=build /go/bin/thornode /go/bin/bifrost /go/bin/recover-keyshare-backup /usr/bin/
COPY --from=build /go/pkg/mod/github.com/!cosm!wasm/wasmvm/v2@v2.2.11/internal/api/libwasmvm.*.so /usr/lib

COPY build/scripts /scripts

# default to mainnet
ARG TAG=mainnet
ENV NET=$TAG

# default to fullnode
CMD ["/scripts/fullnode.sh"]
