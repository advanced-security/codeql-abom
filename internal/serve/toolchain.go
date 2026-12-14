package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
	"github.com/advanced-security/codeql-abom/internal/toolchain"
)

// Toolchain reports what an authoring session needs and names the CLIs it runs.
type Toolchain interface {
	Checks(ctx context.Context, fresh bool) []toolchain.Check
	SetTool(ctx context.Context, tool, path, by string) error
}

// keyCodeQLFree is the check that no crawl holds CodeQL, which a session needs for its whole length.
const keyCodeQLFree = "codeql-free"

// keySessionsHere is the check that sessions can work where this server runs them.
const keySessionsHere = "sessions-here"

// refusing is sessions that can say why none of them can work, nil where one can.
type refusing interface{ Refusal() error }

// held is why no session waiting can begin now, where the sessions this server runs are refused, and ""
// where they are not: a session waits out a refusal that may clear.
func (s *Server) held() string {
	if r, ok := s.Authoring.(refusing); ok {
		if err := r.Refusal(); err != nil {
			return err.Error()
		}
	}
	return ""
}

// hold says on a, if it is waiting, why it cannot begin now.
func hold(a *store.AuthoringSession, why string) {
	if a.State == store.SessionQueued {
		a.Held = why
	}
}

// crawlHoldingCodeQL names the discovery state that would refuse a session, or "" when none would.
func (s *Server) crawlHoldingCodeQL() string {
	if s.Discovery == nil {
		return ""
	}
	if state := s.Discovery.Status().State; state != supervisor.StatePaused && state != supervisor.StateStopped {
		return state
	}
	return ""
}

// authoringReadiness says whether a session could start, and for each thing it needs, why not.
func (s *Server) authoringReadiness(w http.ResponseWriter, r *http.Request) {
	if s.Toolchain == nil {
		writeJSON(w, map[string]any{"known": false, "ready": false, "checks": []toolchain.Check{}}, nil)
		return
	}
	checks := s.Toolchain.Checks(r.Context(), r.URL.Query().Get("fresh") != "")
	if checks == nil {
		checks = []toolchain.Check{}
	}
	if s.SessionsElsewhere {
		// What a session's Job runs is its image's; what this process runs says nothing about it.
		checks = slices.DeleteFunc(checks, func(c toolchain.Check) bool {
			return c.Key != toolchain.KeyPack && c.Key != toolchain.KeyToken
		})
		if r, ok := s.Authoring.(refusing); ok {
			if err := r.Refusal(); err != nil {
				checks = append(checks, toolchain.Check{Key: keySessionsHere, Name: "Sessions on this cluster",
					State: toolchain.Problem, Reason: err.Error()})
			}
		}
	}
	if s.Discovery != nil && !s.SessionsElsewhere {
		free := toolchain.Check{Key: keyCodeQLFree, Name: "CodeQL free for a session", State: toolchain.Ready}
		if state := s.crawlHoldingCodeQL(); state != "" {
			free.State = toolchain.Problem
			free.Reason = fmt.Sprintf("discovery is %s, and a session holds CodeQL for as long as it works", state)
			free.Remedy = "pause discovery on the Discovery page, then start the session"
		}
		checks = append(checks, free)
	}
	ready := true
	for _, c := range checks {
		ready = ready && c.State == toolchain.Ready
	}
	writeJSON(w, map[string]any{"known": true, "ready": ready, "checks": checks}, nil)
}

// setTool names the executable a tool runs, checked before it is kept.
func (s *Server) setTool(w http.ResponseWriter, r *http.Request) {
	if s.Toolchain == nil {
		writeError(w, http.StatusConflict, "this server cannot change the tools it runs")
		return
	}
	var body struct {
		Path string `json:"path"`
		By   string `json:"by"`
	}
	if !decodeBody(w, r, &body, "the request body is not the expected JSON") {
		return
	}
	body.By = s.actor(r)
	switch err := s.Toolchain.SetTool(r.Context(), r.PathValue("tool"), body.Path, body.By); {
	case errors.Is(err, toolchain.ErrUnusable):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		writeJSON(w, nil, err)
		return
	}
	s.authoringReadiness(w, r)
}
