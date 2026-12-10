package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/advanced-security/codeql-abom/internal/authoring"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// RunExecutor carries out a recorded run.
//
// An interface so the server does not depend on the CodeQL plumbing, and so a test can drive the
// handler without one. Nil means this server was started without a runner, which is a thing the
// reader is told rather than a fault.
type RunExecutor interface {
	Run(ctx context.Context, runID int64) error
}

// startRun records, but does not execute, queries over the databases a scope resolves to.
func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	spec, err := s.runPredicate(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var body struct {
		Queries []store.AnalysisQuery `json:"queries"`
		By      string                `json:"by"`
		// Held keeps what the queries report apart from findings; absent takes the suggestion.
		Held *bool `json:"held"`
	}
	if !decodeBody(w, r, &body, "the request body is not the expected JSON") {
		return
	}
	body.By = s.actor(r)
	held := body.Held != nil && *body.Held
	if body.Held == nil && len(body.Queries) > 0 {
		suggested, err := s.Store.SuggestFindings(body.Queries)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		held = !suggested.Findings
	}

	set, err := s.runSet(r.Context(), spec)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(set.Databases)+len(set.Gaps) == 0 {
		// The resolution already worked out why, and repeating it here is what lets a reader see
		// an unanswerable scope rather than an empty run.
		refusal := set.Unresolved
		if refusal == "" {
			refusal = "this scope names no repository"
		}
		writeError(w, http.StatusBadRequest, refusal)
		return
	}

	id, err := s.Store.CreateAnalysisRun(store.AnalysisRequest{
		RequestedBy: body.By,
		// The question a name resolved to, never the name, which another scope can later take.
		Predicate: spec.String(),
		// And the name beside it, as how the run was chosen; runPredicate refused an unknown one.
		ScopeName: r.URL.Query().Get(viewNameParam),
		Mode:      set.Mode,
		Held:      held,
		Queries:   body.Queries,
		Databases: set.Databases,
		Gaps:      set.Gaps,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	run, err := s.Store.AnalysisRun(id)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, run, nil)
}

// runs lists what has been asked for, newest first and without members.
func (s *Server) runs(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.AnalysisRuns()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, map[string]any{"runs": list}, nil)
}

// runResults lists what one member of a run reported, optionally for one query, so a reader can
// pick the results to push back on.
func (s *Server) runResults(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	repository := r.URL.Query().Get("repository")
	if repository == "" {
		writeError(w, http.StatusBadRequest, "results are read one repository at a time; name one")
		return
	}
	if _, err := s.Store.AnalysisRun(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	found, err := s.Store.RunFindings(id, repository, r.URL.Query().Get("query"), runResultsLimit)
	switch {
	case errors.Is(err, store.ErrNoRunMember):
		writeError(w, http.StatusNotFound, err.Error())
		return
	case err != nil:
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, found, nil)
}

// runResultsLimit bounds one member's listing; past it the answer says it was cut short.
const runResultsLimit = 500

// runSuggestion says whether a run of the named query versions should store findings, each named
// as id@version, so a draft shows the setting and its reason before Run.
func (s *Server) runSuggestion(w http.ResponseWriter, r *http.Request) {
	named := r.URL.Query()["query"]
	if len(named) == 0 {
		writeError(w, http.StatusBadRequest, "name each query version as query=id@version")
		return
	}
	queries := make([]store.AnalysisQuery, 0, len(named))
	for _, n := range named {
		at := strings.LastIndex(n, "@")
		if at <= 0 || at == len(n)-1 {
			writeError(w, http.StatusBadRequest,
				fmt.Sprintf("%q names no version; name it as query=id@version", n))
			return
		}
		queries = append(queries, store.AnalysisQuery{QueryID: n[:at], QueryVersion: n[at+1:]})
	}
	suggested, err := s.Store.SuggestFindings(queries)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, suggested, nil)
}

