# 100,000 repositories: where the time goes, and the next limit

**Status:** Runs on kind against a simulated enterprise of up to 100,000 repositories, with real
CodeQL analyzing synthetic Actions code. Instruments name what holds a change back. A ramp names the
step where changes arrive faster than they settle. The single writer's per-cycle work is the next limit.

## Why this exists

ABOM is meant to watch 10,000 to 100,000 repositories, and no real organization anyone can crawl for
a test is that size. A crawl of real repositories measures GitHub's latency and somebody else's code
rather than ABOM. For CodeQL for GitHub Actions, a repository is its workflows, its actions, their
scripts and their history; whether anybody wrote them for real does not change what the extractor
reads. The scale target is therefore a world drawn from a small pool of real Actions code and varied
by recombination. A simulated GitHub serves it, and an oracle knows every edge it holds. The run
ramps how fast that world changes until analysis no longer keeps up, then names what was full.

These already exist; don't rebuild them:

- **The world.** `internal/synthetic` draws it from `(generation, seed, repositories, profile)` over
  the template pool in `testdata/corpus`. `infra/tests/kind/profiles/ten-organizations.json` is the
  100,000-repository shape.
- **The simulated GitHub.** `internal/simgithub` serves the world:
  - GraphQL listing, the REST surface the App manifest declares, git over HTTPS and App tokens;
  - Enterprise Cloud's primary and secondary limits;
  - a clock that pushes each commit as a signed delivery on a relay channel;
  - lost and delayed deliveries, decided deterministically from each delivery's id.
- **The run's tools.** `abom-sim` serves the world, sets its clock, carries ABOM's analyzed commits
  for freshness (`lag`), compares ABOM's graph with the world (`oracle`), and reports a run and its
  knee (`report`).
- **The instruments.** `/metrics` serves:
  - change lag and the backlog, from a ledger on the queue;
  - stage time and CPU from grant to settle, with a worker's own stages carried in its signed result;
  - what is full, and coverage from a snapshot no scrape waits on.

  A slow change's trace reaches Tempo from the lag histogram's exemplar. The dashboards are in
  `infra/k8s/dashboards`.
- **The harness.** `infra/tests/kind/up.sh` sizes and deploys the cluster. `stress.sh` deploys the
  simulator, Prometheus, Grafana and Tempo, ramps the clock and keeps a TSDB snapshot.

## Pending

Each item is measured with `stress.sh`, whose `pg_stat_statements` and stage dashboards name the next
one.

