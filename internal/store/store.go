// Package store persists the ABOM graph and supporting evidence in SQLite or PostgreSQL.
//
// The design target is an organization of 20,000+ repositories, which implies millions of edge
// rows. Two choices follow from that and are load-bearing rather than incidental: indexes are
// built after bulk loading rather than maintained during it, and writes are batched through
// prepared statements inside explicit transactions.
package store

import (
	"cmp"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"sync"

	_ "github.com/mattn/go-sqlite3"
)

// Store shares relational semantics across dialects; production consumers use Backend.
type Store struct {
	db       *database
	bulkMode bool
	dsn      string
	// decisions signs and verifies what this database decides; shared by its leased and
	// snapshot views.
	decisions *decisionKeys
	borrowed  bool
	// world is the simulated world this process names, which migrating an unmarked database marks.
	world string
	// renewal is the PostgreSQL connection the coordinator's lease is renewed on, opened when first
	// renewed.
	renewal   *sql.DB
	renewalMu sync.Mutex
	// closure is what this process last wrote of the closure its queue claims inside.
	closure *closureMirror
}

// Options tunes how the database is opened.
type Options struct {
	// ReadOnly opens an existing schema without permitting migrations or persisted writes.
	ReadOnly bool
	// BulkLoad trades crash durability for insert throughput. Safe for ingestion runs, which
	// are restartable from the ingest ledger, and not safe for a long-lived serving database.
	BulkLoad bool

	// CacheSizeKB is the page cache size. Negative values are interpreted by SQLite as KiB.
	CacheSizeKB int

	// Demo admits a database marked as Demo practice data, which every other open refuses.
	Demo bool

	// World is the simulated world this process reads; empty is $ABOM_SIMULATED_WORLD. A database
	// marked with a world opens only for the process naming it.
	World string

	// AuthzDir holds the key decisions are signed with and the bundle that verifies them. Empty is
	// DefaultAuthzDir: beside a SQLite file, and none for PostgreSQL, which then declares nothing.
	AuthzDir string

	// Measured names the store in what this process serves about itself, such as how long work
	// waited for its connection. Empty serves nothing, as for every store but a server's own.
	Measured string
}

// DefaultCacheSizeKB gives SQLite a 256 MiB page cache, which keeps the b-tree interior pages
// resident during multi-million row loads.
const DefaultCacheSizeKB = 256 * 1024

// Open opens SQLite directly for backend-specific tests; production uses OpenBackend.
func Open(path string, opts Options) (*Store, error) {
	keys := &decisionKeys{dir: cmp.Or(opts.AuthzDir, DefaultAuthzDir(path))}
	dsn := sqliteDSN(path)
	if opts.ReadOnly {
		if !strings.HasPrefix(path, "file:") {
			path = (&url.URL{Scheme: "file", Path: path, OmitHost: true}).String()
		}
		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}
		dsn = path + separator + "mode=ro&_busy_timeout=30000&_foreign_keys=on&_txlock=deferred"
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}

	// A single writer avoids SQLITE_BUSY contention; concurrency belongs in the work queue
	// feeding this store, not in competing writers.
	db.SetMaxOpenConns(1)

	s := &Store{db: &database{raw: db, readOnly: opts.ReadOnly}, bulkMode: opts.BulkLoad, dsn: path, decisions: keys,
		closure: newClosureMirror()}
	if opts.ReadOnly {
		if err := db.Ping(); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("opening read-only database: %w", err)
		}
	} else if err := s.applyPragmas(opts); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.refuseDemo(opts); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.refuseWorld(opts); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// sqliteDSN is what a writable store opens the database at path with.
func sqliteDSN(path string) string {
	return path + "?_busy_timeout=30000&_foreign_keys=on&_txlock=immediate"
}

func (s *Store) applyPragmas(opts Options) error {
	cache := opts.CacheSizeKB
	if cache == 0 {
		cache = DefaultCacheSizeKB
	}

	pragmas := []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA temp_store = MEMORY",
		fmt.Sprintf("PRAGMA cache_size = -%d", cache),
	}
	if s.bulkMode {
		pragmas = append(pragmas, "PRAGMA synchronous = OFF")
	} else {
		pragmas = append(pragmas, "PRAGMA synchronous = NORMAL")
	}

	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("applying %q: %w", p, err)
		}
	}
	return nil
}

