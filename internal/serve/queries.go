package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/advanced-security/codeql-abom/internal/authoring"
	"github.com/advanced-security/codeql-abom/internal/customql"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// QueryTester runs the query tests in a directory, and says which CodeQL runs them.
//
// An interface so the server does not depend on the CodeQL plumbing. Nil means this server was
// started without a custom query directory, which is a thing the reader is told rather than a
// fault.
type QueryTester interface {
	RunTests(ctx context.Context, tests []string) (runner.TestResult, error)
	Version(ctx context.Context) (string, error)
	// InstallPack installs what the operator's pack depends on wherever it has no lock, and does
	// nothing where it has one.
	InstallPack(ctx context.Context) error
	// ResolveMetadata reads every pair a query declares, as `codeql resolve metadata` does.
	ResolveMetadata(ctx context.Context, queryPath string) (runner.Metadata, error)
}

// codeQL is the CodeQL this server runs, under which alone a query's marks are current. The
// runner asks the CLI once and remembers, so reading it on every listing costs nothing after the
// first.
func (s *Server) codeQL(ctx context.Context) (string, error) {
	if s.Tester == nil {
		return "", nil
	}
	return s.Tester.Version(ctx)
}

// queries answers the catalog: every query version the ledger has run, the version on disk in the
// operator's pack, and the stage somebody put each in.
func (s *Server) queries(w http.ResponseWriter, _ *http.Request) {
	s.writeCatalog(w)
}

// testQuery runs a version's own tests and records what the CLI said.
//
// ABOM never forms the opinion itself: `codeql test run` compiles the query, runs it against a
// database built from the fixture tree and compares the output to the checked-in `.expected`.
// This records that verdict, and `AdvanceQueryStage` is what reads it.
func (s *Server) testQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		QueryID string `json:"queryId"`
		Version string `json:"queryVersion"`
	}
	if !decodeBody(w, r, &body, "the request body is not the expected JSON") {
		return
	}
	switch {
	case s.Tester == nil || s.QueryDir == "":
		writeError(w, http.StatusServiceUnavailable,
			"this server has no query directory, so there are no tests to run; "+
				"start it with --custom-ql-dir")
		return
	case body.QueryID == "" || body.Version == "":
		// Refused rather than recorded against an empty version: a result that belongs to nothing
		// would be found later for a version it never described.
		writeError(w, http.StatusBadRequest, "a test result belongs to a query version")
		return
	}

	q, found, err := authoring.Find(s.QueryDir, body.QueryID)
	switch {
	case err != nil:
		writeJSON(w, nil, err)
		return
	case !found:
		writeError(w, http.StatusNotFound, fmt.Sprintf(
			"%s is not a query in the query directory, so ABOM has no tests to run for it",
			body.QueryID))
		return
	case q.Version != body.Version:
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"%s has changed on disk since this version was listed; reload to test what is there now",
			body.QueryID))
		return
	}
	if _, code, err := s.ownTests(r.Context(), q); err != nil {
		if !writeUnheld(w, err) {
			writeError(w, code, err.Error())
		}
		return
	}
	s.writeCatalog(w)
}

// writeUnheld answers err as the problem it is where it names dependencies your pack locks that the
// workers carrying it out do not hold, reporting whether it did.
func writeUnheld(w http.ResponseWriter, err error) bool {
	var unheld *runner.UnheldError
	if !errors.As(err, &unheld) {
		return false
	}
	writeProblem(w, problemPackUnheld, unheld.Error())
	return true
}

// ownTests runs a query version's own tests and records what the CLI said, answering with the
// status a failure maps to.
func (s *Server) ownTests(ctx context.Context, q authoring.Query) (runner.TestResult, int, error) {
	cli, err := s.codeQL(ctx)
	if err != nil {
		return runner.TestResult{}, http.StatusBadGateway, err
	}
	// The CLI compiles no test in a pack whose dependencies were never installed, so a pack that
	// cannot be installed has no result to record and the reason is the answer.
	if err := s.Tester.InstallPack(ctx); err != nil {
		return runner.TestResult{}, http.StatusBadGateway,
			fmt.Errorf("installing what the query pack depends on: %w", err)
	}
	// Where the tests run in workers that install nothing, what the pack now locks is what they hold.
	if s.PackHeld != nil {
		if err := s.PackHeld(); err != nil {
			return runner.TestResult{}, http.StatusInternalServerError, err
		}
	}
	// The one place the CLI reads a working version before anything runs it, so what it declares
	// is on its catalog row as every resolved version's is.
	md, err := s.Tester.ResolveMetadata(ctx, q.Path)
	if err != nil {
		return runner.TestResult{}, http.StatusBadGateway,
			fmt.Errorf("reading what %s declares: %w", q.ID, err)
	}
	if err := s.Store.RecordQueryMetadata([]store.QueryMetadata{
		{QueryID: q.ID, QueryVersion: q.Version, Pairs: md.Pairs}}); err != nil {
		return runner.TestResult{}, http.StatusInternalServerError, err
	}
	result, err := authoring.RecordTests(ctx, s.Store, s.Tester.RunTests, s.QueryDir, q, cli)
	switch {
	case errors.Is(err, authoring.ErrTestsDidNotRun):
		return runner.TestResult{}, http.StatusBadGateway, err
	case errors.Is(err, authoring.ErrChangedDuringTests):
		return runner.TestResult{}, http.StatusConflict, err
	case err != nil:
		return runner.TestResult{}, http.StatusInternalServerError, err
	}
	return result, http.StatusOK, nil
}

