package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Observed records what a probe found k's reference names now, and reports whether it moved: the
// commit the row was analyzed at is a check, and any other puts the row back for cause.
func (q *Queue) Observed(k Key, sha string, cause Cause) (bool, error) {
	var resolved sql.NullString
	err := q.Store.db.QueryRow(`SELECT resolved_sha FROM abom_frontier WHERE node_key = ? AND ref = ?`,
		k.NodeKey, k.Ref).Scan(&resolved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("reading what %q was analyzed at: %w", k.NodeKey, err)
	}
	// Probes and GraphQL can spell one commit in different cases.
	if strings.EqualFold(resolved.String, sha) {
		return false, q.Touch(k)
	}
	return true, q.MarkStale(k, sha, cause)
}

// DepthLimit is how many hops beyond a seed repository the queue follows.
func (q *Queue) DepthLimit() int { return q.maxDepth() }