// DB is fixture access, never part of the production contract.
func (s *Store) DB() *database { return s.db }

// createTables are the CREATE TABLE statements that follow the main schema, in the order they run.
//
// Every one runs before the column pass, because that pass is one sweep of ALTER TABLE and a table
// it names but that does not exist yet fails on every fresh database. Additive, so a corpus
// upgraded in place gains them without a rebuild.
var createTables = []struct {
	what string
	ddl  string
}{
	{"the commit content table", commitContentDDL},
	{"the authorization log", authzLogDDL},
	{"the authorization decision index", authzDecisionDDL},
	{"the lock coverage table", lockCoverageDDL},
	{"the lock verification table", lockVerificationDDL},
	{"the declared scope tables", ownedScopeDDL},
	{"the cycle spend table", cycleSpendDDL},
	{"the saved view table", savedViewDDL},
	{"the response cache table", httpCacheDDL},
	{"the discovery state table", discoveryStateDDL},
	{"the discovery startup table", discoveryStartupDDL},
	{"the query test table", queryTestDDL},
	{"the query request table", queryRequestDDL},
	{"the authoring session tables", authoringSessionDDL},
	{"the printed tree table", authoringASTDDL},
	{"the review table", authoringReviewDDL},
	{"the request draft table", requestDraftDDL},
	{"the tool path table", toolPathDDL},
	{"the enumeration state table", enumerationStateDDL},
	{"the repository property table", repositoryPropertyDDL},
	{"the property schema table", propertySchemaDDL},
	{"the policy tables", policyDDL},
	{"the comparison tables", comparisonDDL},
	{"the reach mark tables", reachMarkDDL},
	{"the consistency check tables", checkDDL},
	{"the event delivery log", eventLogDDL},
	{"the token pool tables", poolDDL},
	{"the App installation tables", appInstallationDDL},
	{"the repository role table", repositoryRoleDDL},
	{"the workflow run table", workflowRunDDL},
	{"the code scanning setup tables", setupDDL},
	{"the default setup write tables", setupWriteDDL},
	{"the coordinator lease and receipt tables", coordinationDDL},
	{"the kept document table", keptObjectDDL},
	{"the queue's closure", queueClosureDDL},
	{"who wrote the queue's closure", queueClosureWriterDDL},
	{"the signed-in session table", sessionDDL},
	{"the demo dataset marker", demoDatasetDDL},
	{"the simulated world marker", simulatedWorldDDL},
}

// Migrate creates all tables and adds any columns introduced since the database was created, and
// marks the database with the simulated world its process names. It is safe to call on an existing
// database.
func (s *Store) Migrate() error {
	if err := s.migrate(); err != nil {
		return err
	}
	return s.markNamed()
}

func (s *Store) migrate() error {
	if s.db.readOnly {
		return fmt.Errorf("migrations are unavailable on a read-only backend")
	}
	if s.db.fence != nil {
		return fmt.Errorf("migrations require the primary store, not a leased writer")
	}
	if s.db.postgres {
		return s.migratePostgres()
	}
	if err := s.dropStaleDerivedTables(); err != nil {
		return err
	}
	if err := s.migrateHeldNames(); err != nil {
		return err
	}
	if _, err := s.db.Exec(schemaDDL); err != nil {
		return fmt.Errorf("creating schema: %w", err)
	}
	for _, t := range createTables {
		if _, err := s.db.Exec(t.ddl); err != nil {
			return fmt.Errorf("creating %s: %w", t.what, err)
		}
	}
	if _, err := s.db.Exec(authzLogTriggersSQLite); err != nil {
		return fmt.Errorf("making the authorization log append-only: %w", err)
	}
	if err := s.addColumns(func(string) bool { return true }); err != nil {
		return err
	}
	// After the additive pass, so a column this drops can never be one that pass just added.
	for _, c := range droppedColumns {
		has, err := s.hasColumn(c.table, c.column)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", c.table, c.column)
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("dropping %s.%s: %w", c.table, c.column, err)
		}
	}
	// After the columns exist, because the rebuild copies every one of them forward.
	if err := s.migrateFrontierRefKey(); err != nil {
		return err
	}
	rebuiltObservations, err := s.migrateObservationFactKey()
	if err != nil {
		return err
	}
	if err := s.migrateAuthoringOwners(); err != nil {
		return err
	}
	if err := s.migrateQueryTestKey(); err != nil {
		return err
	}
	if err := s.migrateEvidenceKey(); err != nil {
		return err
	}
	if err := s.finishMigration(); err != nil {
		return err
	}
	if rebuiltObservations {
		// Later view/trigger migrations can free pages too; reclaim only after all of them.
		if _, err := s.db.Exec(`VACUUM`); err != nil {
			return fmt.Errorf("reclaiming the space the observation rebuild freed: %w", err)
		}
	}
	return nil
}

