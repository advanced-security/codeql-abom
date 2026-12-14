# syntax=docker/dockerfile:1.7
# One image for the coordinator and the analysis workers: the ABOM binary, its interface, ABOM's
# query packs with their dependencies installed, and the CodeQL CLI for the target platform, at the
# SHA-256 infra/docker/codeql.sha256 pins. Every base is pinned by digest, and the Go one is the
# Go go.mod names; scripts/check-versions.sh holds both.
#
# `--target authoring` is that image with what an authoring session's agent runs beside it: Node at
# .node-version, at the SHA-256 infra/docker/node.sha256 pins, and the Copilot CLI and ql-mcp
# from infra/docker/authoring's lock, installed without running their scripts and run directly, so
# nothing is fetched when a session starts.

FROM --platform=$BUILDPLATFORM golang:1.26.0-bookworm@sha256:2a0ba12e116687098780d3ce700f9ce3cb340783779646aafbabed748fa6677c AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal

FROM source AS binary
ARG TARGETOS TARGETARCH
COPY .codeql-version ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-X main.codeqlVersion=$(sed 's/^v//' .codeql-version)" \
      -o /out/codeql-abom ./cmd/codeql-abom

# The simulated GitHub scale tests read in GitHub's place, built only for the simulator target.
FROM source AS simulated
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /out/abom-sim ./cmd/abom-sim

FROM --platform=$BUILDPLATFORM mcr.microsoft.com/dotnet/sdk:10.0@sha256:8c6edfb26c85153f236d26efebd9ad349aec403583f343f201ee67838b23658d AS interface
WORKDIR /src
# Restored from the project alone, so a change to the interface's sources reuses the restore.
COPY ui/Abom.WebAssembly.csproj ./ui/
RUN dotnet restore ui/Abom.WebAssembly.csproj --nologo -v quiet
COPY ui ./ui
RUN dotnet publish ui/Abom.WebAssembly.csproj -c Release -o /out/ui --no-restore --nologo -v quiet

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS base
RUN groupadd --gid 10001 abom && useradd --uid 10001 --gid 10001 --create-home --home-dir /home/abom abom

FROM base AS fetch
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl unzip xz-utils && rm -rf /var/lib/apt/lists/*

FROM fetch AS codeql
ARG TARGETARCH
COPY .codeql-version infra/docker/codeql.sha256 /tmp/
RUN set -eu; version="$(cat /tmp/.codeql-version)"; \
    case "$TARGETARCH" in amd64) asset=codeql-linux64.zip ;; arm64) asset=codeql-linux-arm64.zip ;; *) exit 1 ;; esac; \
    file="codeql-cli-binaries/${version}/${asset}"; mkdir -p "/tmp/${file%/*}"; \
    curl -fsSL -o "/tmp/$file" "https://github.com/github/codeql-cli-binaries/releases/download/${version}/${asset}"; \
    (cd /tmp && awk -v f="$file" '$2 == f' codeql.sha256 | sha256sum -c -); \
    unzip -q "/tmp/$file" -d /opt; rm -r /tmp/codeql-cli-binaries

FROM fetch AS node
ARG TARGETARCH
COPY .node-version infra/docker/node.sha256 /tmp/
RUN set -eu; version="$(cat /tmp/.node-version)"; \
    case "$TARGETARCH" in amd64) arch=x64 ;; arm64) arch=arm64 ;; *) exit 1 ;; esac; \
    asset="node-${version}-linux-${arch}.tar.xz"; file="node/${version}/${asset}"; mkdir -p "/tmp/${file%/*}"; \
    curl -fsSL -o "/tmp/$file" "https://nodejs.org/dist/${version}/${asset}"; \
    (cd /tmp && awk -v f="$file" '$2 == f' node.sha256 | sha256sum -c -); \
    mkdir -p /opt/node && tar -xJf "/tmp/$file" -C /opt/node --strip-components=1; rm -r /tmp/node
COPY infra/docker/authoring/package.json infra/docker/authoring/package-lock.json /opt/authoring/
RUN cd /opt/authoring && PATH=/opt/node/bin:$PATH npm ci --omit=dev --ignore-scripts --no-audit --no-fund

FROM base AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git graphviz && rm -rf /var/lib/apt/lists/*
COPY --from=codeql /opt/codeql /opt/codeql
# ABOM's own packs are root's, installed and compiled here, so nothing that runs from them can change them.
COPY codeql-workspace.yml /opt/abom/
COPY ql /opt/abom/ql
ENV PATH=/opt/codeql:$PATH HOME=/home/abom
WORKDIR /opt/abom
RUN set -eu; for manifest in $(find ql/actions -name codeql-pack.yml -not -path '*/test/*'); do \
      codeql pack install "$(dirname "$manifest")" >/dev/null; done
# Print AST runs ql-mcp's tool pack, released with the CLI, and a pod's home is read-only: fetched on
# first use, as the Demo does, it could never be written.
COPY .codeql-version /tmp/.codeql-version
RUN codeql pack download "advanced-security/ql-mcp-actions-tools-src@$(sed 's/^v//' /tmp/.codeql-version)" >/dev/null \
      && rm /tmp/.codeql-version
# Every worker is a fresh pod with no compilation cache, so without these each analysis spends
# minutes compiling the same queries. The image is immutable, so a .qlx cannot go stale.
RUN codeql query compile --precompile --threads=0 ql/actions/graph-extraction/src ql/actions/findings/src >/dev/null \
      && chown -R abom:abom /home/abom
COPY --from=binary /out/codeql-abom /usr/local/bin/codeql-abom
COPY --from=interface /out/ui/wwwroot /opt/abom/ui
USER 10001:10001
ENTRYPOINT ["codeql-abom"]
CMD ["serve", "--help"]

FROM runtime AS authoring
COPY --from=node /opt/node /opt/node
COPY --from=node /opt/authoring /opt/authoring
ENV PATH=/opt/authoring/node_modules/.bin:/opt/node/bin:$PATH

# abom-sim serving a synthetic enterprise for scale tests: never part of a release. git answers clones
# through its http-backend, and the pool is what every world is drawn from.
FROM base AS simulator
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git && rm -rf /var/lib/apt/lists/*
COPY --from=simulated /out/abom-sim /usr/local/bin/abom-sim
COPY testdata/corpus /opt/abom-sim/pool
USER 10001:10001
ENTRYPOINT ["abom-sim"]

# Last, so a build that names no target is ABOM's own image: never the simulator, and without the
# agent's tools.
FROM runtime
