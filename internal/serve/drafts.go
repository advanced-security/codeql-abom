package serve

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/advanced-security/codeql-abom/internal/harness"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// startDraft begins a session drafting a request from results an operator picked out of a run.
// Nothing is filed: the operator files the draft, edits it or discards it.
func (s *Server) startDraft(w http.ResponseWriter, r *http.Request) {
	run, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	if s.Authoring == nil {
		writeError(w, http.StatusBadRequest, "this server has no agent to draft with; start it with "+
			"--custom-ql-dir and a Copilot CLI named by --copilot-cli")
		return
	}
	var body struct {
		QueryID  string                  `json:"queryId"`
		By       string                  `json:"by"`
		Evidence []store.RequestEvidence `json:"evidence"`
	}
	if !decodeBody(w, r, &body, "the request body is not the expected JSON") {
		return
	}
	body.By = s.actor(r)
	if len(body.Evidence) == 0 {
		writeError(w, http.StatusBadRequest, "a draft is written from picked results; pick one")
		return
	}
	for i := range body.Evidence {
		body.Evidence[i].RunID = run
	}
	if err := s.Store.CheckPicked(run, body.QueryID, body.Evidence); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	picked, err := s.picked(run, body.QueryID, body.Evidence)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	if !s.packHeldElsewhere(w) {
		return
	}
	session, err := s.Authoring.Draft(run, body.QueryID, picked, body.By, requester(r).Route)
	switch {
	case errors.Is(err, store.ErrSessionUnderWay):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, session, nil)
}

// picked hands each pick on with where the run found it and what it said there.
func (s *Server) picked(run int64, queryID string, evidence []store.RequestEvidence) ([]harness.Picked, error) {
	out := make([]harness.Picked, 0, len(evidence))
	for _, e := range evidence {
		p := harness.Picked{Repository: e.Repository, Kind: e.Kind}
		if e.Kind == store.RequestFalseAlarm {
			member, err := s.Store.RunFindings(run, e.Repository, queryID, 500)
			if err != nil {
				return nil, err
			}
			for _, f := range member.Findings {
				if (e.FindingRowID != 0 && f.FindingRowID == e.FindingRowID) ||
					(e.HeldResultID != 0 && f.HeldResultID == e.HeldResultID) {
					p.FilePath, p.StartLine, p.Message = f.FilePath, f.StartLine, f.Message
				}
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// runDrafts lists the sessions drafting from a run, each with the newest draft it proposed.
func (s *Server) runDrafts(w http.ResponseWriter, r *http.Request) {
	run, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	drafts, err := s.Store.DraftSessions(run)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	why := s.held()
	for i := range drafts {
		hold(&drafts[i].AuthoringSession, why)
	}
	writeJSON(w, map[string]any{"drafts": drafts}, nil)
}

// stopDraft ends the session drafting from a run.
func (s *Server) stopDraft(w http.ResponseWriter, r *http.Request) {
	run, ok := pathID(w, r, "a run")
	if !ok {
		return
	}
	if s.Authoring == nil || !s.Authoring.StopDraft(run) {
		writeError(w, http.StatusConflict, fmt.Sprintf("no session is drafting from run %d on this server", run))
		return
	}
	s.runDrafts(w, r)
}