func (s *Store) finishMigration() error {
	// Identity enforcement belongs to both backends, even during a bulk load.
	if _, err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS authoring_event_source_identity
		ON abom_authoring_event(session_id,source_id) WHERE source_id<>''`); err != nil {
		return err
	}
	// After the column exists: an event names the tree it printed by digest, within its session.
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_authoring_ast_digest
		ON abom_authoring_ast(session_id, digest)`); err != nil {
		return err
	}
	if err := s.reviveWhatLiveEdgesName(); err != nil {
		return err
	}
	if err := s.upgradeSavedViews(); err != nil {
		return err
	}
	// The one index a read-only server cannot wait for CreateIndexes to build.
	if _, err := s.db.Exec(queryRunIndexDDL); err != nil {
		return fmt.Errorf("indexing run identity: %w", err)
	}
	// The observation table's other reader asks by attribute name, which the fact key cannot serve.
	if _, err := s.db.Exec(observationIndexDDL); err != nil {
		return fmt.Errorf("indexing observations by name: %w", err)
	}
	// After the column pass, which gives a session table from before drafts the column it is on.
	if _, err := s.db.Exec(draftSessionIndexDDL); err != nil {
		return fmt.Errorf("indexing drafting sessions: %w", err)
	}
	// After the column pass, which gives a request table from before slugs the column.
	if _, err := s.db.Exec(requestSlugIndexDDL); err != nil {
		return fmt.Errorf("indexing request slugs: %w", err)
	}
	// Every other index, unless a bulk load defers them; rebuilding one that exists costs a lookup.
	if !s.bulkMode {
		if err := s.CreateIndexes(); err != nil {
			return err
		}
	}
	// After the columns, which the views select on.
	if err := s.createViews(); err != nil {
		return err
	}
	// After the views, whose back-fill gives a row's own run a sighting that names no kind.
	if err := s.fillDeclarationKinds(); err != nil {
		return err
	}
	// After the views, which back-fill the sightings this reads.
	if err := s.backfillRunRules(); err != nil {
		return err
	}
	if err := s.backfillRuleTags(); err != nil {
		return err
	}
	// Before seeding, so a binding that only needs renaming still counts as configured and the
	// defaults are not written over it.
	if err := s.migrateSuiteNames(); err != nil {
		return err
	}
	if err := s.seedTierSuites(); err != nil {
		return err
	}
	return s.installChangeFeed()
}

// createViews builds every view, in the order each reads the one before it.
func (s *Store) createViews() error {
	for _, v := range []struct{ what, ddl string }{
		{"the live views", liveViewDDL},
		// Selects on abom_account.scopes, which the column pass may have just added.
		{"the honored scope view", honoredScopeDDL},
		// Reads the property schema columns the column pass may have just added; before the setup
		// view, whose ownership test names it.
		{"the honored property scope view", propertyClauseViewDDL},
		// After both: the edge views read the live ones, and all of them read analysis_mode.
		{"the analysis mode views", analysisModeViewDDL},
		// Reads the live and honored-scope views.
		{"the code scanning setup view", setupClassViewDDL},
	} {
		if _, err := s.db.Exec(v.ddl); err != nil {
			return fmt.Errorf("creating %s: %w", v.what, err)
		}
	}
	return nil
}

