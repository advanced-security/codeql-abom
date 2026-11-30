package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// DerivationWriter atomically persists a derivation; rollback is required unless commit succeeds.
type DerivationWriter interface {
	// ReplaceReach makes each node's stored reach what reach says, nil being none, and writes only what
	// differs. Whole replaces all of it: a node reach does not name has none, and nothing stored is read.
	ReplaceReach(reach map[int64]*ReachWrite, whole bool) (int, error)
	// ReplaceExposure makes each node's stored exposure its routes to each advisory, none where it names
	// none. Whole replaces all of it.
	ReplaceExposure(exposure map[int64]map[string][]ExposureRoute, whole bool) (int, error)
	// DeriveEdgeFacts derives every edge fact when whole, else only the one read from exposure.
	DeriveEdgeFacts(whole bool) (int, error)
	MarkReach(version string, inputs map[int64]ReachInput, whole bool) error
	Commit() error
	Rollback() error
}

type ReachCounts struct{ Hops, Steps, Jobs, Workflows int }

// ReachWrite contains measured counts, not the graph traversal that produced them.
type ReachWrite struct {
	Repositories        map[int64]ReachCounts
	Versions            map[string]map[int64]int
	MaxDepth, RefsInUse int
}

// rollup is what abom_blast_radius holds for r: repositories, steps, jobs, workflows, depth and refs.
func (r ReachWrite) rollup() [6]int {
	out := [6]int{len(r.Repositories), 0, 0, 0, r.MaxDepth, r.RefsInUse}
	for _, c := range r.Repositories {
		out[1], out[2], out[3] = out[1]+c.Steps, out[2]+c.Jobs, out[3]+c.Workflows
	}
	return out
}

type ExposureRoute struct {
	RepositoryID int64
	Hops         int
	Path         []string
}

var reachTables = []string{"abom_blast_radius", "abom_node_reach", "abom_node_version_reach"}

type derivationWriter struct {
	tx *transaction
}

func (s *Store) BeginDerivation() (DerivationWriter, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("beginning transaction: %w", err)
	}
	return &derivationWriter{tx: tx}, nil
}

func (w *derivationWriter) MarkReach(version string, inputs map[int64]ReachInput, whole bool) error {
	return markReach(w.tx, version, inputs, whole)
}
func (w *derivationWriter) DeriveEdgeFacts(whole bool) (int, error) {
	return deriveEdgeFacts(w.tx, whole)
}
func (w *derivationWriter) Commit() error   { return w.tx.Commit() }
func (w *derivationWriter) Rollback() error { return w.tx.Rollback() }

func affectedRows(res sql.Result) int {
	n, err := res.RowsAffected()
	if err != nil {
		return 0
	}
	return int(n)
}

// reachVersion is one row of abom_node_version_reach.
type reachVersion struct {
	node   int64
	commit string
	repo   int64
}

// storedReach is what abom_node_reach, abom_node_version_reach and abom_blast_radius hold for some
// nodes; any count may never have been measured.
type storedReach struct {
	repositories map[[2]int64][4]sql.NullInt64
	versions     map[reachVersion]int
	rollups      map[int64][6]sql.NullInt64
}

// reachChanges is what ReplaceReach writes: the rows that differ and the keys of the rows to retract.
type reachChanges struct {
	repositories, versions, rollups             [][]any
	goneRepositories, goneVersions, goneRollups [][]any
}

