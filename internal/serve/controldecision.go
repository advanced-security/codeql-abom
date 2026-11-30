package serve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/loopback"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// maxControlBody bounds a control's body: none sends more than a declaration naming each repository it includes.
const maxControlBody = 4 << 20

// recordControl signs and logs the decision about a control before its handler runs, which a control unrecorded never does.
func (s *Server) recordControl(w http.ResponseWriter, r *http.Request, rt route) (authz.Decision, bool) {
	if _, known := authz.Lookup(rt.op); !known {
		writeProblem(w, problemUnregistered, rt.pattern+" is not a registered operation, so nothing can decide it")
		return authz.Decision{}, false
	}
	if s.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "there is no store to record the decision in, so nothing was done")
		return authz.Decision{}, false
	}
	evidence := authz.RouteEvidence{Route: rt.pattern, Path: r.URL.Path, Query: r.URL.RawQuery, Host: r.Host}
	request := authz.Request{Operation: rt.op, Principal: principalOf(r), Subject: authz.RouteSubject(rt.pattern)}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxControlBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "the request could not be read: "+err.Error())
		return authz.Decision{}, false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	sum := sha256.Sum256(body)
	evidence.Body = hex.EncodeToString(sum[:])
	request.Allow, request.Evidence = true, evidence
	d, err := s.Store.Decide(r.Context(), request)
	if err != nil {
		undecided(w, "the decision to act on this could not be recorded, so nothing was done", err)
		return d, false
	}
	return d, true
}

// principalOf is who asked: whoever is at this machine, or one reaching it remotely by the name they used.
func principalOf(r *http.Request) authz.Principal {
	if loopback.Is(r.Host) {
		return authz.Local("")
	}
	return authz.Remote(r.Host)
}

// actor is who did what a request asks: the GitHub identity this server verified itself, empty when
// it has verified none. A name the request carries is never taken, since anything able to send one
// could claim to be anybody.
func (s *Server) actor(*http.Request) string {
	verified, err := s.Store.Accounts()
	if err != nil {
		return ""
	}
	return verified.Login
}

// undecided answers a decision that could not be recorded: for want of a key, or of the log.
func undecided(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, store.ErrNoDecisionKey) {
		writeProblem(w, problemNoDecisionKey, what+": "+store.ErrNoDecisionKey.Error())
		return
	}
	writeProblem(w, problemDecisionUnrecorded, what+": "+internalDetail(err))
}