// dropStaleDerivedTables removes derived tables that no longer have a consumer.
//
// Columns are normally only added, because dropping one loses data. This table held nothing
// that is not recomputed from the findings themselves, so it is discarded rather than migrated.
func (s *Store) dropStaleDerivedTables() error {
	// Recreated last; until then a table rebuild would refuse a view naming what it renames.
	if _, err := s.db.Exec(`DROP VIEW IF EXISTS abom_setup_class`); err != nil {
		return fmt.Errorf("setting the code scanning setup view aside: %w", err)
	}
	if _, err := s.db.Exec(`DROP VIEW IF EXISTS abom_owned_property_clause_honored`); err != nil {
		return fmt.Errorf("setting the property scope view aside: %w", err)
	}
	// abom_pinning cached findings per rule alongside a denominator, and both were a liability:
	// the denominator related two unconnected quantities, and the cache could fall behind the
	// findings it summarized. Callers now count from abom_finding directly.
	if _, err := s.db.Exec(`DROP TABLE IF EXISTS abom_pinning`); err != nil {
		return fmt.Errorf("dropping abom_pinning: %w", err)
	}
	// abom_owned_org held accounts the operator typed in. A declaration cannot be told apart from
	// a guess, yet it decided which findings were reported as theirs to fix, so those rows are
	// discarded rather than carried into abom_account: they were never verified and there is no
	// way to verify them retroactively.
	if _, err := s.db.Exec(`DROP TABLE IF EXISTS abom_owned_org`); err != nil {
		return fmt.Errorf("dropping abom_owned_org: %w", err)
	}
	return nil
}

// addColumns adds each column in addedColumns whose table keep names and which the table lacks.
func (s *Store) addColumns(keep func(table string) bool) error {
	for _, c := range addedColumns {
		if !keep(c.table) {
			continue
		}
		has, err := s.hasColumn(c.table, c.column)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", c.table, c.column, c.decl)
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("adding %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

// CreateIndexes builds every index. Call once after bulk loading has finished.
func (s *Store) CreateIndexes() error {
	if _, err := s.db.Exec(indexDDL); err != nil {
		return fmt.Errorf("creating indexes: %w", err)
	}
	if err := s.indexClaimOrder(); err != nil {
		return fmt.Errorf("indexing the claim order: %w", err)
	}
	return nil
}

// Optimize updates the query planner's statistics and compacts the file.
//
// VACUUM rewrites the database, so it must run after indexes exist, not before.
func (s *Store) Optimize() error {
	if s.db.postgres {
		if s.db.readOnly || s.db.fence != nil {
			return fmt.Errorf("optimizing requires a writable, unleased primary backend")
		}
		// PostgreSQL VACUUM cannot run in a transaction; it publishes no graph mutation.
		for _, stmt := range []string{"ANALYZE", "VACUUM"} {
			if _, err := s.db.raw.Exec(stmt); err != nil {
				return fmt.Errorf("running %s: %w", stmt, err)
			}
		}
		return nil
	}
	for _, stmt := range []string{"ANALYZE", "VACUUM"} {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("running %s: %w", stmt, err)
		}
	}
	return nil
}

// Close flushes the write-ahead log back into the main database file before closing, so the
// resulting file is self-contained and safe to compress and ship.
func (s *Store) Close() error {
	if s.borrowed {
		return nil
	}
	if s.db.postgres || s.db.readOnly {
		s.renewalMu.Lock()
		renewal := s.renewal
		s.renewalMu.Unlock()
		if renewal != nil {
			_ = renewal.Close()
		}
		return s.db.raw.Close()
	}
	if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		// The checkpoint failure is the one worth reporting; closing is best effort after it.
		_ = s.db.raw.Close()
		return fmt.Errorf("checkpointing wal: %w", err)
	}
	return s.db.raw.Close()
}
