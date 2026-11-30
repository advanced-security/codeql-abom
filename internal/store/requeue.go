package store

import (
	"database/sql"
	"fmt"
)

// RequeueStale requeues done items whose repository was not analyzed at the identity given.
//
// A whole-tier requeue is the blunt instrument: the skip makes an unchanged pair free to
// re-analyze, but the checkout in front of it is not, so re-running a tier still clones every
// repository in it. Selecting on the identity is what makes "re-analyze what has not run since
// this pack changed" cost only the repositories it names.
//
// The digests are matched as a set rather than one at a time because a plan draws on several
// packs, and a repository missing any one of them has work to do.
func (s *Store) RequeueStale(cliVersion string, packDigests []string) (int, error) {
	if cliVersion == "" || len(packDigests) == 0 {
		return 0, fmt.Errorf(
			"store: RequeueStale needs a CodeQL version and at least one pack digest; " +
				"an empty identity would requeue everything recorded")
	}

	digests, digestArgs := inValues(packDigests)
	args := append(append([]any{cliVersion}, digestArgs...), len(packDigests))
	// Unavailable is left alone: re-running a checkout that cannot succeed is known in advance.
	n, err := putBack(s.db, Cause{Via: ViaReanalyze}, "", `status = 'done' AND (
			SELECT COUNT(DISTINCT r.pack_digest) FROM abom_query_run r
			WHERE r.repository = abom_frontier.owner || '/' || abom_frontier.repo
			  -- A closure run under the new CodeQL is not the crawl's analysis of this row.
			  AND r.analysis_mode = 'regular'
			  AND r.cli_version = ?
			  AND r.pack_digest IN `+digests+`
		) < ?`, args...)
	if err != nil {
		return 0, fmt.Errorf("requeueing what is out of date: %w", err)
	}
	return n, nil
}

// RequeueRepository requeues the dependencies one repository answers.
//
// The tier a dependency happens to sit in is not the granularity anyone reasons about when they
// have just fixed something they own. Naming a repository that could not be fetched retries it,
// since fixing access to one repository is exactly that kind of fix.
func (s *Store) RequeueRepository(fullName string) (int, error) {
	if fullName == "" {
		return 0, fmt.Errorf("store: RequeueRepository needs a repository")
	}
	// Named by you, so read again whatever it last held; nothing to analyze included.
	n, err := putBack(s.db, Cause{Via: ViaResync}, "",
		`status IN ('done', 'nothing') AND LOWER(owner || '/' || repo) = LOWER(?)`, fullName)
	if err != nil {
		return 0, fmt.Errorf("requeueing %s: %w", fullName, err)
	}
	retried, err := s.retryUnavailable(` AND LOWER(owner || '/' || repo) = LOWER(?)`, fullName)
	if err != nil {
		return 0, err
	}
	return n + retried.Requeued, nil
}

// UnavailableRetry is what an operator's retry of unavailable work did.
type UnavailableRetry struct {
	Requeued int `json:"requeued"`
	// Left unavailable, because no change of access can fetch a reference that names no
	// repository.
	NamesNoRepository int `json:"namesNoRepository"`
}

func (s *Store) SourcePolicySkipped(repository string) (bool, error) {
	var found bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM abom_frontier
		WHERE status = 'unavailable' AND reason LIKE 'source policy:%'
		  AND LOWER(owner || '/' || repo) = LOWER(?))`, repository).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("reading source-policy skips: %w", err)
	}
	return found, nil
}

func (s *Store) RetrySourcePolicy(repository string) (int, error) {
	result, err := s.retryUnavailable(` AND reason LIKE 'source policy:%'
		AND LOWER(owner || '/' || repo) = LOWER(?)`, repository)
	return result.Requeued, err
}

// RetryUnavailable puts every dependency that could not be fetched back in the queue.
//
// Nothing retries unavailable work on its own: Git reports a missing credential and a missing
// repository alike, so only an operator knows that access changed.
func (s *Store) RetryUnavailable() (UnavailableRetry, error) {
	return s.retryUnavailable("")
}

// retryUnavailable resets the unavailable rows a filter selects to a fresh pending state.
//
// The rows are read in full before any is written: the store has one connection, and a write
// issued while a result set is still open waits on it forever.
func (s *Store) retryUnavailable(filter string, args ...any) (UnavailableRetry, error) {
	type row struct{ key, ref, owner, repo string }
	rows, err := queryAll(s, "reading unavailable work", func(r *sql.Rows) (row, error) {
		var it row
		return it, r.Scan(&it.key, &it.ref, &it.owner, &it.repo)
	}, `SELECT node_key, ref, COALESCE(owner, ''), COALESCE(repo, '') FROM abom_frontier
		WHERE status = 'unavailable'`+filter, args...)
	if err != nil {
		return UnavailableRetry{}, err
	}

	var out UnavailableRetry
	var back []NodeRef
	for _, it := range rows {
		if !NamesARepository(it.owner, it.repo) {
			out.NamesNoRepository++
			continue
		}
		back = append(back, NodeRef{NodeKey: it.key, Ref: it.ref})
	}
	if out.Requeued, err = putBackUnavailable(s.db, ViaResync, back); err != nil {
		return UnavailableRetry{}, fmt.Errorf("retrying unavailable work: %w", err)
	}
	return out, nil
}

// putBackUnavailable puts back the unavailable rows refs name, forgetting why they were settled.
func putBackUnavailable(db execer, via string, refs []NodeRef) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	list, args := inValues(refs)
	return putBack(db, Cause{Via: via}, forgetSettled, `status = 'unavailable' AND (node_key, ref) IN `+list, args...)
}

// NamesARepository reports whether owner/repo could address a real repository.
//
// A `uses:` assembled from an expression extracts with the expression where the account should
// be, giving keys like `${{ github.repository }}/setup`. Recording the reference verbatim is
// right — it is what the workflow says — but no such repository exists, so a checkout only
// rediscovers that.
func NamesARepository(owner, repo string) bool {
	if owner == "" || repo == "" || len(owner) > 39 {
		return false
	}
	for _, r := range owner {
		if !isASCIILetterOrDigit(r) && r != '-' {
			return false
		}
	}
	for _, r := range repo {
		if !isASCIILetterOrDigit(r) && r != '-' && r != '_' && r != '.' {
			return false
		}
	}
	return true
}

func isASCIILetterOrDigit(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// FrontierKeysFor returns the queued items one repository answers.
//
// Requeueing and expediting are separate steps because they are separate decisions: putting work
// back is about what to run, running it next is about when.
func (s *Store) FrontierKeysFor(fullName string) ([]string, error) {
	return queryAll(s, "reading queued items for "+fullName, func(r *sql.Rows) (string, error) {
		var key string
		return key, r.Scan(&key)
	}, `SELECT node_key FROM abom_frontier
		WHERE status = 'pending' AND LOWER(owner || '/' || repo) = LOWER(?)
		ORDER BY node_key`, fullName)
}
