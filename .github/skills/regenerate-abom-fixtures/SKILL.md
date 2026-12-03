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

### The corpus scenario

`testdata/corpus/scenario` is the history every Demo and `make corpus` replay over the corpus:
each control a person made, what each Copilot session kept and left in the pack, and what CodeQL
and the simulated GitHub answered. What a session or control left is kept as plain files under
`sessions/NN/` and `controls/NNN/`, by their paths in the pack. Of a test database only its
`codeql-database.yml` is kept: the rest differs on every machine, the pack digest leaves it out like
CodeQL's caches, and `scripts/demo.sh` extracts every database again with the CLI. `scenario.json`
names the personas and the CodeQL it was recorded under; `requests.json` is the recording's input.
`.gitattributes` marks everything but `requests.json` as generated. Record it from a live Demo,
never by hand:

```bash
scripts/record-demo-scenario.py --rehearse  # no Copilot
PATH=<ql-mcp from the pinned CodeQL release>:$PATH scripts/record-demo-scenario.py  # spends credits
scripts/record-demo-scenario.py --retest   # after .codeql-version moves; CodeQL only, as update-codeql.yml runs it
```

The script works a fresh Demo under `/tmp/abom-scenario` through the API, as the personas, then
runs `codeql-abom demo export` and replays the result into a fresh `demo init`, which refuses a
history `demo check` finds inconsistent. The Demo lives under `/tmp` because the test databases
sessions extract keep the path they were extracted at; the exporter refuses anything naming a home
directory, a username or a token. A replay that answers a control otherwise than the recording, or
leaves the pack otherwise, stops and names the control: record again rather than edit the files.
`TestTheScenarioWasRecordedUnderThePinnedCodeQL` fails once `.codeql-version` moves past the CLI it
was recorded under. `--retest` builds a Demo from the history, runs every working query's tests under
the new CLI and appends them a day later (`demo export --append`): the steps before keep the CodeQL
they ran under, which each control names, and the pack is laid out for the release the history began
under. `--extend` appends the improvement requests the same way, over a Demo built from the history,
with Copilot.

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
