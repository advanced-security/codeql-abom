package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// DefaultBatchSize is the number of rows buffered before a flush. Large enough to amortize
// transaction overhead, small enough that a failed unit discards little work.
const DefaultBatchSize = 2000

// Node is a graph vertex awaiting insert.
type Node struct {
	Key          string
	Kind         string
	Owner        string
	Repo         string
	Path         string
	JobID        string
	StepIndex    int
	DisplayName  string
	IsExternal   bool
	RepositoryID int64

	// ContainerKey names the workflow or composite action this node belongs to. It must be
	// added before this node so its id is resolvable at flush time.
	ContainerKey string
}

// Edge is a dependency relationship between two nodes, addressed by node key.
//
// It carries raw extraction only. Whether the reference is pinned, vulnerable or otherwise
// risky is recorded as findings keyed by rule id, never as a field here.
type Edge struct {
	Key          string
	SrcKey       string
	DstKey       string
	Kind         string
	RefRaw       string
	RefValue     string
	PinComment   string
	FilePath     string
	StartLine    int
	StartColumn  int
	EndLine      int
	EndColumn    int
	RepositoryID int64
	QueryRunID   int64
	Provenance   string
}

// Writer accumulates graph rows and flushes them in batches, caching each node's row id for the edges
// that name it.
type Writer struct {
	store     *Store
	batchSize int

	nodes []Node
	edges []Edge

	// nodeIDs holds every node key seen; ResetLocal drops a repository's own, bounding it by one repository.
	nodeIDs map[string]int64
	// external records which cached keys are shared across repositories and must survive Reset.
	external map[string]bool
}

// NewWriter returns a writer bound to the store. A batchSize of zero uses DefaultBatchSize.
func NewWriter(s *Store, batchSize int) *Writer {
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	return &Writer{
		store:     s,
		batchSize: batchSize,
		nodeIDs:   make(map[string]int64),
		external:  make(map[string]bool),
	}
}

// AddNode queues a node. Nodes are deduplicated by key on flush.
func (w *Writer) AddNode(n Node) error {
	w.nodes = append(w.nodes, n)
	if n.IsExternal {
		w.external[n.Key] = true
	}
	if len(w.nodes) >= w.batchSize {
		return w.flushNodes()
	}
	return nil
}

// AddEdge queues an edge. Both endpoints must have been added as nodes before Flush.
func (w *Writer) AddEdge(e Edge) error {
	w.edges = append(w.edges, e)
	if len(w.edges) >= w.batchSize {
		return w.Flush()
	}
	return nil
}

// Flush writes all buffered nodes and then all buffered edges.
func (w *Writer) Flush() error {
	if err := w.flushNodes(); err != nil {
		return err
	}
	return w.flushEdges()
}

// ResetLocal discards cached IDs for repository-scoped nodes, keeping shared external ones.
// Call it between repositories to keep memory flat across a large organization.
func (w *Writer) ResetLocal() {
	for key := range w.nodeIDs {
		if !w.external[key] {
			delete(w.nodeIDs, key)
		}
	}
}

