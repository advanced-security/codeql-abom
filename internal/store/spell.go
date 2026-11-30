package store

import (
	"database/sql"
	"time"

	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// What begins a spell of pending work: a change ABOM observed, or work asked for again. A fixed set,
// because each is a label a scraper keeps a series for.
const (
	// ViaNew is a row queued for the first time.
	ViaNew = "new"
	// ViaEvent is a webhook delivery naming a reference that moved.
	ViaEvent = "event"
	// ViaPoll is polling an external reference and finding it moved.
	ViaPoll = "poll"
	// ViaSweep is the periodic probe of what was analyzed, finding it moved.
	ViaSweep = "sweep"
	// ViaResync is somebody asking for the work again.
	ViaResync = "resync"
	// ViaReobserve is a commit whose declarations are not known being analyzed again.
	ViaReobserve = "reobserve"
	// ViaReanalyze is work done under queries, a CodeQL or a lock reader that has since changed.
	ViaReanalyze = "reanalyze"
	// ViaReconsider is an unavailable answer that is no longer terminal.
	ViaReconsider = "reconsider"
)

// Cause is what began a spell, and when ABOM learned of it.
type Cause struct {
	Via string
	// At is when the change was observed, such as when a delivery naming it was received. Zero is
	// the moment the row is put back.
	At time.Time
}

// What a spell ends in, named for what a reader of the lag asks about rather than the status column.
const (
	OutcomeAnalyzed    = "analyzed"
	OutcomeNothing     = "nothing"
	OutcomeUnavailable = "unavailable"
)

// beginSpell dates a spell of pending work on a row that was not already waiting, from the two
// arguments it takes first: when, and what began it. A row already pending or running keeps its
// spell, start unknown included, because the claim that ends it reads the reference when it runs and
// so answers the later change as well. Every SET expression reads the row as it was, so the status
// this tests is the one before the statement.
const beginSpell = `pending_since = CASE WHEN status IN ('pending', 'running') THEN pending_since ELSE ? END,
	pending_via = CASE WHEN status IN ('pending', 'running') THEN pending_via ELSE ? END`

// putBack puts the queue rows where selects back as pending work with a fresh retry budget, without
// clearing what is already known, and counts the spells cause began. set adds to what it writes; args
// bind set, then where.
func putBack(db execer, cause Cause, set, where string, args ...any) (int, error) {
	res, err := db.Exec(`UPDATE abom_frontier SET `+beginSpell+`, status = 'pending', attempts = 0,
		next_attempt_at = NULL, claimed_at = NULL`+set+`
		WHERE `+where, append(cause.args(time.Now()), args...)...)
	if err != nil {
		return 0, err
	}
	n := affectedRows(res)
	afterCommit(db, func() { telemetry.Began(cause.Via, n) })
	return n, nil
}

// forgetSettled is what putBack adds for an unavailable row: why, and when, it was settled.
const forgetSettled = `, completed_at = NULL, reason = NULL`

// queueStateSQL is the state a reader tells a queue row apart by, from its status, the stuck being
// pending rows that failed at least as many attempts as its one argument.
const queueStateSQL = `CASE WHEN status = 'pending' AND awaiting_code_scanning IS NOT NULL THEN 'waiting'
	WHEN status = 'pending' AND attempts >= ? THEN 'stuck'
	WHEN status = 'pending' AND attempts > 0 THEN 'retrying'
	WHEN status = 'pending' THEN 'queued'
	ELSE status END`

// args are beginSpell's arguments for a row put back at now.
func (c Cause) args(now time.Time) []any {
	at := c.At
	if at.IsZero() {
		at = now
	}
	return []any{at.UTC().Format(time.RFC3339Nano), c.Via}
}

// waiting reports whether a status is a spell's: the row is pending or claimed.
func waiting(status string) bool { return status == StatusPending || status == StatusRunning }

// spellRead is how a row's spell is read in the statement before one ends it, into a spellRow.
var spellRead = `SELECT status, pending_since, pending_via, ` + tierOfRow + `, claimed_at, attempts,
	COALESCE(owner, ''), COALESCE(repo, ''), node_key, ref FROM abom_frontier`

// spellRow is a row's spell as spellRead reads it.
type spellRow struct {
	status, tier, owner, repo, key, ref string
	since, via, claimed                 sql.NullString
	attempts                            int
}

func (r *spellRow) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&r.status, &r.since, &r.via, &r.tier, &r.claimed, &r.attempts, &r.owner, &r.repo, &r.key, &r.ref)
}

// ended is the spell as it ends at the outcome given.
func (r spellRow) ended(outcome string, at time.Time) telemetry.Spell {
	sp := telemetry.Spell{Subject: r.key + "@" + r.ref, Ref: r.ref, Tier: r.tier, Via: r.via.String,
		Outcome: outcome, Settled: at, Attempts: r.attempts}
	if r.owner != "" && r.repo != "" {
		sp.Repository = r.owner + "/" + r.repo
	}
	if began, err := time.Parse(time.RFC3339Nano, r.since.String); r.since.Valid && err == nil {
		sp.Since = began
	}
	if claimed, err := time.Parse(time.RFC3339Nano, r.claimed.String); r.claimed.Valid && err == nil {
		sp.Claimed = claimed
	}
	return sp
}

// Subject is how a row's spell is followed for its trace: its node and reference.
func (k Key) Subject() string { return k.NodeKey + "@" + k.Ref }

// SpellTally is how many rows wait in one state, in one tier, in spells one cause began, and when the
// oldest of those spells began: zero when none of them recorded a start.
type SpellTally struct {
	Tier, Via, State string
	Rows             int
	Oldest           time.Time
}

// SpellTallies counts the rows waiting in a spell of pending work by tier, cause and state, the stuck
// being rows that failed at least stuckAfter attempts. A spell begun before causes were recorded
// counts under telemetry.Unrecorded, and its start under none.
func (s *Store) SpellTallies(stuckAfter int) ([]SpellTally, error) {
	return queryAll(s, "tallying what waits for analysis", func(r *sql.Rows) (SpellTally, error) {
		var it SpellTally
		var oldest sql.NullString
		if err := r.Scan(&it.Tier, &it.Via, &it.State, &it.Rows, &oldest); err != nil {
			return it, err
		}
		if at, err := time.Parse(time.RFC3339Nano, oldest.String); oldest.Valid && err == nil {
			it.Oldest = at
		}
		return it, nil
	}, `SELECT `+tierOfRow+`, COALESCE(pending_via, ?), `+queueStateSQL+`,
	           COUNT(*), MIN(`+frontierTimestampOrder("pending_since")+`)
	      FROM abom_frontier
	     WHERE status IN ('pending', 'running')
	     GROUP BY 1, 2, 3`, telemetry.Unrecorded, stuckAfter)
}