// catalogRow is a catalog entry with the steps its working copy has taken. Every other row carries
// none: ABOM holds no tests for a version that is not on disk in the operator's pack.
type catalogRow struct {
	store.CatalogQuery
	Steps []authoring.Step `json:"steps"`
	// Requests are the query requests about this query id, oldest first.
	Requests []int64 `json:"requests"`
	// ExtendedTestRefusal is what advancing the version to extended-test would be refused with,
	// said before anybody presses it, and empty where it would not be.
	ExtendedTestRefusal string `json:"extendedTestRefusal,omitempty"`
	// ReviewRefusal is the same for review, which a comparison of a run of this version earns.
	ReviewRefusal string `json:"reviewRefusal,omitempty"`
	// MetadataUnread is why the version's declaration is not on the row, said by the server; empty
	// where it is, and on a lane, which declares nothing of its own.
	MetadataUnread string `json:"metadataUnread,omitempty"`
}

func (s *Server) writeCatalog(w http.ResponseWriter) {
	working, steps, err := s.workingCopy()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	catalog, err := s.Store.QueryCatalog(working...)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	requests, err := s.Store.QueryRequests()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	asked := map[string][]int64{}
	for _, r := range requests {
		if r.QueryID != "" {
			asked[r.QueryID] = append(asked[r.QueryID], r.RowID)
		}
	}
	for _, ids := range asked {
		slices.Sort(ids)
	}
	onDisk := map[string]bool{}
	for _, q := range working {
		onDisk[q.QueryID] = true
	}
	// Reading the catalog needs no CodeQL, so one that cannot be named leaves every review refused
	// with that reason rather than the catalog unserved.
	cli, err := s.codeQL(context.Background())
	if err != nil {
		cli = ""
	}
	review, err := s.Store.ReviewRefusals(cli)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	rows := make([]catalogRow, 0, len(catalog))
	for _, q := range catalog {
		row := catalogRow{CatalogQuery: q, Steps: []authoring.Step{}, Requests: []int64{}}
		row.Requests = append(row.Requests, asked[q.QueryID]...)
		row.ReviewRefusal = review.For(q.QueryID, q.QueryVersion)
		switch {
		case s.QueryDir == "":
			row.ExtendedTestRefusal = refusedNoQueryDir
		case q.Working:
			row.Steps = append(row.Steps, steps[q.QueryID+"\x00"+q.QueryVersion]...)
			row.ExtendedTestRefusal = authoring.ExtendedTestRefusal(row.Steps)
		case onDisk[q.QueryID]:
			row.ExtendedTestRefusal = refusedNotCurrent
		default:
			row.ExtendedTestRefusal = refusedNotOnDisk
		}
		rows = append(rows, row)
	}
	s.noteDeclarations(rows)
	writeJSON(w, map[string]any{"queries": rows, "stages": store.Stages()}, nil)
}

// workingQueries is what the operator's pack holds on disk now, which the store cannot read, as
// the files and as the catalog lists them.
func (s *Server) workingQueries() ([]authoring.Query, []store.WorkingQuery, error) {
	if s.QueryDir == "" {
		return nil, nil, nil
	}
	queries, err := authoring.Workspace(s.QueryDir)
	if err != nil {
		return nil, nil, err
	}
	out := make([]store.WorkingQuery, 0, len(queries))
	for _, q := range queries {
		pack, _, _ := runner.PackOf(q.Path)
		out = append(out, store.WorkingQuery{
			QueryID: q.ID, QueryVersion: q.Version, Pack: pack, Kind: q.Kind,
		})
	}
	return queries, out, nil
}