func (w *Writer) flushNodes() error {
	if len(w.nodes) == 0 {
		return nil
	}
	pending := w.nodes
	w.nodes = nil
	keys := make([]string, len(pending))
	for i, n := range pending {
		keys[i] = n.Key
	}
	revived, claimed := false, false
	if err := w.inTx(func(tx *transaction) error {
		var err error
		if revived, err = namesRemoved(tx, keys, false); err != nil {
			return err
		}
		for _, round := range w.nodeRounds(pending) {
			held, err := claimsUnheld(tx, round)
			if err != nil {
				return err
			}
			claimed = claimed || held
			if err := w.upsertNodes(tx, round); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// A page drew the claimed file outside its repository, under a row id below its watermark.
	return w.reloadAfterRevival(revived || claimed)
}

// nodeRounds splits pending into statements that each write a node at most once and after its container,
// skipping what a cached id says is written, so they leave what writing one at a time would.
func (w *Writer) nodeRounds(pending []Node) [][]Node {
	var rounds [][]Node
	var round []Node
	in, written := map[string]bool{}, map[string]bool{}
	for _, n := range pending {
		if _, cached := w.nodeIDs[n.Key]; (cached || written[n.Key]) && !w.mayClaim(n) {
			continue
		}
		if in[n.Key] || in[n.ContainerKey] {
			rounds, round, in = append(rounds, round), nil, map[string]bool{}
		}
		round, in[n.Key], written[n.Key] = append(round, n), true, true
		if n.RepositoryID != 0 {
			delete(w.external, n.Key)
		}
	}
	if len(round) > 0 {
		rounds = append(rounds, round)
	}
	return rounds
}

// claimsUnheld reports whether a repository under review is claiming its own file another repository
// named first, which left it external and held by nobody.
func claimsUnheld(tx *transaction, round []Node) (bool, error) {
	var held [][]any
	for _, n := range round {
		if n.RepositoryID != 0 {
			held = append(held, []any{n.Key, n.RepositoryID})
		}
	}
	if len(held) == 0 {
		return false, nil
	}
	list, args := inValues(held)
	var claimed bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM abom_node n, repository r
		WHERE (n.node_key, r.row_id) IN `+list+` AND n.repository_row_id IS NULL AND r.origin = 'seed')`,
		args...).Scan(&claimed); err != nil {
		return false, fmt.Errorf("reading who holds the nodes: %w", err)
	}
	return claimed, nil
}

// upsertNodes writes round and caches the id each node has: a run naming a pruned node is the world
// saying it exists, so it comes back. A repository under review claims its own file another repository
// named first; a later reference never takes a file from the repository holding it, and a repository
// fetched only as a dependency, whose reference always comes first, claims nothing.
func (w *Writer) upsertNodes(tx *transaction, round []Node) error {
	rows := make([][]any, len(round))
	for i, n := range round {
		rows[i] = []any{n.Key, n.Kind, nullable(n.Owner), nullable(n.Repo), nullable(n.Path), nullable(n.JobID),
			n.StepIndex, nullable(n.DisplayName), n.IsExternal, nullableID(n.RepositoryID),
			nullableID(w.nodeIDs[n.ContainerKey])}
	}
	if err := insertRows(tx, `
		INSERT INTO abom_node
			(node_key, node_kind, owner, repo, path, job_id, step_index,
			 display_name, is_external, repository_row_id, container_node_row_id)`, rows, `
		ON CONFLICT(node_key) DO UPDATE SET
			container_node_row_id = COALESCE(excluded.container_node_row_id,
			                                 abom_node.container_node_row_id),
			is_external = CASE WHEN abom_node.repository_row_id IS NULL AND excluded.repository_row_id IN
			                        (SELECT row_id FROM repository WHERE origin = 'seed')
			                   THEN excluded.is_external ELSE abom_node.is_external END,
			repository_row_id = CASE WHEN abom_node.repository_row_id IS NULL AND excluded.repository_row_id IN
			                        (SELECT row_id FROM repository WHERE origin = 'seed')
			                   THEN excluded.repository_row_id ELSE abom_node.repository_row_id END,
			removed_at = NULL, removed_generation = NULL
		RETURNING node_key, row_id`, func(r *sql.Rows) error {
		var key string
		var id int64
		if err := r.Scan(&key, &id); err != nil {
			return err
		}
		w.nodeIDs[key] = id
		return nil
	}); err != nil {
		return fmt.Errorf("writing %d nodes: %w", len(rows), err)
	}
	return nil
}

// mayClaim reports whether n is a repository's own file the writer knows only from another
// repository's reference: a cached id says the row exists, not who holds it.
func (w *Writer) mayClaim(n Node) bool {
	return n.RepositoryID != 0 && w.external[n.Key]
}

// reloadAfterRevival tells every open cursor to load the graph again when something removed came
// back: its row id is below their watermark, so no delta would ever carry it to a page that saw it go.
func (w *Writer) reloadAfterRevival(revived bool) error {
	if !revived {
		return nil
	}
	_, err := w.store.nextGeneration(true)
	return err
}

func (w *Writer) flushEdges() error {
	if len(w.edges) == 0 {
		return nil
	}
	pending := w.edges
	w.edges = nil
	keys := make([]string, len(pending))
	for i, e := range pending {
		keys[i] = e.Key
	}
	broadened, revived := false, false
	if err := w.inTx(func(tx *transaction) error {
		var err error
		if revived, err = namesRemoved(tx, keys, true); err != nil {
			return err
		}
		for _, round := range edgeRounds(pending) {
			incoming := make([]incomingEdge, len(round))
			for i, e := range round {
				src, ok := w.nodeIDs[e.SrcKey]
				if !ok {
					return fmt.Errorf("edge %q references unknown source node %q", e.Key, e.SrcKey)
				}
				dst, ok := w.nodeIDs[e.DstKey]
				if !ok {
					return fmt.Errorf("edge %q references unknown target node %q", e.Key, e.DstKey)
				}
				incoming[i] = incomingEdge{e, src, dst}
			}
			gained, err := writeEdges(tx, incoming)
			if err != nil {
				return err
			}
			broadened = broadened || gained
		}
		// A node the writer knew skipped its upsert, and a live edge under a removed node contradicts it.
		named, err := reviveNamedBy(tx, keys)
		revived = revived || named > 0
		return err
	}); err != nil {
		return err
	}
	if revived && !broadened {
		return w.reloadAfterRevival(true)
	}
	// A broadening changes no row id, so no delta describes it; an ordinary re-observation reloads nothing.
	if broadened {
		if _, err := w.store.nextGeneration(true); err != nil {
			return err
		}
	}
	return nil
}

// edgeRounds splits pending where an edge is named again, so each statement writes an edge once and a
// second observation meets the first's row, as writing one at a time would.
func edgeRounds(pending []Edge) [][]Edge {
	var rounds [][]Edge
	start, in := 0, map[string]bool{}
	for i, e := range pending {
		if in[e.Key] {
			rounds, start, in = append(rounds, pending[start:i]), i, map[string]bool{}
		}
		in[e.Key] = true
	}
	return append(rounds, pending[start:])
}

// incomingEdge is an edge to write with its endpoints' row ids.
type incomingEdge struct {
	Edge
	src, dst int64
}

// writeEdges writes edges that each name a different row, and reports whether one broadens an edge on
// record into a shape it was not a member of.
func writeEdges(tx *transaction, edges []incomingEdge) (bool, error) {
	broadened := false
	for batch := range slices.Chunk(edges, listLimit) {
		if err := guardEdgeAnalysisModes(tx, batch); err != nil {
			return false, err
		}
		broadens, err := edgeModesBroaden(tx, batch)
		if err != nil {
			return false, err
		}
		broadened = broadened || broadens
	}
	rows := make([][]any, len(edges))
	for i, e := range edges {
		rows[i] = []any{e.Key, nullableID(e.QueryRunID), e.src, e.dst, e.Kind, nullable(e.RefRaw),
			nullable(e.RefValue), nullable(e.PinComment), nullable(e.FilePath), e.StartLine, e.StartColumn,
			e.EndLine, e.EndColumn, nullableID(e.RepositoryID), nullable(e.Provenance)}
	}
	if err := insertRows(tx, `
		INSERT INTO abom_edge
			(edge_key, query_run_id, src_node_row_id, dst_node_row_id, edge_kind,
			 ref_raw, ref_value, pin_comment, file_path, start_line, start_column,
			 end_line, end_column, repository_row_id, provenance)`, rows, `
		ON CONFLICT(edge_key) DO UPDATE SET
			query_run_id    = CASE WHEN `+keepsRegularWriter+`
				THEN abom_edge.query_run_id ELSE excluded.query_run_id END,
			-- The row is its writer's declaration whole: a target beside another commit's
			-- kind or declaring node is a row no reader can take at its word.
			edge_kind       = CASE WHEN `+keepsRegularWriter+`
				THEN abom_edge.edge_kind ELSE excluded.edge_kind END,
			src_node_row_id = CASE WHEN `+keepsRegularWriter+`
				THEN abom_edge.src_node_row_id ELSE excluded.src_node_row_id END,
			ref_raw         = excluded.ref_raw,
			ref_value       = excluded.ref_value,
			pin_comment     = excluded.pin_comment,
			dst_node_row_id = excluded.dst_node_row_id,
			-- ClassifyEdgeBoundaries fills only what is unset, so a moved target forgets its class.
			boundary        = CASE WHEN abom_edge.dst_node_row_id = excluded.dst_node_row_id
			                       THEN abom_edge.boundary END,
			-- Every fact derived from where the edge points returns as unknown until the next pass;
			-- owned_depth measures the source's container, which a moving target leaves alone.
			-- ref_style reads the reference as well, so a line rewritten from @v4 to a commit forgets it.
			ref_style       = CASE WHEN abom_edge.dst_node_row_id = excluded.dst_node_row_id
			                        AND abom_edge.ref_value IS excluded.ref_value
			                       THEN abom_edge.ref_style END,
			advisory_route  = CASE WHEN abom_edge.dst_node_row_id = excluded.dst_node_row_id
			                       THEN abom_edge.advisory_route END,
			finding_route   = CASE WHEN abom_edge.dst_node_row_id = excluded.dst_node_row_id
			                       THEN abom_edge.finding_route END,
			removed_at      = NULL,
			removed_generation = NULL`); err != nil {
		return false, fmt.Errorf("writing %d edges: %w", len(rows), err)
	}
	for batch := range slices.Chunk(edges, listLimit) {
		if err := recordEdgeSightings(tx, batch); err != nil {
			return false, err
		}
	}
	return broadened, nil
}

// keepsRegularWriter holds, in the edge upsert, where an extended run re-observes a row a regular run
// wrote: the row stays that run's, and the guard has already refused a target that differs.
const keepsRegularWriter = `(SELECT analysis_mode FROM abom_query_run
					      WHERE row_id = excluded.query_run_id) = 'extended'
					 AND COALESCE((SELECT analysis_mode FROM abom_query_run
					               WHERE row_id = abom_edge.query_run_id), 'regular') = 'regular'`

// impliedEdgeKind is the kind of a declaration recorded without one, from its target, aliased n, and
// its location's row, aliased e. A `needs:` names a job and nothing else does, and only a job's
// `uses:` calls a workflow. Whether a step is an action manifest's is a fact about the location's
// file, which the extraction stated in the row's kind, so it is not guessed from the path.
const impliedEdgeKind = `CASE
	WHEN n.node_kind = 'job' THEN '` + EdgeKindJobNeedsJob + `'
	WHEN n.node_kind IN ('workflow', 'reusable_workflow') THEN '` + EdgeKindJobUsesReusableWorkflow + `'
	WHEN e.edge_kind = '` + EdgeKindCompositeStepUsesAction + `' THEN '` + EdgeKindCompositeStepUsesAction + `'
	ELSE '` + EdgeKindStepUsesAction + `' END`

// fillDeclarationKinds gives a sighting written without its kind and source the kind its target implies
// and its row's source, and a row whose kind contradicts its target the kind the target implies; both
// change what a page drew under row ids it holds, so every page loads the graph again.
func (s *Store) fillDeclarationKinds() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("beginning to fill what sightings declared: %w", err)
	}
	defer tx.Rollback()
	sightings, err := tx.Exec(`UPDATE abom_edge_sighting
		   SET edge_kind = ` + impliedEdgeKind + `, src_node_row_id = e.src_node_row_id
		  FROM abom_edge_any_mode e, abom_node_live n
		 WHERE e.row_id = abom_edge_sighting.edge_row_id
		   AND n.row_id = abom_edge_sighting.dst_node_row_id
		   AND abom_edge_sighting.edge_kind IS NULL`)
	if err != nil {
		return fmt.Errorf("filling the kind each sighting declared: %w", err)
	}
	rows, err := tx.Exec(`UPDATE abom_edge
		   SET edge_kind = repaired.kind
		  FROM (SELECT e.row_id, ` + impliedEdgeKind + ` AS kind
		          FROM abom_edge_any_mode e JOIN abom_node_live n ON n.row_id = e.dst_node_row_id
		         WHERE (e.edge_kind = '` + EdgeKindJobNeedsJob + `') <> (n.node_kind = 'job')) repaired
		 WHERE repaired.row_id = abom_edge.row_id`)
	if err != nil {
		return fmt.Errorf("repairing rows whose kind contradicts their target: %w", err)
	}
	filled, err := sightings.RowsAffected()
	if err != nil {
		return err
	}
	repaired, err := rows.RowsAffected()
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("filling what sightings declared: %w", err)
	}
	if filled+repaired == 0 {
		return nil
	}
	_, err = s.nextGeneration(true)
	return err
}

func (w *Writer) inTx(fn func(*transaction) error) error {
	tx, err := w.store.db.Begin()
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Repository origins.
const (
	// OriginSeed marks a repository under review.
	OriginSeed = "seed"
	// OriginUpstream marks a repository fetched only to resolve what the seeds depend on.
	OriginUpstream = "upstream"
)

// OwnedOrigin is what the origins term calls the declaration's answer. No repository holds it as its
// origin: how a repository arrived never says whose it is.
const OwnedOrigin = "owned"

// UpsertRepository returns the row id for a repository, inserting it when absent.
func (s *Store) UpsertRepository(fullName, url string) (int64, error) {
	if _, err := s.db.Exec(
		`INSERT INTO repository (repository_full_name, repository_url) VALUES (?, ?)
		 ON CONFLICT(repository_full_name) DO UPDATE SET repository_url = excluded.repository_url`,
		fullName, nullable(url)); err != nil {
		return 0, fmt.Errorf("upserting repository %q: %w", fullName, err)
	}
	return s.repositoryID(fullName)
}

// InsertUpstreamRepository adds a repository that is not under review.
//
// An existing row is left untouched: a repository can be both under review and depended on by
// others, and demoting it would erase it from its own report.
func (s *Store) InsertUpstreamRepository(fullName string) (int64, error) {
	if _, err := s.db.Exec(
		`INSERT INTO repository (repository_full_name, origin) VALUES (?, ?)
		 ON CONFLICT(repository_full_name) DO NOTHING`,
		fullName, OriginUpstream); err != nil {
		return 0, fmt.Errorf("inserting upstream repository %q: %w", fullName, err)
	}
	return s.repositoryID(fullName)
}

// InsertOwnedRepository records a repository the operator owns.
//
// It promotes an existing row rather than skipping it: a repository first seen as somebody else's
// dependency is recorded `upstream`, and a declaration is new information about it — the operator
// owns it, so it is a root of its own report and not only a leaf of someone else's. This is the
// one direction that changes an origin; InsertUpstreamRepository never demotes, so the two cannot
// fight over the same row.
func (s *Store) InsertOwnedRepository(fullName string) (int64, error) {
	if _, err := s.db.Exec(
		`INSERT INTO repository (repository_full_name, origin) VALUES (?, ?)
		 ON CONFLICT(repository_full_name) DO UPDATE SET origin = excluded.origin`,
		fullName, OriginSeed); err != nil {
		return 0, fmt.Errorf("inserting owned repository %q: %w", fullName, err)
	}
	return s.repositoryID(fullName)
}

// ListedRepository is what one listing said about a repository the operator owns.
type ListedRepository struct {
	Repository string
	// DefaultBranch is empty when the listing named none, which leaves the recorded one as it was.
	DefaultBranch string
	// ReplaceProperties says the listing carried every value the repository has, so Properties replaces
	// what is recorded; without it, Properties is ignored and nothing recorded changes.
	ReplaceProperties bool
	Properties        []PropertyValue
}

// RecordListedRepositories records, in one transaction, what InsertOwnedRepository, SetDefaultBranch
// and ReplacePropertyValues would for each repository, and answers how each was recorded before, ""
// for one the corpus had never seen.
func (s *Store) RecordListedRepositories(listed []ListedRepository) ([]string, error) {
	before := make([]string, len(listed))
	if len(listed) == 0 {
		return before, nil
	}
	names := make([]string, 0, len(listed))
	for _, r := range listed {
		if r.Repository == "" {
			return nil, fmt.Errorf("store: RecordListedRepositories needs every repository named")
		}
		names = append(names, r.Repository)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("recording listed repositories: %w", err)
	}
	defer tx.Rollback()
	list, args := inValues(names)
	rows, err := tx.Query(`SELECT repository_full_name, origin FROM repository WHERE repository_full_name IN `+list, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the origins of %d repositories: %w", len(names), err)
	}
	origins, err := collectRows(rows, func(r *sql.Rows) ([2]string, error) {
		var o [2]string
		return o, r.Scan(&o[0], &o[1])
	})
	if err != nil {
		return nil, fmt.Errorf("reading the origins of %d repositories: %w", len(names), err)
	}
	was := make(map[string]string, len(origins))
	for _, o := range origins {
		was[o[0]] = o[1]
	}

	// A repository listed twice is recorded as the second listing would find the first's.
	type owned struct{ name, branch string }
	var repositories []owned
	at := map[string]int{}
	properties := map[string][]PropertyValue{}
	for i, r := range listed {
		before[i] = was[r.Repository]
		was[r.Repository] = OriginSeed
		if k, ok := at[r.Repository]; ok {
			repositories[k].branch = cmp.Or(r.DefaultBranch, repositories[k].branch)
		} else {
			at[r.Repository] = len(repositories)
			repositories = append(repositories, owned{r.Repository, r.DefaultBranch})
		}
		if r.ReplaceProperties {
			properties[r.Repository] = r.Properties
		}
	}
	upserts := make([][]any, 0, len(repositories))
	for _, r := range repositories {
		upserts = append(upserts, []any{r.name, OriginSeed, nullable(r.branch)})
	}
	if err := insertRows(tx, `INSERT INTO repository (repository_full_name, origin, default_branch)`, upserts, `
		ON CONFLICT(repository_full_name) DO UPDATE SET origin = excluded.origin,
		default_branch = COALESCE(excluded.default_branch, repository.default_branch)`); err != nil {
		return nil, fmt.Errorf("inserting %d owned repositories: %w", len(upserts), err)
	}
	replaced := slices.Sorted(maps.Keys(properties))
	if _, err := execIn(tx, `DELETE FROM abom_repository_property WHERE repository_full_name IN `, nil, replaced); err != nil {
		return nil, fmt.Errorf("replacing the property values of %d repositories: %w", len(replaced), err)
	}
	var values [][]any
	for _, name := range replaced {
		for _, v := range properties[name] {
			if v.Name != "" {
				values = append(values, []any{name, v.Name, v.Value})
			}
		}
	}
	if err := insertRows(tx, `INSERT INTO abom_repository_property (repository_full_name, property_name, value)`,
		values, `ON CONFLICT DO NOTHING`); err != nil {
		return nil, fmt.Errorf("replacing the property values of %d repositories: %w", len(replaced), err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("recording listed repositories: %w", err)
	}
	return before, nil
}

// Upserts can update a row, so LastInsertId cannot identify the repository they wrote.
func (s *Store) repositoryID(fullName string) (int64, error) {
	var id int64
	if err := s.db.QueryRow(
		`SELECT row_id FROM repository WHERE repository_full_name = ?`, fullName).Scan(&id); err != nil {
		return 0, fmt.Errorf("resolving repository %q: %w", fullName, err)
	}
	return id, nil
}

// RepositoryOrigin reports how a repository is currently recorded, or "" if the corpus has never
// seen it. The distinction is what tells a caller whether it found something new or re-found
// something it already had under another description.
func (s *Store) RepositoryOrigin(fullName string) (string, error) {
	var origin string
	err := s.db.QueryRow(
		`SELECT origin FROM repository WHERE repository_full_name = ?`, fullName).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading origin of %q: %w", fullName, err)
	}
	return origin, nil
}

// nullable stores empty strings as NULL so that "absent" and "empty" stay distinguishable and
// indexes do not fill with meaningless empty keys.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}
