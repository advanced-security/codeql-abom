package store

import (
	"fmt"
	"time"
)

// NodeRef is one queued item: a dependency at one reference.
type NodeRef struct {
	NodeKey string
	Ref     string
}

// ExpediteRefs marks specific references to be claimed ahead of the ranking.
//
// Expedite takes node keys, which prioritizes every reference of an action the crawl has ever
// seen. That is right for an operator asking about a repository and wrong for work chosen because
// one particular tree is worth reading: a popular action has dozens of analyzed references, and
// prioritizing the ones nobody pinned spends a checkout and a database build per useless tree.
func (q *Queue) ExpediteRefs(refs []NodeRef) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}

	refs = lastByKey(refs, func(ref NodeRef) NodeRef { return ref })
	n, err := execIn(q.Store.db, `
		UPDATE abom_frontier SET expedited_at = ?
		WHERE status = '`+StatusPending+`' AND (node_key, ref) IN `, []any{q.now().Format(time.RFC3339Nano)}, refs)
	if err != nil {
		return 0, fmt.Errorf("expediting %d references: %w", len(refs), err)
	}
	return n, nil
}
