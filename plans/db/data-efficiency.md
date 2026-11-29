# Data efficiency: measured cost of the graph, and what breaks first

**Status:** The correlated-subquery family is closed, and the indexes a read needs now exist on
every database rather than only on one built by the seed. Six items are open, one of them a
disagreement between a passing unit test and the stored data.

## Why this exists

The graph is collected, stored, traversed, filtered and shipped, and each of those costs grows
with what the crawl walked through rather than with anything an operator declared. The ceiling is
rarely where it is looked for: frame rate is a function of node count and of nothing else, and
removing *every* edge from the whole-corpus view still reaches only 4.8 FPS. This file is the
standing record for the review described in
[refine-abom-data-structures-and-algorithms](../../.github/skills/refine-abom-data-structures-and-algorithms/SKILL.md).

## Pending

1. **`/api/actions` still issues one query per row.** `ActionsInventory` calls `referencesTo` in a
   loop, so cost stays linear in rows returned — **172 ms for 1,585** on the crawled organization,
   against 7.8 ms for 1,778 rows from `/api/nodes`, which has no such loop. That is down from 2.7 s,
   because the index the query needed was declared and had never been built; the remaining gap is
   the loop itself. Fold the references into the main query as a grouped join. Lower priority now
   that the page default (`top=200`) answers in 48 ms, but the linear factor returns at scale.
2. **`ReachOfNode` calls `Builder.load()` per request** — a full in-memory graph load to answer
   one node's reach. `abom_node_reach` now stores the pairs with their hop count, so this can be a
   read rather than a walk.
3. **Steps are focus-scoped but not focus-*fetched*.** The toggle requires a selection, which
   stops the global case, but the payload behind it is still `/api/graph/full?steps=true`.
4. **The frontier's repository arm and the stored data disagree, and the unit test passes anyway.**
   That arm requires `f.depth = 0`. Measured once against a corpus that has since been retired, no
   depth-0 rows existed at all, so no repository node reached a queue row through it — while
   `TestARepositoryCarriesTheAnalysisStateOfItsOwnQueueRow` passes, because it enqueues at depth
   0. Either the fixture is not a shape the crawl produces, or the arm is keyed on the wrong
   thing. Re-measure against a declared organization, then settle which before either is changed.
5. **Two edge facts are derived only by a rebuild.** The finding-route and owned-depth closures cost
   0.67 s on the crawled organization now that `idx_node_unit` lets their recursive steps reach a
   unit's nodes by index — 23.1 s before, when every step read every edge. On PostgreSQL each edge
   then looked both closures up again, 10 s of a 13 s rebuild at 2,300 of 10,000 simulated
   repositories; joined, they are read once (30.3 s to 3.5 s on a copy of that store). Measure the
   rebuild's `facts` step at 10,000 before deciding the incremental derivation can run them each
   cycle. Until it does, a new edge's two facts stay NULL, unknown rather than clean, until the next
   rebuild, which now follows every drain after a change.
6. **`/api/jobs?top=0` takes 29 s** on a copy of the crawled organization, the same before and
   after the one-version views read live declarations, so it is not theirs. Measure where it goes
   before changing anything.
7. **Each run stores its rules' documentation again.** `abom_query_run_rule.documentation_json` is
   written for every rule of every evaluation: at 4,500 analyses of 10,000 simulated repositories,
   18,649 rows held 26 distinct documents, 95 MB for 145 kB, and every re-analysis adds its own. Keep
   each document once, by digest, and have a run's rule name the digest; a reader that shows a run's
   documentation must still show the one that run reported, so a rule whose documentation changed
   keeps both.
8. **The SARIF the database keeps ages out.** Each result's full JSON is kept beside the finding it
   became (`abom_finding_sighting.evidence_json`), for every run, forever; the object store keeps
   every SARIF document whole (`abom_kept_object`), so the database's copy is for searching recent
   results quickly. Decided: per repository, keep the evidence of the newest scan of every protected
   branch and of up to 10 feature branches, the most recently scanned, whatever their age; drop any
   other scan's evidence 1 day after a newer scan of its branch superseded it. Both numbers are
   settings. The finding rows themselves stay: they are the graph's facts, not the document.
9. **Migrations for databases nobody keeps.** `migrateFrontierRefKey`, `migrateObservationFactKey`,
   `migrateAuthoringOwners`, `migrateQueryTestKey`, `migrateEvidenceKey`, `migrateHeldNames`,
   `droppedColumns` and the rebuilds they extend (`frontierColumns`, `sessionCopyColumns`) convert
   databases written before their schema, about 600 lines and 1,000 lines of tests. An unpublished
   project has no legacy: check each backfill is a migration and not a derivation, then delete it
   with its tests.
10. **One timestamp encoding.** Times are written trimmed RFC 3339 with nanoseconds, plain RFC 3339
    and fixed width. Trimmed strings do not sort as instants, so the claim order pads them
    (`frontierTimestampOrder`) and `ReclaimStale` and the event log compare through `julianday()`,
    which no index serves. Write one fixed-width form everywhere and compare columns directly; a
    kept store is rebuilt, not migrated.

## The constraints that must not be broken

**Aggregation must not turn an unmeasured node into a measured zero.** Every rollup, cluster and
precomputed scope has to carry `reachKnown` through it. A node ingested since the last reach
rebuild has no `abom_blast_radius` row, and neither does a node nothing references; in a view
where size means reach, drawing the first at the smallest size asserts "nothing depends on this"
about something nobody has looked at. A summarization layer is exactly where that is lost.

**Scoping must stay honest about what it excluded.** The view reports "Showing 213 nodes out of
401 total (188 nodes hidden by filters)". Server-side scoping makes that harder and more
important: a bounded query that silently drops the rest turns a performance fix into a coverage
lie.

## Verification

- A frame-rate probe carries a `movedProof`, and one that does not is not a measurement. Clearing
  the rest state without calling `graph.resumeAnimation()` times `requestAnimationFrame` against a
  paused renderer and reads a flat 60 FPS everywhere.
- A query rewrite is checked row by row against the old form, and its guard asserts the **query
  plan** rather than the clock.
- An endpoint timing is taken against a binary that was rebuilt, and cross-checked against a Go
  benchmark of the store call underneath it: a handler cannot be five times dearer than the only
  thing it does.