// changes is what turns have into reach, nil being none.
func (have storedReach) changes(reach map[int64]*ReachWrite) (c reachChanges) {
	for node, r := range reach {
		var want ReachWrite
		if r != nil {
			want = *r
		}
		for repo, n := range want.Repositories {
			if h, ok := have.repositories[[2]int64{node, repo}]; !ok || !sameCounts(h[:], n.Hops, n.Steps, n.Jobs, n.Workflows) {
				c.repositories = append(c.repositories, []any{node, repo, n.Hops, n.Steps, n.Jobs, n.Workflows})
			}
		}
		for commit, repos := range want.Versions {
			for repo, hops := range repos {
				if h, ok := have.versions[reachVersion{node, commit, repo}]; !ok || h != hops {
					c.versions = append(c.versions, []any{node, commit, repo, hops})
				}
			}
		}
		stored, ok := have.rollups[node]
		switch {
		case r == nil && ok:
			c.goneRollups = append(c.goneRollups, []any{node})
		case r != nil:
			if n := r.rollup(); !ok || !sameCounts(stored[:], n[:]...) {
				c.rollups = append(c.rollups, []any{node, n[0], n[1], n[2], n[3], n[4], n[5]})
			}
		}
	}
	for k := range have.repositories {
		if _, ok := reach[k[0]].repositoryOf(k[1]); !ok {
			c.goneRepositories = append(c.goneRepositories, []any{k[0], k[1]})
		}
	}
	for v := range have.versions {
		if _, ok := reach[v.node].versionOf(v.commit, v.repo); !ok {
			c.goneVersions = append(c.goneVersions, []any{v.node, v.commit, v.repo})
		}
	}
	return c
}

func (w *derivationWriter) ReplaceReach(reach map[int64]*ReachWrite, whole bool) (int, error) {
	n := 0
	have := storedReach{repositories: map[[2]int64][4]sql.NullInt64{}, versions: map[reachVersion]int{},
		rollups: map[int64][6]sql.NullInt64{}}
	if whole {
		for _, table := range reachTables {
			res, err := w.tx.Exec(`DELETE FROM ` + table)
			if err != nil {
				return n, fmt.Errorf("clearing %s: %w", table, err)
			}
			n += affectedRows(res)
		}
	} else if err := w.readReach(slices.Sorted(maps.Keys(reach)), &have); err != nil {
		return 0, err
	}
	c := have.changes(reach)

	for _, write := range []struct {
		what  string
		count func() (int, error)
	}{
		{"retracting reach", func() (int, error) {
			return execIn(w.tx, `DELETE FROM abom_node_reach WHERE (node_row_id, repository_row_id) IN `, nil, c.goneRepositories)
		}},
		{"retracting reach by version", func() (int, error) {
			return execIn(w.tx, `DELETE FROM abom_node_version_reach
				WHERE (node_row_id, commit_sha, repository_row_id) IN `, nil, c.goneVersions)
		}},
		{"retracting blast radius", func() (int, error) {
			return execIn(w.tx, `DELETE FROM abom_blast_radius WHERE node_row_id IN `, nil, c.goneRollups)
		}},
		{"writing reach", func() (int, error) {
			return len(c.repositories), insertRows(w.tx, `INSERT INTO abom_node_reach
				(node_row_id, repository_row_id, hops, steps, jobs, workflows)`, c.repositories, `
				ON CONFLICT(node_row_id, repository_row_id) DO UPDATE SET
					hops = excluded.hops, steps = excluded.steps, jobs = excluded.jobs, workflows = excluded.workflows`)
		}},
		{"writing reach by version", func() (int, error) {
			return len(c.versions), insertRows(w.tx, `INSERT INTO abom_node_version_reach
				(node_row_id, commit_sha, repository_row_id, hops)`, c.versions, `
				ON CONFLICT(node_row_id, commit_sha, repository_row_id) DO UPDATE SET hops = excluded.hops`)
		}},
		{"writing blast radius", func() (int, error) {
			return len(c.rollups), insertRows(w.tx, `INSERT INTO abom_blast_radius (node_row_id, dependent_repos,
				dependent_steps, dependent_jobs, dependent_workflows, max_depth, refs_in_use)`, c.rollups, `
				ON CONFLICT(node_row_id) DO UPDATE SET
					dependent_repos = excluded.dependent_repos, dependent_steps = excluded.dependent_steps,
					dependent_jobs = excluded.dependent_jobs, dependent_workflows = excluded.dependent_workflows,
					max_depth = excluded.max_depth, refs_in_use = excluded.refs_in_use`)
		}},
	} {
		changed, err := write.count()
		if err != nil {
			return n, fmt.Errorf("%s: %w", write.what, err)
		}
		n += changed
	}
	return n, nil
}

func (r *ReachWrite) repositoryOf(repo int64) (ReachCounts, bool) {
	if r == nil {
		return ReachCounts{}, false
	}
	c, ok := r.Repositories[repo]
	return c, ok
}

