# What to build next

An index over `plans/**`. Each plan holds the reasoning; this file holds the order and the one-line
reason for it.

For what ABOM already does, read [`docs/architecture.md`](../docs/architecture.md). For where it is
going and why that is the destination, read [`docs/vision.md`](../docs/vision.md); for the same
thing in themes rather than tasks, [`docs/roadmap.md`](../docs/roadmap.md).

How a plan is written and retired is the
[`maintain-abom-plans`](../.github/skills/maintain-abom-plans/SKILL.md) skill. Rules particular to this
ranking:

- **Only rank what someone could start tomorrow.** Work deferred by decision, or blocked on
  something this workstation does not have, is listed once under *Deferred* with its reason. A
  deferred plan is still refined in place; that is what makes it ready when its blocker lifts.
- **Prefer work whose success can be shown end to end.** Every defect that reached the interface in
  recent memory was found by driving the real thing against real data, and none of them by a green
  build. `make e2e` is that, made repeatable.
- **A number in an entry names the data it was measured against**, because a remembered constant
  gets compared against instead of re-measured.
- **One plan cites another by name and path, never by rank.** A citation that encodes a position is
  wrong the moment anything above it moves, and nothing reports that it went wrong.

The ranking is itself a plan, and is subject to change.

## Parallel priority

**[Installable releases](tools/releases.md) starts alongside the ranked work, not after it.** Most
documentation and packaging can be isolated to `docs/`, `plans/` and `infra/`; keep the README entry
point, build integration and release workflows narrowly scoped. The [source-install
recipe](../docs/deployment/source.md) needs clean-machine qualification, and portable Linux/macOS
amd64/arm64 release bundles are the first new deployment to qualify against the plan's archive
contract.

**This does not demote or reorder the shared-runtime work below.** Documentation, image builds,
chart templates and deployment tests proceed against agreed contracts. Asset resolution and
distributed execution still need coordinated changes to the CLI, runner, store, queue and existing
UI states: agree those interfaces with the affected workstreams, integrate in small tested changes,
and keep every acceptance gate.

**[A query request says enough to write the query](ui/codeql-requests.md) also starts alongside the
ranked work, by the operator's call.** What is left: tag terms in the Explorer, a decision on how
wide the catalog may be before tag chips go in, re-recording the fixture corpus without the removed
acceptance, the per-event cost of a session's audit capture, and the real-corpus check with
screenshots. It touches the view language, the catalog, `cmd/abom-corpus` and the authoring harness,
not the graph.

## Production readiness

A hosted, scaled-out instance is one body of work, developed and verified as a unit and submitted as a
series of related pull requests. Of the six requirements a customer raised, two have work left:
production hosting that runs CodeQL in parallel (3) needs [scale](tools/scale.md) and
[EKS](tools/kubernetes.md), and authentication and authorization (7) needs [what is
open](api/access.md).

What follows, in order. The first is ranked above everything below by your decision: without it a
hosted instance has no query authoring.

1. **[Authoring sessions run as their own worker pool](api/authoring-workers.md)** — built and
   tested, and the authoring image builds from its lock; what is left is a drill on kind with a real
   Copilot session and a real draft, and closing the agent's path to the cluster's DNS.
2. **[Who may use a hosted instance](api/access.md)** — what only a second account and an EKS
   cluster can show: a role removed within its window, and the KMS signer.
3. **[100,000 repositories: where the time goes, and the next limit](tools/scale.md)** — ranked
   above EKS by your decision, because a hosted instance is sized from it. The single writer's
   per-cycle derivation is the next limit, then GitHub's budget; the ramp's knee is yet to be repeated.
4. **[ABOM on Kubernetes, past kind](tools/kubernetes.md)** — EKS end to end, and published images
   and chart.

## Ranked next

