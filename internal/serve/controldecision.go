package serve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/loopback"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// MaxControlBody bounds a control's body: none sends more than a declaration naming each repository it includes.
const MaxControlBody = 4 << 20
const maxControlBody = MaxControlBody

// recordControl signs and logs the decision about a control before its handler runs, which a control unrecorded never does.
func (s *Server) recordControl(w http.ResponseWriter, r *http.Request, rt route) (authz.Decision, bool) {
	need, known := authz.Lookup(rt.op)
	if !known {
		writeProblem(w, problemUnregistered, rt.pattern+" is not a registered operation, so nothing can decide it")
		return authz.Decision{}, false
	}
	if s.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "there is no store to record the decision in, so nothing was done")
		return authz.Decision{}, false
	}
	evidence := authz.RouteEvidence{Route: rt.pattern, Path: r.URL.Path, Query: r.URL.RawQuery, Host: r.Host}
	request := authz.Request{Operation: rt.op, Principal: principalOf(r), Subject: authz.RouteSubject(rt.pattern)}
	// A signed-in person's role is weighed before the body is read; the local operator holds every role.
	if u, ok := userOf(r.Context()); ok && !need.Permits(u.Role) {
		refused := u.Called() + " holds the " + u.Role + " role, and " + rt.op + " needs " + need.Role
		if !s.mayRefuse(request.Principal) {
			w.Header().Set("Retry-After", strconv.Itoa(int(refusalEvery.Seconds())))
			writeError(w, http.StatusTooManyRequests, refused+"; you were refused often enough that this is not recorded")
			return authz.Decision{}, false
		}
		request.Reason, request.Evidence = refused, evidence
		d, _ := s.Store.Decide(r.Context(), request)
		writeProblem(w, problemRoleTooLow, refused)
		return d, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxControlBody))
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

// Each signed refusal is kept for good, so one person's are bounded to a burst and then one per refusalEvery.
const (
	refusalBurst = 30
	refusalEvery = 2 * time.Second
)

// mayRefuse reports whether one more of p's refusals may be signed.
func (s *Server) mayRefuse(p authz.Principal) bool {
	s.refusalsOnce.Do(func() {
		s.refusals.Every, s.refusals.Burst = refusalEvery, refusalBurst
		// On the clock each refusal is dated by, so a replayed history is limited as it happened.
		if s.refusals.Now == nil {
			s.refusals.Now = s.Store.Now
		}
	})
	return s.refusals.Allow(p)
}

// principalOf is who asked: the person signed in, or without sign-in whoever is at this machine,
// or one reaching it remotely by the name they used.
func principalOf(r *http.Request) authz.Principal {
	if u, ok := userOf(r.Context()); ok {
		return u.Principal()
	}
	if loopback.Is(r.Host) {
		return authz.Local("")
	}
	return authz.Remote(r.Host)
}

// requester is who asked, with the route decision that admitted them where one did.
func requester(r *http.Request) authz.Requester {
	if who, ok := authz.RequesterOf(r.Context()); ok {
		return who
	}
	return authz.Requester{Principal: principalOf(r)}
}

// undecided answers a decision that could not be recorded: for want of a key, or of the log.
func undecided(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, store.ErrNoDecisionKey) {
		writeProblem(w, problemNoDecisionKey, what+": "+store.ErrNoDecisionKey.Error())
		return
	}
	writeProblem(w, problemDecisionUnrecorded, what+": "+internalDetail(err))
}