func (r *ReachWrite) versionOf(commit string, repo int64) (int, bool) {
	if r == nil {
		return 0, false
	}
	hops, ok := r.Versions[commit][repo]
	return hops, ok
}

// readReach reads what is stored for nodes, once for all of them.
func (w *derivationWriter) readReach(nodes []int64, into *storedReach) error {
	if len(nodes) == 0 {
		return nil
	}
	list, args := inValues(nodes)
	if err := w.scan(`SELECT node_row_id, repository_row_id, hops, steps, jobs, workflows FROM abom_node_reach
		WHERE node_row_id IN `+list, args, func(r *sql.Rows) error {
		var k [2]int64
		var c [4]sql.NullInt64
		if err := r.Scan(&k[0], &k[1], &c[0], &c[1], &c[2], &c[3]); err != nil {
			return err
		}
		into.repositories[k] = c
		return nil
	}); err != nil {
		return fmt.Errorf("reading stored reach: %w", err)
	}
	if err := w.scan(`SELECT node_row_id, commit_sha, repository_row_id, hops FROM abom_node_version_reach
		WHERE node_row_id IN `+list, args, func(r *sql.Rows) error {
		var v reachVersion
		var hops int
		if err := r.Scan(&v.node, &v.commit, &v.repo, &hops); err != nil {
			return err
		}
		into.versions[v] = hops
		return nil
	}); err != nil {
		return fmt.Errorf("reading stored reach by version: %w", err)
	}
	if err := w.scan(`SELECT node_row_id, dependent_repos, dependent_steps, dependent_jobs, dependent_workflows,
		max_depth, refs_in_use FROM abom_blast_radius WHERE node_row_id IN `+list, args, func(r *sql.Rows) error {
		var node int64
		var c [6]sql.NullInt64
		if err := r.Scan(&node, &c[0], &c[1], &c[2], &c[3], &c[4], &c[5]); err != nil {
			return err
		}
		into.rollups[node] = c
		return nil
	}); err != nil {
		return fmt.Errorf("reading stored blast radius: %w", err)
	}
	return nil
}

// sameCounts reports whether stored counts, any of which may never have been measured, are want.
func sameCounts(stored []sql.NullInt64, want ...int) bool {
	for i, w := range want {
		if !stored[i].Valid || stored[i].Int64 != int64(w) {
			return false
		}
	}
	return true
}

func (w *derivationWriter) scan(query string, args []any, each func(*sql.Rows) error) error {
	rows, err := w.tx.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (w *derivationWriter) ReplaceExposure(exposure map[int64]map[string][]ExposureRoute, whole bool) (int, error) {
	var n int
	var err error
	if whole {
		var res sql.Result
		if res, err = w.tx.Exec(`DELETE FROM abom_exposure`); err == nil {
			n = affectedRows(res)
		}
	} else {
		n, err = execIn(w.tx, `DELETE FROM abom_exposure WHERE node_row_id IN `, nil, slices.Sorted(maps.Keys(exposure)))
	}
	if err != nil {
		return 0, fmt.Errorf("retracting exposure: %w", err)
	}
	type key struct {
		repo, node int64
		ghsa       string
	}
	var rows [][]any
	written := 0
	for node, byAdvisory := range exposure {
		for ghsa, routes := range byAdvisory {
			written += len(routes)
			// The last route naming a repository stands, as one upsert each would leave it.
			for _, r := range lastByKey(routes, func(r ExposureRoute) key { return key{r.RepositoryID, node, ghsa} }) {
				path, err := json.Marshal(r.Path)
				if err != nil {
					return 0, fmt.Errorf("encoding path: %w", err)
				}
				rows = append(rows, []any{r.RepositoryID, node, ghsa, r.Hops, string(path)})
			}
		}
	}
	if err := insertRows(w.tx, `INSERT INTO abom_exposure (repository_row_id, node_row_id, ghsa_id, hops, path)`,
		rows, `ON CONFLICT(repository_row_id, node_row_id, ghsa_id) DO UPDATE SET
			hops = excluded.hops, path = excluded.path`); err != nil {
		return 0, fmt.Errorf("recording exposure: %w", err)
	}
	return n + written, nil
}

var _ DerivationWriter = (*derivationWriter)(nil)
