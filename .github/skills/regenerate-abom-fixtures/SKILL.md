---
name: regenerate-abom-fixtures
description: 'Regenerate or diagnose codeql-abom test fixtures — BQRS, SARIF and testdata JSON. Use when a fixture is stale, when a test needs different sample data, when a test fails on data shape, when adding a testdata file, or when tempted to hand-write or hand-edit BQRS/SARIF JSON. Covers why fixtures must come from the CodeQL CLI, the fixture source trees under ql/actions/graph-extraction/test, the three packages holding identical copies, and how hand-built graph fixtures drift from real ingestion.'
---

# Regenerate ABOM test fixtures

## Never hand-write or hand-edit CodeQL output

BQRS and SARIF fixtures come from the CodeQL CLI and are checked into `testdata/`. Constructing
them in Go looks right, compiles, and lies.

A fake that emitted `startLine = 1` for every tuple collapsed every edge into one row, because
`normalize.EdgeKey` includes source location and `abom_edge` upserts on `edge_key`. The symptom
was a discovered dependency missing from `abom_frontier`, and several rounds went into hunting a
phantom bug in `frontier.Enqueue`, which was correct all along.

**If a test needs different data, change the fixture source tree and regenerate.**

Corollary worth checking on any fixture: if its tuples share a location or other identity field,
it is not exercising the identity logic at all.

## Where a new fixture goes

Under the repository-root `testdata/`, once, read from a package as `../../testdata/...` the way
`cmd/abom-corpus` reads `testdata/corpus`. Never a new `internal/*/testdata/` directory, and never
a copy per package that reads it: copies are a second thing to keep identical.

## Regenerate

```bash
.github/skills/regenerate-abom-fixtures/scripts/regen-edges-fixture.sh
```

The script refuses to run while discovery is going, because every `codeql` invocation shares one
compilation cache. Pause with `make stop` first.

| | |
| --- | --- |
| Fixture source tree | `ql/actions/graph-extraction/test/AbomEdges` |
| Query | `ql/actions/graph-extraction/src/AbomEdges.ql` |
| Written to | `testdata/abom-edges.json`, shared by `internal/bqrs`, `internal/expand`, `internal/ingest` and `internal/pipeline` |

Every consumer reads this one fixture, so regeneration cannot leave a package with stale output.

### The closure fixtures

```bash
.github/skills/regenerate-abom-fixtures/scripts/regen-closure-fixture.sh
```

`ql/actions/graph-extraction/test/ResolvedCallees` is a staged closure laid out exactly as
`closure.Layout.Write` stages one, which `TestTheStagerReproducesTheCheckedInClosureTree` holds.
The script builds it with the closure's index include, then builds each repository's own files as
a regular database, and writes the closure's SARIF and each repository's SARIF and decoded edges
into the repository-root `testdata/closure/`, the one copy `internal/ingest` and `internal/expand`
both read. The regular copies are the crawl's record a closure is built from, and what makes "one
defect seen both ways is one finding" testable rather than assumed.

Read the diff before accepting it. A fixture change is a change to what every test using it
means.

### The code scanning fixtures

```bash
.github/skills/regenerate-abom-fixtures/scripts/regen-codescanning-fixture.sh
```

`testdata/codescanning/source/` is a synthetic workflow used to generate the test database and
analysis with CodeQL CLI 2.27.1. The script makes a deterministic test-only Git commit, builds an
Actions database, runs the `actions-security-extended` suite, and packages the database as
`testdata/codescanning/synthetic/database.fixture`. It makes no GitHub API requests and includes
no repository's real database or analysis. Because it invokes CodeQL, do not run it while discovery
is going; pause with `make stop` first. Tests name the generated commit and synthetic analysis id.

### The corpus's recorded history

`testdata/corpus/scenario` is a Demo's history: every control made through the API as one of three
fictional people, and what Copilot and CodeQL answered, recorded once and replayed by `make corpus`
and `demo init`. Record it with the script, never by hand; it spends Copilot credits and needs
ql-mcp from the CodeQL release `.codeql-version` pins, which it refuses to start without:

```bash
scripts/record-demo-scenario.py              # record, export, replay and check
scripts/record-demo-scenario.py --retest     # re-test under a newer pinned CodeQL and append
```

`requests.json` is its hand-written input: the requests, their linked examples, and the view.
Everything else there is exported and marked generated in `.gitattributes`. A replay that
contradicts itself fails `codeql-abom demo check`, and `demo init` refuses it.

`internal/runner/testdata/testrun-*.json` are `codeql test run --format=json` output, captured over
a scaffolded pack in a scratch directory. The `.actual` beside a RESULT failure is part of the
fixture, because the expectation counts are read from it.

## Real fixtures earn tests you would not have written

The real `abom-edges.json` contains `docker://alpine:3.20` and `actions/checkout` at two
different refs, which is where `TestExpandDoesNotQueueUncloneableTargets` and
`TestExpandQueuesAnActionOnceAcrossRefs` came from. Read a regenerated fixture for cases you did
not plan.

## When a test fails on data shape, suspect the fixture first

Hand-built *graph* fixtures — Go structs, not CLI output — drift from what ingestion actually
produces. Three separate false alarms:

| Fixture omitted | Real ingestion sets | Broke |
| --- | --- | --- |
| `Owner`/`Repo` on external nodes | both, always | advisory matching (`owner \|\| '/' \|\| repo`) |
| workflow nodes entirely | one per workflow file | workflow-level finding linkage |
| `Path` on workflow nodes | `.github/workflows/ci.yml` | finding-to-node fallback |

Check reality before changing code:

```bash
sqlite3 .abom/db/abom.db \
  "SELECT node_key, node_kind, path, owner, repo FROM abom_node LIMIT 5;"
```

Then make the fixture match, and expect node-count assertions to move.

A fixture with no queue rows, no findings, or no upstream repositories is not proof the code
handles those; it is proof the case was never reached. Confirm against the corpus.

## Query test expectations

The test trees double as fixture sources, so changing one means regenerating the Go fixtures too.

```bash
codeql pack install ql/actions/graph-extraction/test   # from the workspace root
codeql test run ql/actions/graph-extraction/test
```

A test with no `.expected` reports as failing. Read the `.actual` and review it **before**
`codeql test accept` — accepting blind bakes in whatever the query currently does, bugs included.
