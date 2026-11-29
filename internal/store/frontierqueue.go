// The relational frontier persists the queue of upstream dependencies awaiting analysis.
//
// Discovery is recursive: analyzing a dependency reveals further dependencies, so consumers of
// this queue are also its producers and expansion may span weeks across process restarts.
// That rules out a fixed batch and requires durable state.
//
// Ordering is greedy graph exploration under budget. Items are ranked by commonality per unit
// of cost, because the value of resolving a dependency comes from how many workflows and
// repositories depend on it. Depth deliberately does not influence priority: depth is
// path-dependent (the same action may be one hop away via one branch and four via another),
// whereas commonality is a property of the dependency itself. Depth only bounds exploration.
package store

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// Queue states.
const (
	StatusUnavailable = "unavailable"
	// StatusNothing is a starting point read in full with no workflow and no action manifest:
	// settled at the commit it was read at, and never an analysis, because none ran.
	StatusNothing = "nothing"
)

// DefaultMaxDepth bounds how far from the seed repositories exploration may run.
const DefaultMaxDepth = 5

// How a dependency comes to be part of the supply chain.
//
// Runtime means something under review executes it: a composite action's own steps run inside
// whoever calls the action, and a reusable workflow's steps run for whoever invokes it. Build
// means it only ever runs in an upstream project's own CI. Both are followed — compromising a
// release pipeline is how consumers receive a malicious version — but they are different claims,
// and reporting build-time work as though this organization ran it would overstate the exposure.
const (
	SupplyChainRuntime = "runtime"
	SupplyChainBuild   = "build_time"
)

// Item is one upstream dependency awaiting analysis.
type Item struct {
	NodeKey string
	// ClaimID names the durable attempt, not the dependency or its current reference.
	ClaimID string
	// Ref is the reference to analyze. Empty means the default branch. A dependency used at
	// several references is several items: each is a different tree and its own results.
	Ref     string
	Owner   string
	Repo    string
	Subpath string
	// Depth is the shortest observed distance from the seed set, used only as a bound.
	Depth int
	// CostEstimate scales the score; zero means one unit.
	CostEstimate   float64
	DiscoveredFrom string
	// SupplyChain is empty for work seeded from a repository under review, which is runtime by
	// definition; Enqueue fills it in.
	SupplyChain string
}

// DefaultContainerWeight favors dependencies whose analysis can actually extend the graph.
//
// A reusable workflow or composite action always contains steps that its callers inherit, so
// analyzing one adds edges. Most plain actions turn out to be JavaScript, whose dependencies
// are npm packages an actions database cannot see, so analyzing them adds nothing. Of the first
// thirteen upstream repositories analyzed, only four contributed any composite steps.
//
// The weight multiplies commonality rather than replacing it, so what the organization most
// depends on still comes first.
const DefaultContainerWeight = 3.0

// Queue is the durable frontier; callers obtain its contract through Backend.Frontier.
type Queue struct {
	Store *Store
	FrontierOptions
}

// FrontierOptions controls discovery without exposing a database connection.
type FrontierOptions struct {
	MaxDepth int
	// StuckAfter is the failed-attempt ceiling for completeness; zero means DefaultStuckAfter.
	StuckAfter int
	// Now is overridable in tests.
	Now func() time.Time
	// Closure names the repositories the owned closure holds. The queue claims, probes and
	// measures completeness inside it only; nil leaves it unbounded.
	Closure func() ([]string, error)
	// ClosureVersion changes whenever Closure would answer differently, so a claim reads it only then;
	// nil reads it for every claim.
	ClosureVersion func() uint64
}

func (q *Queue) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now().UTC()
}

func (q *Queue) maxDepth() int {
	if q.MaxDepth <= 0 {
		return DefaultMaxDepth
	}
	return q.MaxDepth
}