// convertHeld makes findings of what a held run kept: the whole run, one member, or the results
// named in it. Guarded like any write, since every surface reads what it adds.
func (s *Server) convertHeld(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	var body struct {
		Repository string  `json:"repository"`
		Results    []int64 `json:"results"`
		By         string  `json:"by"`
	}
	if !decodeBody(w, r, &body, "the request body is not the expected JSON") {
		return
	}
	if _, err := s.Store.AnalysisRun(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	body.By = s.actor(r)
	converted, err := s.Store.ConvertHeld(id, body.Repository, body.Results, body.By)
	switch {
	case errors.Is(err, store.ErrNoRunMember):
		writeError(w, http.StatusNotFound, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, converted, nil)
}

// findingTrace sends one finding with every evaluation that reported it.
func (s *Server) findingTrace(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "a finding")
	if !ok {
		return
	}
	trace, err := s.Store.FindingTrace(id)
	switch {
	case errors.Is(err, store.ErrNoFinding):
		writeError(w, http.StatusNotFound, err.Error())
		return
	case err != nil:
		writeJSON(w, nil, err)
		return
	}
	writeJSON(w, trace, nil)
}

// run reads one request with every member, which is where a reader sees what it could not cover.
func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	found, err := s.Store.AnalysisRun(id)
	if err != nil {
		// A run that is not there is the reader asking for one that does not exist, not a fault.
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, found, nil)
}

// executeRun carries out a recorded run, answering as soon as it has started.
//
// Detached from the request on purpose: a run over a corpus outlives any reasonable request, and
// the state a reader polls is the run's own. The background context is deliberate for the same
// reason -- canceling because a browser tab closed would stop work somebody asked for.
func (s *Server) executeRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	found, err := s.Store.AnalysisRun(id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if s.Executor == nil {
		writeError(w, http.StatusBadRequest,
			"this server was started without a CodeQL runner, so it can record a run but not carry one out")
		return
	}
	if found.State == store.RunRunning {
		writeError(w, http.StatusBadRequest, "this run is already under way")
		return
	}
	// Analyzing again replaces what the comparison is reading, member by member.
	if s.comparingRun(id) {
		writeError(w, http.StatusConflict,
			"a comparison of this run is reading its results; start it again once that finishes")
		return
	}

	// Workers that install nothing are handed your pack only for a query in it, so only then is what
	// it locks checked; a pack locked since the run was recorded is checked as it is now.
	if s.PackHeld != nil && s.runsYourPack(found.Queries) {
		if err := s.PackHeld(); err != nil {
			if !writeUnheld(w, err) {
				writeError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
	}

	executor := s.Executor
	ctx, cancel := context.WithCancel(context.Background())
	s.holdRun(id, cancel)
	go func() {
		defer s.releaseRun(id)
		if err := executor.Run(ctx, id); err != nil && s.Log != nil {
			fmt.Fprintf(s.Log, "run %d: %v\n", id, err)
		}
	}()
	writeJSON(w, found, nil)
}

// runsYourPack reports whether any of queries is in your pack. One that cannot be looked for is taken
// to be, so the check it guards is made rather than skipped.
func (s *Server) runsYourPack(queries []store.AnalysisQuery) bool {
	if s.QueryDir == "" {
		return false
	}
	for _, q := range queries {
		if _, found, err := authoring.Find(s.QueryDir, q.QueryID); err != nil || found {
			return true
		}
	}
	return false
}

// cancelRun stops a run that is under way.
//
// The executor returns the member in flight to pending and records `canceled`, so what has already
// been analyzed is kept and the rest is left as it was. A run nobody can stop is minutes of
// CodeQL a reader has to wait out or kill the server to escape.
func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	if !s.stopRun(id) {
		// Not an error: a run that finished between the page rendering and the press is the
		// ordinary case, and reporting it as a failure sends a reader looking for a fault.
		writeError(w, http.StatusConflict, "this run is not under way on this server")
		return
	}
	s.run(w, r)
}

// holdRun remembers how to stop a run while it is in flight.
func (s *Server) holdRun(id int64, cancel context.CancelFunc) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if s.running == nil {
		s.running = map[int64]context.CancelFunc{}
	}
	s.running[id] = cancel
}

// releaseRun forgets a run that has stopped, and releases its context either way.
func (s *Server) releaseRun(id int64) {
	s.runsMu.Lock()
	cancel, ok := s.running[id]
	delete(s.running, id)
	s.runsMu.Unlock()
	if ok {
		cancel()
	}
}

// runUnderWay reports whether this process is carrying the run out.
func (s *Server) runUnderWay(id int64) bool {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	_, ok := s.running[id]
	return ok
}

// RunUnderWay reports whether this server is executing the run's current invocation.
func (s *Server) RunUnderWay(id int64) bool { return s.runUnderWay(id) }

// stopRun cancels a run and reports whether there was one to cancel.
//
// Only runs this process started: a run left `running` by a server that died is not one this
// server can stop, and pretending otherwise would report a cancellation that never happened.
func (s *Server) stopRun(id int64) bool {
	s.runsMu.Lock()
	cancel, ok := s.running[id]
	s.runsMu.Unlock()
	if ok {
		cancel()
	}
	return ok
}
