#!/usr/bin/env bash
#
# Pins the CodeQL CLI and Node archives the image installs, at .codeql-version and .node-version, to the
# SHA-256 each release publishes. Run it when either version moves and review the diff: from then on a
# build takes those bytes or fails.
set -euo pipefail

cd "$(dirname "$0")/.." || exit 1

# sha name — one line of a pin file, refusing anything that is not a SHA-256.
pin() {
	[[ $1 =~ ^[0-9a-f]{64}$ ]] || { echo "pin-downloads: no SHA-256 for $2" >&2; exit 1; }
	printf '%s  %s\n' "$1" "$2"
}

codeql=$(tr -d '[:space:]' <.codeql-version)
lines=""
for asset in codeql-linux-arm64.zip codeql-linux64.zip; do
	sum=$(curl -fsSL --retry 3 "https://github.com/github/codeql-cli-binaries/releases/download/$codeql/$asset.checksum.txt" | awk '{print $1}')
	lines+=$(pin "$sum" "codeql-cli-binaries/$codeql/$asset")$'\n'
done
printf '%s' "$lines" >infra/docker/codeql.sha256

node=$(tr -d '[:space:]' <.node-version)
sums=$(curl -fsSL --retry 3 "https://nodejs.org/dist/$node/SHASUMS256.txt")
lines=""
for arch in arm64 x64; do
	asset="node-$node-linux-$arch.tar.xz"
	lines+=$(pin "$(awk -v a="$asset" '$2 == a {print $1}' <<<"$sums")" "node/$node/$asset")$'\n'
done
printf '%s' "$lines" >infra/docker/node.sha256