// workingCopy is what the operator's pack holds on disk now, and the steps each query there has
// taken.
func (s *Server) workingCopy() ([]store.WorkingQuery, map[string][]authoring.Step, error) {
	steps := map[string][]authoring.Step{}
	queries, out, err := s.workingQueries()
	if err != nil || len(queries) == 0 {
		return out, steps, err
	}
	printed, err := s.Store.NewestASTs()
	if err != nil {
		return nil, nil, err
	}
	// Reading the catalog needs no CodeQL, so one that cannot be run leaves it served, and the
	// steps then say nothing on record is known to be current.
	cli, err := s.codeQL(context.Background())
	if err != nil {
		cli = ""
	}
	for _, q := range queries {
		tests, err := s.Store.QueryTestsOf(q.ID)
		if err != nil {
			return nil, nil, err
		}
		progress, err := authoring.Progress(s.QueryDir, q,
			authoring.Evidence{CLI: cli, Tests: tests, Printed: printed[q.ID]})
		if err != nil {
			return nil, nil, err
		}
		steps[q.ID+"\x00"+q.Version] = progress
	}
	return out, steps, nil
}

// advanceQuery records that somebody moved a version to a stage.
//
// A write, because readiness is computed and advancement is not. Refusing an unknown stage here
// rather than storing it: a version in a state nothing downstream can read is cheapest to catch
// at the boundary. `test` is refused unless that version's tests are on record and green, and
// `extended-test` unless every step of the version on disk is passing, which is what makes the
// first two rungs of the ladder earned rather than pressed.
func (s *Server) advanceQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		QueryID string `json:"queryId"`
		Version string `json:"queryVersion"`
		Stage   string `json:"stage"`
		By      string `json:"by"`
	}
	if !decodeBody(w, r, &body, "the request body is not the expected JSON") {
		return
	}
	body.By = s.actor(r)
	refusal, err := s.queryVersionRefusal(body.QueryID, body.Version)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if refusal != "" {
		writeError(w, http.StatusBadRequest, refusal)
		return
	}
	if body.Stage == store.StageExtendedTest {
		refusal, err := s.extendedTestRefusal(r.Context(), body.QueryID, body.Version)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		if refusal != "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("advancing %s to %s: %s",
				body.QueryID, store.StageExtendedTest, refusal))
			return
		}
	}
	cli, err := s.codeQL(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if err := s.Store.AdvanceQueryStage(body.QueryID, body.Version, body.Stage, body.By, cli); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The deployed suite is a projection of what is at the deploy stage, so it is rewritten on
	// every advance rather than only on one: taking a query back out has to remove it too.
	if err := s.writeDeployedSuite(); err != nil {
		writeJSON(w, nil, err)
		return
	}
	s.writeCatalog(w)
}

func (s *Server) queryVersionRefusal(id, version string) (string, error) {
	if !customql.ValidQueryID(id) || version == "" {
		return "advancing a query requires a valid query id and a nonempty version", nil
	}
	_, working, err := s.workingQueries()
	if err != nil {
		return "", err
	}
	catalog, err := s.Store.QueryCatalog(working...)
	if err != nil {
		return "", err
	}
	for _, q := range catalog {
		if !q.Lane && q.QueryID == id && q.QueryVersion == version {
			return "", nil
		}
	}
	return fmt.Sprintf("%s@%s is not a query version in the catalog; reload before advancing it",
		id, version), nil
}

// Why a version may not enter extended-test, before its own steps are read. The catalog states
// these on each row and an advance refuses with them, so both say the same thing.
const (
	refusedNoQueryDir = "this server has no query directory, so none of its steps can be shown"
	refusedNotOnDisk  = "it is not in the query directory, so none of its steps can be shown"
	refusedNotCurrent = "only the version on disk has steps to show, and this is not it"
)

// extendedTestRefusal says why a version may not enter extended-test, or is empty when it may.
//
// Here rather than in the store, because the steps are read from files the store cannot see.
func (s *Server) extendedTestRefusal(ctx context.Context, id, version string) (string, error) {
	if s.QueryDir == "" {
		return refusedNoQueryDir, nil
	}
	q, found, err := authoring.Find(s.QueryDir, id)
	switch {
	case err != nil:
		return "", err
	case !found:
		return refusedNotOnDisk, nil
	case q.Version != version:
		return refusedNotCurrent, nil
	}
	tests, err := s.Store.QueryTestsOf(id)
	if err != nil {
		return "", err
	}
	printed, err := s.Store.NewestASTs()
	if err != nil {
		return "", err
	}
	cli, err := s.codeQL(ctx)
	if err != nil {
		return "", err
	}
	steps, err := authoring.Progress(s.QueryDir, q,
		authoring.Evidence{CLI: cli, Tests: tests, Printed: printed[id]})
	if err != nil {
		return "", err
	}
	return authoring.ExtendedTestRefusal(steps), nil
}

// writeDeployedSuite rewrites the suite a tier binds from the query ids at the deploy stage.
//
// Does nothing when no query directory is configured: there is no pack to hold a suite, and
// deploying is then a stage somebody recorded rather than a thing that runs.
func (s *Server) writeDeployedSuite() error {
	dir := runner.CustomPackRoot()
	if dir == "" {
		return nil
	}
	deployed, err := s.Store.DeployedQueryIDs()
	if err != nil {
		return err
	}
	return customql.WriteDeployed(dir, deployed)
}
