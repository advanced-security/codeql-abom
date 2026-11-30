#!/usr/bin/env bash
#
# Installs the CodeQL CLI at the version .codeql-version pins, with `codeql` on PATH, and with
# --packs every query pack under ql/. Run from the root of a checkout, with GH_TOKEN set.
#
#   install.sh [--packs]
#
# The Setup CodeQL action runs this after restoring its caches. Copilot's setup steps run it
# themselves, because they cannot use a local action that uses another action: see
# .github/workflows/copilot-setup-steps.yml.
set -euo pipefail

packs=false
case "${1:-}" in
	"") ;;
	--packs) packs=true ;;
	*)
		echo "usage: $0 [--packs]" >&2
		exit 2
		;;
esac

version=$(cat .codeql-version)
gh extension install github/gh-codeql --force
# Otherwise every call from the checkout warns that .codeql-version, this same pin, is ignored.
gh codeql local-version on 2>/dev/null
gh codeql set-version "$version"
# `make ql` and the selfcheck subcommand invoke `codeql` directly, not through gh.
# install-stub takes the target directory positionally; it has no --path flag.
gh codeql install-stub /usr/local/bin
codeql version --format=terse

[ "$packs" = true ] || exit 0

# Every pack in the workspace, found rather than listed. A hand-written list is only as
# current as the last person who remembered it, and the pack it forgets fails much later:
# `database analyze` resolves the local pack off the search path, then reports its *upstream*
# dependency as missing -- "The QL pack 'codeql/go-queries@1.6.10' cannot be found" -- which
# reads as a broken suite rather than as a pack nobody installed. That is how the Go, C# and
# JavaScript self-audit jobs failed on PR #3 while the Actions job, whose packs were listed,
# passed.
#
# `pack install` takes a single pack directory; it has no recursive mode.
manifests=$(find ql -name codeql-pack.yml | sort)
if [ -z "$manifests" ]; then
	echo "::error::no CodeQL packs found under ql/; nothing was installed"
	exit 1
fi
while IFS= read -r manifest; do
	echo "::group::codeql pack install $(dirname "$manifest")"
	codeql pack install "$(dirname "$manifest")"
	echo "::endgroup::"
done <<< "$manifests"
