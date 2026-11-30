#!/usr/bin/env bash
# Lints this repository's workflows with the pinned actionlint. actionlint runs shellcheck over every
# `run:` only when shellcheck is present, so a missing one is a failure: otherwise a developer lints
# less than CI and both call it clean.
set -euo pipefail

want=${ACTIONLINT_VERSION:?set ACTIONLINT_VERSION}
install="go install github.com/rhysd/actionlint/cmd/actionlint@$want"
if ! command -v actionlint >/dev/null 2>&1; then
	echo "actionlint is not installed: $install"
	exit 1
fi
have=$(actionlint -version | sed -n 1p)
if [ "${have#v}" != "${want#v}" ]; then
	echo "actionlint is $have, not $want: $install"
	exit 1
fi
if ! command -v shellcheck >/dev/null 2>&1; then
	echo "shellcheck is not installed: brew install shellcheck, or apt-get install shellcheck"
	exit 1
fi

config="$PWD/.github/actionlint.yaml"
actionlint -config-file "$config"

echo "workflows: clean"