**Closure databases are built, and inert.** Every reader that says what runs follows the commit a
workflow's lock selects ([how](../docs/architecture.md#locks)), and a closure stages exactly that,
recording what it finds as [extended evidence](../docs/architecture.md#analysis-modes) that no
existing total reads. The QL-as-a-Service loop is built as far as `review`;
[`docs/architecture.md`](../docs/architecture.md) says what each step does and refuses. **The
published pack is deferred until much later**, and checking a comparison against what appears once
it is live waits with it.

**The graph is being rebuilt around commits, for an enterprise.** By the operator's decision ABOM
is to represent many organizations in one instance, up to 100,000 repositories each, current as
commits land, with its own correctness measured continuously by `codeql-abom check`
([how](../docs/architecture.md#how-it-is-tested)). **What it finds ranks the work.** Distributed
execution and deployment qualification remain the parallel enterprise work; storage semantics are
defined in [the architecture](../docs/architecture.md#the-graph--a-projection-of-the-evidence). The
checks still unbuilt live in the plans that own what they depend on, and `codeql-abom check` names
each one's plan.

1. **[A production instance does not need a person's token](api/production-credentials.md)** —
   built and measured live on `has-ghas` with no `gh` reachable. Left: what GitHub answers when an
   organization refuses App Copilot requests, and a security manager's own `admin:org` token. Kept
   first, by the operator's ranking, until those two are measured.
2. **[A failed authoring session resumes from the step on screen](api/qlaas-loop.md)** — the loop is
   built as far as `review`, and a session already runs on the runtime's model list; what is left is
   the picker, resuming, and the tools and Actions fixtures real requests asked for.
3. **[Practice safely in a startup-only Demo instance](tools/demo-mode.md)** — a marked Demo serves
   fictional repositories from a loopback-only simulated GitHub; [the repository's default dev
   container](../.devcontainer/devcontainer.json) is its ephemeral Codespace. Next: observe a
   session finish and calibrate the Codespace's credit limit from it, finish qualifying that
   Codespace (a session's hosts, token type, the prebuild, zero retention), admit the Demo's user to
   its own loopback services only, then comparison provenance, linked examples, practice for the
   remaining lessons, and the scripted offline profile.
4. **[Hiding something is a decision somebody signs](db/exclusions-and-exceptions.md)** — every
   organization carries things it has decided not to look at and things it has decided not to act on
   yet. `abom_policy_waiver` already models both, with a required reason, an author, and an expiry
   that is required for an exception, but reaches nothing but a policy verdict. What is owed is a
   scope beyond one policy, an exclusion that actually stops work, an exception that hides a result
   while the work still runs and records, and a screen that refuses to write either without a reason
   and a review date.
5. **[Use GitHub's tooling to keep workflow locks current](tools/actions-lock.md)** — ranked here
  for the compatibility matrix and supported-workflow documentation that can start locally.
  Record the pinned toolchain and existing evidence without treating this repository's observed
  enforcement as proof for other platforms or nested pins. New enforcement experiments and an
  observed Dependabot update of workflow and lock need an approved target, coordinated with
  [the native coverage crosscheck](api/dependency-graph-crosscheck.md). GitHub owns generation
  and verification, not a second ABOM pinning tool.
6. **[Measure native Actions coverage before filling a gap](api/dependency-graph-crosscheck.md)** —
  the isolated source-extraction comparison at identical commits runs continuously against GitHub's
  own parsers as the checker's check 1; native lock evidence and the reference action's parser are
  still to compare over the same trees, and need no submission or live test target.
  Deployed DG/SBOM ingestion, advisory alerts and update PRs require separate evidence on an
  approved clean target, without historical custom submissions masquerading as native data.
  A default-branch SBOM cannot replace a pinned revision. Publication expansion waits for a
  concrete residual gap; this comparison does not promise one exists.
7. **[A gate that blocks, and can say whose rule it was](api/verdict-gate.md)** — ABOM can apply
    declared policy to an organization's recorded transitive dependency evidence. **The policy half
    is built**, so what remains is the base-versus-head closure diff, the verdict endpoint and the
    check run, over `store.EvaluatePolicy` rather than a second engine. Effective base/head
    comparison uses the [recorded lock contexts](../docs/architecture.md#locks). Its verdict-only
    client remains deferred in [api/abom-check.md](api/abom-check.md).
8. **[A commit-pinned action can still be named as a version](db/version-resolution.md)** — measured
    crawl mappings already feed versions into the existing submission path. Remaining lookup fills
    version-evidence gaps, including native lock refs whose release association is unverified;
    it never substitutes a live tag for the commit a [lock selects](../docs/architecture.md#locks). Direct-pin publication and upstream aliases remain deferred until [the native coverage
    crosscheck](api/dependency-graph-crosscheck.md) establishes a native gap.
9. **[A finding that stops being reported is never removed](db/finding-lifecycle.md)** — unblocked.
    The sweep has only run where nothing was sighted, so it has proved nothing; the crawled
    organization holds **10,192 finding sightings**, so the tombstone and the `_live` view can be
    exercised against a finding that really does stop being reported. **First, the report judges a
    finding by runs of its suite rather than of its rule**, and never by a crawl lane.
10. **[The same graph draws a different picture every time](ui/graph-layout.md)** — a decision a
    reader has to settle rather than work, and three defects that are work. **The canvas
    measurement narrows the decision**: every built-in places 4 ranks deep, so height is constant
    and width grows with the population; the question is whether a ranked layout suits a graph this
    shallow, and two of six built-ins cannot be placed at all. **Still not a performance fix**:
    removing every edge from the whole-corpus view reaches 4.8 FPS, so the ceiling is the renderer.
    The defects: an address carrying any *Group by* but Owner never finishes drawing; a
    neighborhood drawn with Stable layout on collapses into a line ([the closure
    figure](ui/closure-figure.md)'s placement, which lays out a subset alone, is built for it to
    use); and a key ending in a backslash comes back from Graphviz under another name, so the export
    never places it.
11. **[Remediation summarizes two things into their more reassuring halves](ui/remediation-honesty.md)**
    — down to one half, and that half is **latent rather than live**: `fixable` is one boolean over
    an advisory whose ranges include **no fix published**, with 5 repositories sitting in exactly
    that range, and it reaches **no column today**. That makes it cheaper to settle, not safer to
    ignore: the next surface wanting a Fix column will find it and believe it.
12. **[A backup is a command, not a thing everybody is told to remember](db/backup-and-restore.md)**
    — the correct incantation is written in the working-style instructions, printed by `make e2e`
    when it refuses the working database, and implemented nowhere. Getting it wrong raises no error:
    `cp` does not read the WAL, so the baseline is silently missing recent commits — and neither
    does a `.backup` taken through `immutable=1`, the form the data-efficiency review skill and the
    bench hint give. The half that is a correctness fix rather than an ergonomic one is the epoch:
    a restore moves generation history backwards underneath every connected client, and nothing
    currently tells them to reload.
13. **[Code quality, measured by our own tool](tools/code-quality.md)** — the gate holds new
    findings at zero in all five analyses; what is left is complexity, which no query reports as a
    finding. The plan holds the count and which functions wait on tests they do not have yet.
    Cleanup rather than risk reduction, which is why it sits here.
14. **[The crawl says what it is doing, wherever a reader is](ui/crawl-visibility.md)** — down to
    how Settings is grouped: it holds four unrelated decisions in one scroll, and an on-demand run
    is visible only on the CodeQL page's Runs tab while it spends the same cores.
15. **[An action remembers its upstream without becoming it](db/fork-provenance.md)** — forks and
    naming-convention mirrors need attributed upstream context without replacing the declared
    dependency or inventing a `uses:` edge. Same-host identity collection can start independently;
    cross-host lookup consumes [GitHub hosts](api/github-hosts.md), and version explanations
    consume measured evidence from [version resolution](db/version-resolution.md).
16. **[A repository lookup names its host and its credential](api/github-hosts.md)** — Git, REST
    and `gh` currently choose destinations separately. Start with a shared host/identity contract
    and two-host tests, preserving declared ownership and destination-scoped credentials.
    Coordinate cache identity with the [checkout cache](db/checkout-cache.md), which keys a fetch by
    commit and sparse filter and carries no host in that key; advertising enterprise-host support
    still requires an authorized environment, not only mocks.
17. **[Record the container references Actions actually declares](db/container-inventory.md)** —
    job/service images, Docker action metadata and referenced Dockerfile `FROM` declarations are a
    broader inventory than the existing `docker://` edges. Begin with a literal-source coverage
    spike and the shared adapter contract; full dynamic/dataflow resolution is not a prerequisite.
    No image execution, package scanning or GitHub container-alert claim is included.
18. **[Reach is computed one way, and nothing checks it](ql/reachability-crosscheck.md)** —
    unblocked by closure databases, and ranked last because nothing a reader sees moves until its
    third item reports the comparison. A CodeQL walk over each owned repository's closure is a
    second derivation of reach sharing no code with the Go walk. A closure stages callables only,
    so both walks stop at the same leaves — every JavaScript and Docker action — and differ only
    where one is wrong or the other has no coverage, such as the 9 of 28 owned repositories the
    crawl never analyzed.

**[Fork provenance](db/fork-provenance.md), [GitHub hosts](api/github-hosts.md) and [container
inventory](db/container-inventory.md) keep their relative priority.** They capture
lessons from Jesse Houwing's
[actions-dependency-submission](https://github.com/jessehouwing/actions-dependency-submission),
raised in [issue #18](https://github.com/advanced-security/codeql-abom/issues/18). Existing owners
hold action packaging, version lookup, submission and extraction comparisons rather than new plans
duplicating them. They supplement native locks: repository IDs do not establish ancestry, a host
field does not prove platform support, and action pins do not inventory containers. `abom-check`
remains deferred and verdict-only; publisher expansion awaits [the native coverage
crosscheck](api/dependency-graph-crosscheck.md)'s native comparison.

**GitHub's native tooling owns lock generation, verification and updates**; ABOM reuses its
released contracts and exposes unknown coverage rather than guessing rollout. A closure database
stages the commit a governing lock selects, never the current tag.

**Everything above rests on two data sets**: a crawled organization for before/after diffs, and
a deterministic fixture corpus that gates every pull request both empty and populated. A closure
database's claim — every existing total unchanged — is checked against the first, endpoint by
endpoint. What remains of the scope refactoring, where a named scope means the same thing on every
surface, is [Exclusions and exceptions](db/exclusions-and-exceptions.md).

**The ordering is a decision, not drift.** Production credentials lead, by the operator's decision,
until what was built is measured against GitHub: a credential split nobody has watched mint a
Copilot token has not shown that a production instance authors without a person. [Demo](tools/demo-mode.md)
stays immediately beneath the QLaaS loop so first-release safe practice extends the [Tutorial
experience](../docs/tutorials.md). Exclusions lead the remainder, because hiding something is the
next claim an organization makes about its own data, and nothing records who made it. Enterprise
scale and commit-awareness underpin the remaining work, and the interface entries follow because
each is a claim a reader can already see and misread. The [database cache](db/database-cache.md)
holds 848 directories no row records, which its plan leaves to the operator. Disagreeing with that is
the point of writing it down.

**A query version's `deploy` rung is still set by hand.** `test`, `extended-test` and `review`
are earned, as [`docs/architecture.md`](../docs/architecture.md#what-produces-the-data) states;
[pack promotion](ql/pack-promotion.md), deferred until much later, owns what would earn `deploy`
beyond ABOM. A version at an unearned rung is the same shape of claim as a measurement nobody took.

**Investigate before refining.** An entry above may be carrying a number that has since moved;
reconcile before starting. A measurement that answers *no change* is a result, not a gap.

## Deferred, and why

Not ranked, because nobody can start them here. Each keeps its plan and is refined there; none is a
refusal.

- **[A query leaves ABOM as a published pack, never as an alert](ql/pack-promotion.md)** —
  deferred by decision until much later. `deploy` rewrites a local suite a tier can bind, and stays
  a stage set by hand while this waits. The upload route is **refused rather than deferred**; a
  configuration file applied through the `github-codeql-config-file` property lets the organization
  add a pack through its own consent, so **no alert exists that a person did not choose**. ABOM's
  own packs currently resolve from a checkout of this repository. [Releases](tools/releases.md)
  owns bundling them for installed runtimes; that does not require or resume registry publication.
- **[A client in the workflow, thin enough to trust](api/abom-check.md)** — deferred by decision
  rather than by obstacle. Its planned release is verdict-only, over exact base/head commits and
  their lock contexts. It performs no analysis or native fixing and has no submission authority.
  Scoped reads and a stable evidence contract precede release; publisher expansion is deferred
  pending the native capability comparison, not bundled with lock adoption.
- **[A coverage gap names its cause](api/ghas-enablement.md)** — needs a released v2 of
  `gh-ghas-audit`. The contract is its `schema_version`, never a branch, and pinning a version that
  does not exist yet means building against something that still moves.
- **[A retained database is an archive, not a directory](db/codeql-db-bundling.md)** — deferred by
  decision. `codeql database bundle` turns 19.4 MB of retained database into a **264 KB** archive,
  but a restore costs 1.24 s against a 387 ms query and cannot be skipped, and extraction has never
  been timed against it, so adopting the archive now would trade a disk problem for a latency
  problem on an assumption. Its first item needs none of that: two thirds of every retained
  database is build logs nothing reads.
- **[An address the enterprise can reach, and an identity it granted](api/enterprise-server.md)** —
  ABOM runs as a private GitHub App and writes nothing; measuring its Copilot grant is
  [production credentials](api/production-credentials.md), not this deferral. Deferred: the EKS
  ingress the [production readiness](#production-readiness) work builds is what this address
  becomes, and workflow callers wait on it. Installing on a second account waits on a decision the
  plan names: a private App installs only on its owner.
- **[Findings are a pluggable class](db/finding-providers.md)** — the seam is built and carries real
  data; a second provider is deferred by decision.
- **[Every action has an API](api/api-first-invariant.md)** — already true, and not yet provable.
  Upkeep, with no client that needs it until the gate does.
- **[Collapse `name@ref` back to one node](ui/explorer-references.md)** — per-reference nodes are the
  useful default and the only behavior. The counts for the other reading already ride on every node.
- **[Retain guarded submissions until native coverage is measured](api/dependency-submission.md)** —
  ABOM submits no dependency snapshots at this time, by the operator's decision: the newer route is
  a repository adopting `actions.lock` itself, which [the native coverage
  crosscheck](api/dependency-graph-crosscheck.md) measures. The guarded operator-token submission and
  its ledger stay as built and unextended; new client modes, write grants and automation are
  deferred, and a server reading as the App submits nothing. The crosscheck must demonstrate a
  residual gap before expansion is reopened, and native replacement would require a deliberate
  release of historical snapshots on approved targets, not simply removing code. No timer or
  automatic first submission is introduced.
- **[A reference is known, or it is unknown in a way that can be named](ql/semantic-model.md)** —
  unblocked for design: dataflow crosses a `uses:` boundary at any depth once the callee is staged,
  so a [closure database](../docs/architecture.md#analysis-modes) gives it real flow. One bucket
  currently holds a literal matrix, an environment variable set two jobs earlier, and `uses:` built
  from `github.event`, which is an attacker choosing what runs. `abom_observation` already keeps
  both readings of a changed fact and refuses to pick a winner between two, so the storage for this
  exists and the work is naming. Shaped so a second adapter — a Dockerized action's image, a
  JavaScript action's own dependencies, a shell script a composite action calls — is addable; those
  implementations are not in this plan. [Container inventory](db/container-inventory.md) owns
  container declarations, not image contents. The shared model remains unranked.
- **[A report somebody can hand to somebody else](ui/printable-report.md)** — still blocked on
  [graph layout](ui/graph-layout.md): what cannot be printed is a **161:1** canvas, and a scope wide
  enough to be worth reporting on may not be placeable at all. The bill of materials is the other
  half: a document with no way to carry the picture. The SVG writer it needs is built, in
  `internal/figure`, for one node's closure.

## Built, with refinements nobody has ranked

These plans describe workstreams that are built and carrying real data, each with a short list of
refinements. None is the next thing to build, and each is listed because a plan in neither the
ranking nor *Deferred* is invisible. Promote one when a refinement blocks something ranked or a
measurement makes it urgent; a refinement list is a poor place for a failing verification criterion.

| Plan | What its refinements are about |
| --- | --- |
| [api/advisories.md](api/advisories.md) | refresh cadence and what an age ceiling should cost |
| [api/query-simulation.md](api/query-simulation.md) | checking a comparison once a pack is live, which waits with pack promotion; separating what a pack adds from what a CodeQL upgrade alone raises; enablement from the audit |
| [api/query-suites.md](api/query-suites.md) | suite staleness, and streaming result sets out of BQRS; query identity is the catalog's, which [`docs/architecture.md`](../docs/architecture.md#what-produces-the-data) describes |
| [api/reachability.md](api/reachability.md) | all-routes reach, and `needs:` ordering nothing renders |
| [db/analysis-ledger.md](db/analysis-ledger.md) | what a run records, and how a change to any of it reaches work already on record |
| [db/checkout-cache.md](db/checkout-cache.md) | flipping retention on by default, and eviction that reads the queue |
| [db/database-cache.md](db/database-cache.md) | the same two for retained CodeQL databases, and a run that must not evict its own working set |
| [db/data-efficiency.md](db/data-efficiency.md) | the standing cost review; one endpoint is still linear in rows |
| [db/declaration-provenance.md](db/declaration-provenance.md) | how a declaration arrived, and what contradicts it |
| [db/observations.md](db/observations.md) | the fact table's keys and its readers |
| [db/owned-scope.md](db/owned-scope.md) | exclude lists, deferred by decision, and a browser gate that never draws the declaration picker |
| [db/pruning.md](db/pruning.md) | whether tombstones ever expire on their own |
| [db/ref-provenance.md](db/ref-provenance.md) | requested refs, governing locks and analyzed commits through the ledger |
| [db/supply-chain.md](db/supply-chain.md) | classification over the reachable dependency closure |
| [ui/closure-figure.md](ui/closure-figure.md) | the Explorer's terms on a details page's figure, and precomputing figures if drawing them on arrival stops being cheap |
| [ui/theme.md](ui/theme.md) | whether a color still names the same thing after a theme toggle |
| [ui/tier-suites.md](ui/tier-suites.md) | per-tier suite binding, its precedence, and cost guidance for a tier's re-analysis |

## Not doing, and why

- **A query is not exported to S3.** It goes to a GitHub repository, through a publisher App that may
  write there and nowhere else, which keeps a hosted instance on least-privilege GitHub permissions.
  S3 is reconsidered only once that route is shown to fall short for someone.
- **ABOM does not change a repository's code scanning configuration.** By the operator's decision,
  default setup and its languages are the repository owner's to change outside ABOM, so the App asks
  for no administration write and a server reading as it refuses to start with a write target. The
  operator-token batch writer is not extended, and its live verification is not pursued. ABOM still
  reads and reports whether each owned repository's Actions code is scanned.

## Gaps with a decision to make

- **An agent that investigates a checker disagreement is designed and unbuilt.** A person would
  start a Copilot SDK session from a disagreement, confined as authoring sessions are, with its own
  credit pool, leaving a reproduction and a draft failing fixture for a person to review and writing
  nothing to GitHub; its classification would be a suggestion beside the rule's, never evidence.
  Every disagreement the checker has found so far was explained by reading two queries. **The
  decision is whether the volume of disagreements ever outruns the people reading them.**
- **A change can refuse a skip without being able to select the work it made stale.**
  `expand.pendingWork` reads repository, commit, query id, pack digest, CodeQL version and the
  sparse filter the database was built from — but a refusal only moves work that is **queued**, and
  `store.RequeueStale` selects on `cli_version` and `pack_digest` alone. So widening
  `sparsePatterns` re-measures whatever happens to be on the queue and silently leaves everything
  already `done` measured the old way. A Go-side change to how results are *read* is worse: it is
  not a dimension at all, invalidates nothing, and re-analysis of an unchanged commit is skipped,
  by an on-demand run as much as by the crawl — the repository analysis lane solves that with a
  build-stamped extractor version and the expand lane has no equivalent. **Two decisions, not one:
  how a Go interpretation change gets a version (a flag, a build-stamped constant, or a hash of the
  interpreting code), and what shape a requeue takes so that the next dimension does not need
  another one** — `Store.Reobserve`, selecting on whether an edges run kept sighting content, is
  already a third. The recorded `mode`, and the query and rule versions every evaluation records,
  must also be selectable. See [`db/analysis-ledger.md`](db/analysis-ledger.md), which holds both as
  pending items. **It is here rather than in the ranking because the first is a fork nobody has
  taken**, and it is ranked the moment one is — the requeue shape is ordinary work after that, and
  63 edges are already waiting on it.
- **The ownership gate is inert on an existing install until somebody refreshes.** A declaration
  roots nothing unless a recorded token scope says the membership list could have been complete, and
  a corpus verified before the `scopes` column carries NULL everywhere, so nothing can be
  contradicted. Conservative by design. **The decision is whether the server prompts, refreshes on
  start, or leaves it alone.**
- **A finding nobody attributed is invisible to a policy.** The evaluation runs through
  `abom_finding_node`, so a finding no node carries cannot be refused by a gate. On the crawled
  organization **520 findings across 51 repositories are linked to no node**. **The cause is
  reproducible** (`internal/ingest/marker_test.go`, on CLI-generated fixtures): a composite action
  that names no `uses:` is **not a node at all**, because the graph models what a `uses:` line
  touches — so a finding reported on it attaches to nothing. The same fixture shows the second half:
  a finding on a job lands on its *workflow*, because `store.LinkFindingsToNodes` matches by `path`
  and only its first pass matches a line. **The decision is whether attribution should be repaired —
  which needs a line range on the node, a schema change — or whether an unattributable finding is a
  permanent class the gate names and steps around.** A crawl seeded with the experimental marker is
  the right thing to re-measure against: the marker reports on every job and composite action, so
  the share it fails to attach sizes the gap directly. Take the number once a round has finished,
  because attribution runs at the end of one. **A closure makes this gap the one that matters
  most**: a cross-boundary injection lands in the callee's `run:`, and on the staged fixture
  (`testdata/closure`) both such sinks — a composite of `run:` steps and a reusable workflow with no
  `uses:` — attach to no node. On the crawled organization the 6 closure findings attached to
  nothing were already unattached regularly.
- **A configured property key can group an organization into a unit nobody chose.** GitHub lets a
  custom property be required with a default, so every repository carries a value and none is
  unset. Measured on the reference organization: `business_id` places **8 of 25 repositories in the
  default `0`**, and `phi-scan` places all 25 in `scan-pending`. The breakdown marks the declared
  default so it can be told from a choice. **The decision is whether a default bucket may scope a
  policy, a campaign or a report at all**, or whether being in one is grounds for asking somebody to
  pick.
- **Three places show a reader a number they cannot reconcile.** The Coverage unit sorts by
  score while the crawl claims by depth, so the order shown is not the order that will happen.
  Discovery's tier chips and its objective panel decompose one queue two ways that do not sum alike,
  with nothing saying why. And the Bill of Materials states how many findings lack a run key, hash or
  digest without letting a reader see which run produced any given finding.
- **`abom_surface` is a read model nothing writes to.** It declares `permissions`,
  `permissions_scope`, `triggers`, `runs_on`, `uses_secrets_inherit`, `is_privileged` and
  `is_externally_trigger` — note the truncated column name — and holds **0 rows** on the crawled
  organization, whose `abom_observation` carries all seven facts, 54,465 rows of them, keyed to jobs. Anything
  built against the table would render seven blank columns. **The decision is whether it is
  populated and becomes the fast path for the job and workflow columns, or dropped.** Until then the
  observation table is the only source, and a reader of the schema has no way to tell.
- **`org:$` is a parse artifact presented to a reader as an account.** An unexpanded `${{ }}`
  expression promoted to an owner.
  [`db/unresolved-references.md`](db/unresolved-references.md) owns the root cause and does not
  mention that it reaches the graph as an organization. Name them as synthetic, or stop promoting
  them.

## Reasoning worth keeping

The reasoning git history does not carry lives in the git-ignored [`plans/implemented.md`](implemented.md),
which may not exist on a fresh clone; see
[`maintain-abom-plans`](../.github/skills/maintain-abom-plans/SKILL.md).
