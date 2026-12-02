#!/usr/bin/env bash
# Regenerates the checked-in fixtures from the source trees beside them.
#
# Recording CodeQL output makes `make corpus` pure Go, offline and fast.
#
# Incremental by default: rebuild only trees newer than their recorded output.
#
#   ./scripts/regenerate-corpus-fixtures.sh                  # only what changed
#   ./scripts/regenerate-corpus-fixtures.sh octo-org/app     # named trees, always
#   FORCE=1 ./scripts/regenerate-corpus-fixtures.sh          # everything
#
# Never hand-edit what this writes. Change a source tree under testdata/corpus and run this.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
corpus="$root/testdata/corpus"
# Record both security findings and coverage markers.
findings="advanced-security/abom-actions-findings-src:codeql-suites/abom-findings.qls"
marker="advanced-security/abom-actions-findings-src:codeql-suites/abom-experimental-findings.qls"

cd "$root"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

# Queries and source trees both decide whether a fixture is stale.
inputs=("$root/ql/actions/graph-extraction/src" "$root/ql/actions/findings/src")

# stale reports whether a tree, query, or missing artifact requires regeneration.
stale() {
  local tree="$1" out="$2"
  [ -n "${FORCE:-}" ] && return 0
  local artifact
  for artifact in edges.json surface.json findings.sarif; do
    [ -f "$out/$artifact" ] || return 0
  done
  [ -n "$(find "$tree" "${inputs[@]}" -type f -newer "$out/edges.json" -print -quit)" ]
}

if [ "$#" -gt 0 ]; then
  trees=$(printf '%s\n' "$@" | sed "s|^|$corpus/|")
  export FORCE=1
else
  trees=$(find "$corpus" -mindepth 2 -maxdepth 2 -type d -not -path "*/fixtures/*" -not -path "*/scenario/*" | sort)
fi

built=0
skipped=0
while IFS= read -r tree; do
  [ -n "$tree" ] || continue
  repo="${tree#"$corpus"/}"
  slug="${repo//\//__}"
  out="$corpus/fixtures/$slug"
  mkdir -p "$out"

  if ! stale "$tree" "$out"; then
    skipped=$((skipped + 1))
    continue
  fi
  echo "recording: $repo"
  built=$((built + 1))

  db="$scratch/$slug"
  codeql database create "$db" --language=actions --source-root="$tree" --overwrite >/dev/null 2>&1

  # Run the edges query directly; ingest reads one result set.
  codeql query run --database="$db" --additional-packs=ql \
    --output="$scratch/$slug.bqrs" ql/actions/graph-extraction/src/AbomEdges.ql >/dev/null 2>&1
  codeql bqrs decode --format=json --output="$out/edges.json" "$scratch/$slug.bqrs"

  # Record job-level attributes the edge query does not report.
  codeql query run --database="$db" --additional-packs=ql \
    --output="$scratch/$slug-surface.bqrs" \
    ql/actions/graph-extraction/src/AbomSurface.ql >/dev/null 2>&1
  codeql bqrs decode --format=json --output="$out/surface.json" "$scratch/$slug-surface.bqrs"

  # The marker suite distinguishes clean repositories from unanalyzed ones.
  codeql database analyze "$db" --additional-packs=ql --format=sarif-latest \
    --output="$out/findings.sarif" --rerun -- "$findings" "$marker" >/dev/null 2>&1

  # Drop machine-specific paths and times before committing fixtures.
  python3 "$root/scripts/normalize-sarif-fixture.py" "$out/findings.sarif"
done <<< "$trees"

echo "recorded $built, unchanged $skipped, under $corpus/fixtures"

# Record producible rules so Go tests need no CodeQL suite resolution.
rules="$corpus/suite-rules.txt"
codeql resolve queries "$findings" --additional-packs=ql 2>/dev/null | grep '\.ql$' | while read -r q; do
  grep -m1 '@id' "$q" 2>/dev/null | sed 's/.*@id *//'
done | sort -u > "$rules"
echo "recorded $(wc -l < "$rules" | tr -d ' ') suite rules in $rules"

# The history replayed over these trees, testdata/corpus/scenario, is recorded from a live Demo by
# scripts/record-demo-scenario.py, since it needs Copilot as well as CodeQL.
