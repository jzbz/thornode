ARG DOCKER_MIRROR=
FROM ${DOCKER_MIRROR}golang:1.24-bookworm AS builder

ARG DCRD_VERSION=2.1.7
ARG DCRD_COMMIT=e07b56553d6d6af84aa139e33b4f6368c55c9d2d

WORKDIR /src

# hadolint ignore=DL3008
RUN apt-get update && \
  apt-get -y install --no-install-recommends ca-certificates git && \
  rm -rf /var/lib/apt/lists/*

COPY regnet-voter.go /tmp/regnet-voter.go

RUN git clone --depth 1 --branch "release-v${DCRD_VERSION}" https://github.com/decred/dcrd.git /src/dcrd && \
  cd /src/dcrd && \
  test "$(git rev-parse HEAD)" = "${DCRD_COMMIT}" && \
  mkdir -p cmd/regnet-voter && \
  cp /tmp/regnet-voter.go cmd/regnet-voter/main.go && \
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /usr/local/bin/dcrd . && \
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /usr/local/bin/dcrctl ./cmd/dcrctl && \
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /usr/local/bin/regnet-voter ./cmd/regnet-voter

FROM ${DOCKER_MIRROR}debian:12-slim

# hadolint ignore=DL3008
RUN apt-get update && \
  apt-get -y install --no-install-recommends ca-certificates curl && \
  rm -rf /var/lib/apt/lists/*

COPY --from=builder /usr/local/bin/dcrd /usr/local/bin/dcrd
COPY --from=builder /usr/local/bin/dcrctl /usr/local/bin/dcrctl
COPY --from=builder /usr/local/bin/regnet-voter /usr/local/bin/regnet-voter
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /usr/local/bin/entrypoint.sh

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