1. **The ramp names the same knee twice, and what was starved.** On a settled world, a repeat with
   the same world and schedule must name the same step. A run starved on purpose (concurrency 4, or
   the simulator's `--latency` raised) must name what was starved. A backlog's growth is judged
   against three deviations of what arrivals and settles vary by.
2. **Derivation that does not read the whole graph.** Each cycle's incremental derivation loads and
   digests every node and reads every node's stored mark. Containment reads every node and holding.
   Both do this to find the few hundred that changed, so the cost is linear in the graph, every cycle,
   on the writer's connection. At 3,500 of 100,000 analyzed, a derivation takes 4.4 s and a full
   recompute 9.3 s. Drive both from the change feed's nodes.
3. **A settle in one transaction.** Settling one result is dozens of transactions. Each spends four
   round trips on its fence (begin, the publication lock, a clock and a lease read), and COMMIT's WAL
   flush is most of the writer's executing time. Settle a result in one transaction. Folding the
   fence's reads into one statement would read the clock before a wait for the lease's row, which could
   admit a lease that expired during the wait, so keep them apart.
4. **The lock walk's roots.** To answer for one repository it reads every current root, all of the
   frontier: 24 ms a settle of a locked repository at 95,000 queued. Scope it to the repository and
   the locks that name it.
5. **Deliveries behind the writer.** A webhook is acknowledged once its delivery is recorded, which
   waits for the writer's connection. GitHub abandons a delivery after 10 s and does not send it again.
   Keep every operation on the writer well under 10 s, or record deliveries somewhere that does not
   wait for it. Measure p99 through a full recompute at 100,000.
6. **The setup view costs more to plan than to run.** It takes 6.5 ms to plan and 0.4 ms to run, about
   12 times a result. A prepared statement makes it worse: after five custom plans PostgreSQL picks a
   generic plan that reads every repository. Read what a reading decides from the tables behind the
   view, or keep a repository's class for one reading.
7. **The interface beside a saturated crawl.** With 100,000 owned and 4,500 analyzed, `/api/summary`
   took 1.7 s and `/api/discovery/status` 2.3 s at p95. Each read counts every owned repository at
   0.2–0.6 s of the database. Serve those counts from a snapshot, as `/metrics` does. A read cancels
   nothing when its caller leaves, so cancel the query with the request. The read pool is one
   connection, because declaration answers live in connection-local temporary tables; more readers
   need those kept where any connection reads them. Holding every walk in memory to write them at
   once costs about 250 MB at 100,000.
8. **GitHub's budget at 100,000.** One installation's REST budget, 15,000 requests an hour on
   Enterprise Cloud, is what 100,000 repositories exhaust first:
   - reading a repository's setup and protected branches costs 2–3 requests;
   - each analysis costs 4–5 more.

   Fixes:
   - admit from the setup reading when it is fresh;
   - ask code scanning only where the setup reading says it holds a database;
   - make every re-read conditional;
   - give readings a share of the budget rather than all of what is left;
   - time the limiter's wait as a stage.
9. **Readings that survive a restart.** What a listing hands to be read beside the crawl is held in
   memory, so a coordinator restarted midway leaves the rest unread until the next full listing. Seed
   the reader from owned repositories that have no reading.
10. **Half of each analysis is a second evaluator.** The findings suites run as a `database analyze`
    in a JVM of their own, after the graph's queries ran in the worker's query server, which already
    holds the database and the library predicates both evaluate. Run them in that evaluator. At 15–20
    CPU-seconds an analysis, a first pass of 100,000 is about 500 CPU-hours. Until then the idle query
    server keeps its heap while `database analyze` runs, each told three fifths of the Job's memory.
11. **The object store at 100,000.** `sarif/` keeps two objects an analysis and never expires them.
    Measure the store's memory and the cost of deleting landed attempts across a full pass.
12. **The simulator and oracle at 100,000.**
    - The simulator: histories render when first asked and are held in a cache of 4,096, so a
      100,000-repository crawl evicts and renders them again. Measure the simulator's CPU before
      believing a 100,000-repository run's numbers.
    - The oracle: it reads the whole native export into memory. Page it by repository.
13. **A world that behaves like GitHub, not only one shaped like it.**
    - **Lost deliveries.** Run a ramp step with a share of deliveries lost, and read how long such a
      push waits for the poll or the sweep, from the change lag by `via`.
    - **Shared templates.** Every repository's indexed content is its own, so the ledger's settle from
      identical content never runs. Draw families of repositories sharing a workflow set, at a rate
      measured from a real organization.
14. **More varied templates.** Seed the pool from public Actions code too: workflows, composite
    actions and their scripts, only from repositories whose license allows it. Calibrate the profile
    against what real organizations hold, measured once and recorded with its source. Scraped code is
    a seed for variety, never the only source.
15. **Dashboards in the chart.** Ship them as optional `grafana_dashboard` ConfigMaps once they have
    held through a repeated ramp. Depends on 1.
16. **A simulated model for authoring at scale.** QL-as-a-Service sessions against a model endpoint
    that answers deterministically, so authoring pools scale without spending credits. Deferred until
    authoring has run once for real on kind ([authoring workers](../api/authoring-workers.md)).
17. **A pause waits for claims no Job has started.** The standing pool holds `max(--expand-limit,
    --concurrency)` claims and hands them to Jobs as slots free. A pause stops new claims, but every
    held claim still runs, so the pause lasts `limit / concurrency` analyses. On kind, with 3 slots
    and 20 claims, 17 were held at the pause and took 5.4 minutes to drain. With the chart's 12
    slots, it takes two analyses. On a pause, hand a claim no Job has started back to the queue
    unattempted. It must not count as an attempt, or a pause would push work towards the attempt
    ceiling that marks it stuck.

## The constraints that must not be broken

**No per-repository read stands between a listing and its queue.** Each costs GitHub's budget per
repository. A listing records and queues. What each repository protects and how its code scanning is
set up are read beside the crawl, and only a repository somebody named is read before it is claimed.

**Nothing the loop runs every cycle reads the whole graph.** Containment, reach and exposure are
derived from what changed or from a lean read.

**A Job's CPU limit is what CodeQL sizes itself to.** Uncapped, the JVM sizes its threads from the
node and spends 60% more CPU on the same analysis.

**No label names a repository, reference, owner or attempt.** Cardinality stays flat from 100
repositories to 100,000. The ledger and a trace say which change was slow, never Prometheus.

**A scrape reads no store.** It is served from a snapshot, so it costs the same at 100,000 as at 100.

**Absent is not zero.** A stage nobody measured has no sample, an empty queue has no oldest spell, and
a spell begun before the ledger existed has no start.

**A measurement is never a verdict.** Nothing here feeds a finding, a gate or what the interface
asserts about the graph.

**Workers gain no telemetry channel.** Tracing is off unless an endpoint is named, and a span carries
only allowlisted attributes, never a token, a payload or a grant.

**Health is the process answering.** Lag and backlog alert on their own.

**Truth stays in the harness.** ABOM never reads the simulator's private surface. Lag against when a
commit was made is the harness's figure; ABOM's own lag starts when ABOM observed the change.

**The simulator never fabricates a verdict.** Its code scanning answers carry no rule and no result.

**A simulated world cannot be mistaken for a real one.** The store records the world it was built
from and refuses another. Only the chart's simulation profile reads a simulated GitHub, and only
there does the egress proxy admit an exact private `host:port`, and only for pools that read GitHub.

**A world is a pure function of its inputs.** Changing what the generator draws bumps `Generation`,
so a world ID never names two different worlds. The golden test in `internal/synthetic` holds it.

**Nothing a worker reaches controls the simulation.** The clock, the freshness readings and the relay
are served on their own address (`serve --control-addr`), which no egress listener admits.

**The oracle judges only what GitHub would accept.** A reference GitHub rejects, a refless remote or
an invalid owner is counted as unjudged, never as a discrepancy either way.

## Verification

- On kind, against a 100,000-repository world with the workers saturated:
  - the oracle finds no discrepancy in what ABOM read;
  - nothing the coordinator, its database or the egress proxy runs is preempted or evicted;
  - the coordinator's API stays under a second at p95;
  - analyses an hour rise with Jobs until GitHub's budget, not the store, holds them.
- A ramp names a knee, and a repeat on the same world and schedule names the same step. A starved
  resource is named. A slow change's trace opens from the p99 exemplar.
- The stage shares sum to the lag, within the histograms' bucket error.