// Enqueue adds newly discovered dependencies, returning how many were new.
//
// Re-discovery is the normal case in a recursive crawl, so an existing entry is never reset:
// only its depth is lowered if a shorter path has been found.
func (q *Queue) Enqueue(items []Item) (int, error) {
	rows := q.enqueueRows(items)
	if len(rows) == 0 {
		return 0, nil
	}

	tx, err := q.Store.DB().Begin()
	if err != nil {
		return 0, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	added, began := 0, 0
	for batch := range slices.Chunk(rows, listLimit) {
		known, err := queuedAlready(tx, batch)
		if err != nil {
			return 0, err
		}
		if err := writeQueued(tx, batch); err != nil {
			return 0, err
		}
		for _, r := range batch {
			if !known[r.key] {
				added++
				if r.status == StatusPending {
					began++
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	telemetry.Began(ViaNew, began)
	return added, nil
}

// enqueued is one row Enqueue writes.
type enqueued struct {
	key                  Key
	owner, repo, subpath string
	depth                int
	status               string
	cost                 float64
	from, at             string
	reason, completed    string
	chain, since, via    string
}

func (r enqueued) values() []any {
	return []any{r.key.NodeKey, r.key.Ref, nullable(r.owner), nullable(r.repo), nullable(r.subpath), r.depth,
		r.status, r.cost, nullable(r.from), r.at, nullable(r.reason), nullable(r.completed), r.chain,
		nullable(r.since), nullable(r.via)}
}

// enqueueRows are the rows items ask for, one a dependency in the order first named, with every later
// naming merged in as writeQueued merges one into a row already queued. PostgreSQL refuses a
// statement that names one row twice.
func (q *Queue) enqueueRows(items []Item) []enqueued {
	rows := []enqueued{}
	index := map[Key]int{}
	for _, it := range items {
		if it.NodeKey == "" || it.Depth > q.maxDepth() {
			continue
		}
		chain := cmp.Or(it.SupplyChain, SupplyChainRuntime)
		if i, ok := index[it.Key()]; ok {
			r := &rows[i]
			r.depth = min(r.depth, it.Depth)
			r.from = cmp.Or(r.from, it.DiscoveredFrom)
			if r.chain != SupplyChainRuntime {
				r.chain = chain
			}
			continue
		}
		cost := it.CostEstimate
		if cost <= 0 {
			cost = 1
		}
		at := q.now().Format(time.RFC3339Nano)
		r := enqueued{key: it.Key(), owner: it.Owner, repo: it.Repo, subpath: it.Subpath, depth: it.Depth,
			status: StatusPending, cost: cost, from: it.DiscoveredFrom, at: at, chain: chain,
			since: at, via: ViaNew}
		if !NamesARepository(it.Owner, it.Repo) {
			// Terminal on arrival, so it is dated on arrival: every other settled row carries the
			// time it stopped moving, and a view that shows one cannot leave these blank.
			r.status = StatusUnavailable
			r.reason = "the reference names no repository, so nothing can be fetched for it"
			r.completed, r.since, r.via = at, "", ""
		}
		index[it.Key()] = len(rows)
		rows = append(rows, r)
	}
	return rows
}

// queuedAlready names which of batch's rows the queue holds already.
func queuedAlready(tx *transaction, batch []enqueued) (map[Key]bool, error) {
	keys, seen := []string{}, map[string]bool{}
	for _, r := range batch {
		if !seen[r.key.NodeKey] {
			seen[r.key.NodeKey] = true
			keys = append(keys, r.key.NodeKey)
		}
	}
	list, args := inValues(keys)
	rows, err := tx.Query(`SELECT node_key, ref FROM abom_frontier WHERE node_key IN `+list, args...)
	if err != nil {
		return nil, fmt.Errorf("reading which dependencies are queued already: %w", err)
	}
	defer rows.Close()
	known := map[Key]bool{}
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k.NodeKey, &k.Ref); err != nil {
			return nil, err
		}
		known[k] = true
	}
	return known, rows.Err()
}

// writeQueued writes batch, which fits one statement.
func writeQueued(tx *transaction, batch []enqueued) error {
	rows := make([][]any, 0, len(batch))
	for _, r := range batch {
		rows = append(rows, r.values())
	}
	if err := insertRows(tx, `
		INSERT INTO abom_frontier
			(node_key, ref, owner, repo, subpath, depth, status, cost_estimate,
			 discovered_from, enqueued_at, reason, completed_at, supply_chain, pending_since, pending_via)`, rows, `
		ON CONFLICT(node_key, ref) DO UPDATE SET
			depth = MIN(abom_frontier.depth, excluded.depth),
			-- Provenance is only ever filled in, never replaced: the first repository to name a
			-- dependency is why it is here, and a row seeded before this was recorded would
			-- otherwise keep an empty answer forever.
			discovered_from = COALESCE(abom_frontier.discovered_from, excluded.discovered_from),
			-- Runtime is the stronger claim and wins, so the order repositories happen to be
			-- analyzed in cannot decide how a dependency is reported.
			supply_chain = CASE
				WHEN abom_frontier.supply_chain = '`+SupplyChainRuntime+`' OR excluded.supply_chain = '`+SupplyChainRuntime+`'
				THEN '`+SupplyChainRuntime+`'
				ELSE excluded.supply_chain
			END`); err != nil {
		return fmt.Errorf("enqueueing %d dependencies from %q: %w", len(batch), batch[0].key.NodeKey, err)
	}
	return nil
}

// Rescore recomputes priorities from current commonality.
//
// A dependency's commonality is only partly known when first discovered, so scores must be
// refreshed as the graph fills in; that self-correction is what makes greedy exploration
// adaptive rather than committed to its first guess.
func (q *Queue) Rescore() error {
	_, err := q.Store.DB().Exec(`
		UPDATE abom_frontier
		SET score = COALESCE((
			SELECT (b.dependent_workflows + b.dependent_repos)
			       * CASE n.node_kind
			             WHEN 'reusable_workflow' THEN ?
			             WHEN 'composite_action'  THEN ?
			             ELSE 1.0
			         END
			       / abom_frontier.cost_estimate
			FROM abom_node_live n
			JOIN abom_blast_radius b ON b.node_row_id = n.row_id
			WHERE n.node_key = abom_frontier.node_key
		), 0)`, DefaultContainerWeight, DefaultContainerWeight)
	if err != nil {
		return fmt.Errorf("rescoring frontier: %w", err)
	}
	return nil
}

// Claim takes up to limit of the highest-value pending items inside the closure and marks them
// running, in the order store.frontierClaimOrder states.
//
// Depth outranks score, which is the objective: finish the depth already being worked before
// spending anything deeper. Ordering by score first meant the crawl did whatever looked cheapest
// and could start depth 3 while depth 1 was still incomplete — "complete at depth 1" is a claim
// the queue can prove, and "worked on the cheapest thing available" never was. A reference that
// moved since it was analyzed waits behind all of it: re-analyzing what moved matters less than
// analyzing what was never seen.
//
// `expedited_at` still outranks all of it: an operator asking for one repository is stating an
// objective the crawl cannot infer.
func (q *Queue) Claim(limit int) ([]Item, error) {
	if limit <= 0 {
		return nil, nil
	}
	claimed, err := q.claim(limit, false)
	if errors.Is(err, errClosureReplaced) {
		claimed, err = q.claim(limit, true)
	}
	return claimed, err
}

func (q *Queue) claim(limit int, reread bool) ([]Item, error) {
	now := q.now().Format(time.RFC3339Nano)
	inside := "true"
	var closure *closureWrite
	if q.Closure != nil {
		var err error
		if closure, err = q.mirrorClosure(reread); err != nil {
			return nil, err
		}
		inside = insideMirroredClosure
	}
	committed := false
	defer func() {
		if closure != nil {
			closure.done(committed)
		}
	}()
	tx, err := q.Store.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if closure != nil {
		if err := closure.write(tx); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query(claimQuery(inside, q.Store.db.postgres), now, limit)
	if err != nil {
		return nil, fmt.Errorf("claiming frontier items: %w", err)
	}

	var claimed []Item
	for rows.Next() {
		var it Item
		var owner, repo, subpath, from sql.NullString
		if err := rows.Scan(&it.NodeKey, &it.Ref, &owner, &repo, &subpath, &it.Depth,
			&it.CostEstimate, &from); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning frontier item: %w", err)
		}
		it.Owner, it.Repo, it.Subpath, it.DiscoveredFrom =
			owner.String, repo.String, subpath.String, from.String
		it.ClaimID = rand.Text()
		claimed = append(claimed, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Each claim has its own id, so the rows are joined to theirs rather than set alike.
	for batch := range slices.Chunk(claimed, listLimit) {
		rows := make([][]any, len(batch))
		for i, it := range batch {
			rows[i] = []any{it.NodeKey, it.Ref, it.ClaimID}
		}
		values, args := valuesOf([]string{"TEXT", "TEXT", "TEXT"}, rows)
		if _, err := tx.Exec(`UPDATE abom_frontier
			SET status = ?, claimed_at = ?, claim_id = c.column3, awaiting_code_scanning = NULL
			FROM (`+values+`) AS c
			WHERE abom_frontier.node_key = c.column1 AND abom_frontier.ref = c.column2`,
			append([]any{StatusRunning, now}, args...)...); err != nil {
			return nil, fmt.Errorf("marking %d claims running: %w", len(batch), err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return claimed, nil
}

// claimQuery reads the pending rows inside the bound in the order they are claimed, which
// idx_frontier_claim_order serves without sorting.
func claimQuery(inside string, postgres bool) string {
	query := `
		SELECT node_key, ref, owner, repo, subpath, depth, cost_estimate, discovered_from
		FROM abom_frontier
		WHERE status = '` + StatusPending + `'
		  AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
		  AND ` + inside + `
		ORDER BY ` + frontierClaimOrder + `
		LIMIT ?`
	if postgres {
		query += ` FOR UPDATE SKIP LOCKED`
	}
	return query
}

// ReclaimStale returns claims older than lease to the queue, except the held ones, named by claim:
// a claim still held is in flight however old it is.
//
// Nothing else ever moves a running item: Claim only looks at pending, so an interrupted run
// strands its whole batch permanently. A claim with no recorded time predates the lease and is
// therefore from an earlier process by construction.
//
// No attempt is counted. An interrupted attempt taught us nothing about the dependency, and
// charging it would let a few restarts exhaust the retry budget of work never actually tried.
func (q *Queue) ReclaimStale(lease time.Duration, held ...string) (int, error) {
	cutoff := q.now().Add(-lease).Format(time.RFC3339Nano)
	keep, args := "", []any{StatusPending, StatusRunning, cutoff}
	if len(held) > 0 {
		list, claims := inValues(held)
		keep = ` AND (claim_id IS NULL OR claim_id NOT IN ` + list + `)`
		args = append(args, claims...)
	}
	res, err := q.Store.DB().Exec(`
		UPDATE abom_frontier
		SET status = ?, claimed_at = NULL, next_attempt_at = NULL
		WHERE status = ? AND (claimed_at IS NULL OR julianday(claimed_at) <= julianday(?))`+keep,
		args...)
	if err != nil {
		return 0, fmt.Errorf("reclaiming stale claims: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ReclaimOrphaned returns every claim to the queue, however recently it was made.
//
// Safe only at process start, and correct there: the store admits a single writer, so a claim
// that outlived the process holding it belongs to nobody. Honoring the lease instead leaves a
// stopped queue reporting dependencies as being analyzed for as long as an hour.
func (q *Queue) ReclaimOrphaned() (int, error) {
	return q.ReclaimStale(0)
}

// NextAttemptAt reports when the queue next holds claimable work, and false when nothing is
// pending at all. A time in the past means work is claimable now.
//
// Claim excludes items still in backoff, so a caller that treats an empty claim as an empty
// queue abandons that work while reporting the run finished.
func (q *Queue) NextAttemptAt() (time.Time, bool, error) {
	var at sql.NullString
	// MIN over an empty set still yields one row, holding NULL, so a drained queue is not
	// ErrNoRows and must be told apart by the null.
	inside, bound, err := q.bound()
	if err != nil {
		return time.Time{}, false, err
	}
	if err := q.Store.DB().QueryRow(`
		SELECT MIN(COALESCE(next_attempt_at, enqueued_at))
		FROM abom_frontier WHERE status = ? AND `+inside, append([]any{StatusPending}, bound...)...).
		Scan(&at); err != nil {
		return time.Time{}, false, fmt.Errorf("reading next attempt time: %w", err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, at.String)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parsing next attempt time %q: %w", at.String, err)
	}
	return parsed, true, nil
}

// HeadRef is the default thing to analyze: what the action does now.
const HeadRef = "HEAD"

// Resolution records which ref was analyzed and the commit it pointed at.
type Resolution struct {
	// Ref is what was requested, usually HeadRef.
	Ref string
	// SHA is what Ref resolved to at analysis time.
	SHA string
}

// Mutable reports whether the ref can move under us. A ref that is identical to the commit it
// resolved to is immutable by construction, which avoids having to classify ref syntax.
func (r Resolution) Mutable() bool {
	return r.SHA != "" && r.Ref != r.SHA
}

// Recheck is a completed item whose ref should be probed for drift.
type Recheck struct {
	NodeKey string
	Owner   string
	Repo    string
	Subpath string
	// Requested is the reference the row is for, which is what addresses it. Ref and SHA below
	// describe the analysis currently in the graph, which is a different thing: a row requesting
	// `v4` records whatever commit `v4` pointed at when it was analyzed.
	Requested string
	Ref       string
	SHA       string
	Score     float64
	// Reason is why an unavailable row was settled; empty for an analyzed one.
	Reason string
}

// Key identifies one unit of work: a dependency at a reference.
//
// A type rather than two strings because every statement that addresses a row has to carry both.
// While the queue was keyed by name alone, one `WHERE node_key = ?` was correct; with several
// references per dependency the same statement silently updates all of them.
type Key struct {
	NodeKey string
	// Ref is empty for the default branch, which is what everything analyzed before references
	// were tracked was analyzed at.
	Ref string
}

// Key is how an item addresses its own row.
func (i Item) Key() Key { return Key{NodeKey: i.NodeKey, Ref: i.Ref} }

// Key is how a recheck addresses the row it came from.
func (r Recheck) Key() Key { return Key{NodeKey: r.NodeKey, Ref: r.Requested} }

// Complete marks an item analyzed and records what was analyzed.
//
// `checked_at` is deliberately not touched: it records a *probe*, and writing it here made
// `checked_at > analyzed_at` structurally impossible, so the one signal that says whether
// freshness is working read as if it always were. It was 0 across all 2,800 analyzed rows.
func (q *Queue) Complete(k Key, res Resolution) error {
	if res.Ref == "" {
		res.Ref = HeadRef
	}
	at := q.now()
	now := at.Format(time.RFC3339Nano)
	if err := q.settle(k, OutcomeAnalyzed, at, `
		UPDATE abom_frontier
		SET status = ?, completed_at = ?, next_attempt_at = NULL, reason = NULL,
		    claimed_at = NULL, expedited_at = NULL, requeued_for = NULL, dependencies_moved = NULL,
		    awaiting_code_scanning = NULL, analyzed_ref = ?, resolved_sha = ?, analyzed_at = ?,
		    analysis_count = analysis_count + 1
		WHERE node_key = ? AND ref = ?`,
		StatusDone, now, res.Ref, nullable(res.SHA), now, k.NodeKey, k.Ref); err != nil {
		return fmt.Errorf("completing %q: %w", k.NodeKey, err)
	}
	return nil
}

// settle runs update, which moves the row at k to a settled status, and reports the spell it ended
// when the row was waiting in one. The spell is read in the same transaction, so a change that
// begins a new spell meanwhile cannot be reported as this one ending.
func (q *Queue) settle(k Key, outcome string, at time.Time, update string, args ...any) error {
	tx, err := q.Store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var spell spellRow
	err = spell.scan(tx.QueryRow(spellRead+` WHERE node_key = ? AND ref = ?`, k.NodeKey, k.Ref))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading the spell it ends: %w", err)
	}
	if _, err := tx.Exec(update, args...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if waiting(spell.status) {
		telemetry.Settled(spell.ended(outcome, at))
	}
	return nil
}

// DueForRecheck returns analyzed dependencies whose ref may have moved since, most valuable
// first, so a cheap ref probe is spent on what most of the corpus depends on.
//
// Immutable refs are excluded by `analyzed_ref <> resolved_sha`, which compares a ref *name*
// against a *commit*: true for every tag and branch, false only when the ref is itself a SHA.
// A requested ref that is a full commit id is excluded outright as well, because the two can
// disagree without anything having moved: an annotated tag's own object id checks out as the
// commit under it, and a probe of that id finds no ref and would report the dependency gone.
//
// Both clocks are consulted. `checked_at` alone would re-probe everything analyzed minutes ago,
// which teaches nothing because the analysis already resolved the commit; `analyzed_at` alone was
// the old behavior, which made a probe indistinguishable from an analysis and left the freshness
// signal permanently reading as satisfied.
func (q *Queue) DueForRecheck(ttl time.Duration, limit int) ([]Recheck, error) {
	if limit <= 0 {
		return nil, nil
	}
	cutoff := q.now().Add(-ttl).Format(time.RFC3339Nano)
	inside, bound, err := q.bound()
	if err != nil {
		return nil, err
	}

	rows, err := q.Store.DB().Query(`
		SELECT node_key, owner, repo, subpath,
		       COALESCE(analyzed_ref, ''), COALESCE(resolved_sha, ''), score, ref
		FROM abom_frontier
		WHERE status IN (?, ?)
		  AND resolved_sha IS NOT NULL AND resolved_sha <> ''
		  AND (analyzed_ref IS NULL OR analyzed_ref <> resolved_sha)
		  AND NOT (length(ref) = 40 AND ref NOT GLOB '*[^0-9a-fA-F]*')
		  AND (checked_at IS NULL OR checked_at <= ?)
		  AND COALESCE(analyzed_at, completed_at, '') <= ?
		  AND `+inside+`
		ORDER BY checked_at IS NOT NULL, score DESC, checked_at ASC
		LIMIT ?`, append(append([]any{StatusDone, StatusNothing, cutoff, cutoff}, bound...), limit)...)
	if err != nil {
		return nil, fmt.Errorf("finding recheck candidates: %w", err)
	}
	defer rows.Close()

	var due []Recheck
	for rows.Next() {
		var r Recheck
		var owner, repo, subpath sql.NullString
		if err := rows.Scan(&r.NodeKey, &owner, &repo, &subpath, &r.Ref, &r.SHA, &r.Score,
			&r.Requested); err != nil {
			return nil, fmt.Errorf("scanning recheck candidate: %w", err)
		}
		r.Owner, r.Repo, r.Subpath = owner.String, repo.String, subpath.String
		due = append(due, r)
	}
	return due, rows.Err()
}

// DueForReprobe returns unavailable rows whose reason probeable says a probe of the reference could
// change, settled and last probed more than every ago, or owned by one of owners, longest unprobed
// first. A requested commit is never due: no ref listing names one, so a probe would always fail.
//
// The reason is judged by the caller because only the code that wrote it knows its format; the
// unavailable rows are few, so they are read whole and the limit applies after that judgement.
func (q *Queue) DueForReprobe(every time.Duration, owners []string, limit int, probeable func(string) bool) ([]Recheck, error) {
	if limit <= 0 {
		return nil, nil
	}
	cutoff := q.now().Add(-every).Format(time.RFC3339Nano)
	inside, bound, err := q.bound()
	if err != nil {
		return nil, err
	}
	due := `((checked_at IS NULL OR checked_at <= ?) AND COALESCE(completed_at, '') <= ?)`
	args := []any{StatusUnavailable, cutoff, cutoff}
	if len(owners) > 0 {
		list, lowered := inList(owners)
		due = `(` + due + ` OR lower(owner) IN ` + list + `)`
		args = append(args, lowered...)
	}
	rows, err := queryAll(q.Store, "finding unavailable rows to probe", func(r *sql.Rows) (Recheck, error) {
		var it Recheck
		return it, r.Scan(&it.NodeKey, &it.Owner, &it.Repo, &it.Subpath, &it.Score, &it.Requested, &it.Reason)
	}, `SELECT node_key, COALESCE(owner, ''), COALESCE(repo, ''), COALESCE(subpath, ''), score, ref,
	           COALESCE(reason, '')
	      FROM abom_frontier
	     WHERE status = ?
	       AND NOT (length(ref) = 40 AND ref NOT GLOB '*[^0-9a-fA-F]*')
	       AND `+due+`
	       AND `+inside+`
	     ORDER BY checked_at IS NOT NULL, checked_at ASC, completed_at ASC, node_key, ref`,
		append(args, bound...)...)
	if err != nil {
		return nil, err
	}
	var out []Recheck
	for _, it := range rows {
		if len(out) == limit {
			break
		}
		if NamesARepository(it.Owner, it.Repo) && probeable(it.Reason) {
			out = append(out, it)
		}
	}
	return out, nil
}

// Touch records that a ref was probed and had not moved.
func (q *Queue) Touch(k Key) error {
	_, err := q.Store.DB().Exec(
		`UPDATE abom_frontier SET checked_at = ? WHERE node_key = ? AND ref = ?`,
		q.now().Format(time.RFC3339Nano), k.NodeKey, k.Ref)
	if err != nil {
		return fmt.Errorf("touching %q: %w", k.NodeKey, err)
	}
	return nil
}

// MarkStale requeues a dependency whose ref has moved.
//
// resolved_sha is deliberately left alone: it names the commit the stored graph came from, and
// stays accurate until re-analysis actually replaces that data. Only a row read at a commit is a
// refresh; one never read is still the first stage's work.
func (q *Queue) MarkStale(k Key, newSHA string, cause Cause) error {
	now := q.now()
	tx, err := q.Store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err := tx.QueryRow(`SELECT status FROM abom_frontier WHERE node_key = ? AND ref = ?`,
		k.NodeKey, k.Ref).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("marking %q stale: %w", k.NodeKey, err)
	}
	if _, err := tx.Exec(`
		UPDATE abom_frontier
		SET `+beginSpell+`, status = ?, reason = ?, checked_at = ?,
		    requeued_for = CASE WHEN COALESCE(resolved_sha, '') <> '' THEN 'moved' END,
		    completed_at = NULL, next_attempt_at = NULL, attempts = 0
		WHERE node_key = ? AND ref = ?`,
		append(cause.args(now), StatusPending, fmt.Sprintf("ref moved to %s", newSHA),
			now.Format(time.RFC3339Nano), k.NodeKey, k.Ref)...); err != nil {
		return fmt.Errorf("marking %q stale: %w", k.NodeKey, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("marking %q stale: %w", k.NodeKey, err)
	}
	if status != "" && !waiting(status) {
		telemetry.Began(cause.Via, 1)
	}
	return nil
}

// ReviewDependencies records what dependency review said of a moved row's direct Actions
// dependencies, which orders it among pushes. A row that settled meanwhile takes nothing: the
// reading was about the spell that ended.
func (q *Queue) ReviewDependencies(k Key, moved bool) error {
	if _, err := q.Store.DB().Exec(`
		UPDATE abom_frontier SET dependencies_moved = ?
		WHERE node_key = ? AND ref = ? AND status = ?`, moved, k.NodeKey, k.Ref, StatusPending); err != nil {
		return fmt.Errorf("recording the dependency review of %q: %w", k.NodeKey, err)
	}
	return nil
}

// Release returns a claimed item to the queue without counting an attempt.
func (q *Queue) Release(k Key) error {
	return q.setStatus(k, StatusPending, "", "")
}

// Fail records a transient failure and schedules a retry.
func (q *Queue) Fail(k Key, reason string) error {
	failed := q.now()
	// The retry is dated by the attempt the same statement counts, one backoff step a case until the cap.
	next, args := `CASE attempts + 1`, []any{StatusPending, nullable(reason)}
	attempts := 1
	for ; backoff(attempts) < backoffCap; attempts++ {
		next += ` WHEN ? THEN ?`
		args = append(args, attempts, failed.Add(backoff(attempts)).Format(time.RFC3339Nano))
	}
	next += ` ELSE ? END`
	args = append(args, failed.Add(backoffCap).Format(time.RFC3339Nano), failed.UTC().Format(time.RFC3339Nano),
		k.NodeKey, k.Ref)
	res, err := q.Store.db.Exec(`
		UPDATE abom_frontier
		SET status = ?, attempts = attempts + 1, reason = ?, next_attempt_at = `+next+`, failed_at = ?,
		    claimed_at = NULL, awaiting_code_scanning = NULL
		WHERE node_key = ? AND ref = ?`, args...)
	if err == nil && affectedRows(res) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return fmt.Errorf("failing %q: %w", k.NodeKey, err)
	}
	return nil
}

// Unavailable records a permanent answer, such as a repository with no workflows and no action
// manifest. It is terminal so the crawler does not re-check it every run.
func (q *Queue) Unavailable(k Key, reason string) error {
	at := q.now()
	query, args := setStatus(k, StatusUnavailable, reason, at.Format(time.RFC3339Nano))
	if err := q.settle(k, OutcomeUnavailable, at, query, args...); err != nil {
		return fmt.Errorf("setting %q to %s: %w", k.NodeKey, StatusUnavailable, err)
	}
	return nil
}

// Nothing settles a starting point read in full that declares nothing, at the commit it was read
// at, which a moved branch is compared against. It writes no analysis and no probe: neither ran.
func (q *Queue) Nothing(k Key, ref, sha, reason string) error {
	if ref == "" {
		ref = HeadRef
	}
	at := q.now()
	if err := q.settle(k, OutcomeNothing, at, `
		UPDATE abom_frontier
		SET status = ?, reason = ?, completed_at = ?, next_attempt_at = NULL, claimed_at = NULL,
		    expedited_at = NULL, requeued_for = NULL, dependencies_moved = NULL,
		    awaiting_code_scanning = NULL, analyzed_ref = ?, resolved_sha = ?
		WHERE node_key = ? AND ref = ?`,
		StatusNothing, nullable(reason), at.Format(time.RFC3339Nano), ref, nullable(sha),
		k.NodeKey, k.Ref); err != nil {
		return fmt.Errorf("settling %q with nothing to analyze: %w", k.NodeKey, err)
	}
	return nil
}

func (q *Queue) setStatus(k Key, status, reason, completedAt string) error {
	query, args := setStatus(k, status, reason, completedAt)
	if _, err := q.Store.DB().Exec(query, args...); err != nil {
		return fmt.Errorf("setting %q to %s: %w", k.NodeKey, status, err)
	}
	return nil
}

// setStatus is the statement moving the row at k to status, keeping a requeue's stage only while
// the row stays pending.
func setStatus(k Key, status, reason, completedAt string) (string, []any) {
	var completed any
	if completedAt != "" {
		completed = completedAt
	}
	return `
		UPDATE abom_frontier
		SET status = ?, reason = COALESCE(?, reason), completed_at = ?, next_attempt_at = NULL,
		    claimed_at = NULL, awaiting_code_scanning = NULL,
		    requeued_for = CASE WHEN ? = 'pending' THEN requeued_for END,
		    dependencies_moved = CASE WHEN ? = 'pending' THEN dependencies_moved END
		WHERE node_key = ? AND ref = ?`,
		[]any{status, nullable(reason), completed, status, status, k.NodeKey, k.Ref}
}

// Stats counts items by status.
func (q *Queue) Stats() (map[string]int, error) {
	rows, err := q.Store.DB().Query(
		`SELECT status, COUNT(*) FROM abom_frontier GROUP BY status`)
	if err != nil {
		return nil, fmt.Errorf("counting frontier: %w", err)
	}
	defer rows.Close()

	counts := map[string]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// backoffCap bounds backoff, so a long run never parks work indefinitely.
const backoffCap = 24 * time.Hour

// backoff grows exponentially until backoffCap.
func backoff(attempts int) time.Duration {
	d := time.Duration(math.Pow(2, float64(attempts))) * time.Minute
	if d > backoffCap || d <= 0 {
		return backoffCap
	}
	return d
}
