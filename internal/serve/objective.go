package serve

import (
	"net/http"

	"github.com/advanced-security/codeql-abom/internal/store"
)

// Objective is what the crawl is trying to achieve and what it has been spending to get there.
type Objective struct {
	// Progress is completeness at every depth, shallowest first.
	Progress []store.DepthProgress `json:"progress"`
	// Working names the depth being worked. HasOutstanding tells a complete closure from work
	// at depth 0.
	Working        int  `json:"working"`
	HasOutstanding bool `json:"hasOutstanding"`
	// MaxDepth is the cap exploration may not pass, so a reader can tell "complete" from
	// "complete as far as we are allowed to look".
	MaxDepth int `json:"maxDepth"`
	// StuckAfter is the attempt ceiling each depth's stuck count was taken against.
	StuckAfter int                `json:"stuckAfter"`
	Recent     []store.CycleSpend `json:"recent"`
	Totals     store.CycleTotal   `json:"totals"`
	// Unobserved counts the commits a reference resolves to whose declarations were recorded
	// before ABOM kept each commit's own, which the crawl analyzes again a claim at a time.
	Unobserved int `json:"unobserved"`
	// Stages is the pending work by the stage that claims it, and what the owned closure does
	// not reach.
	Stages store.QueueStages `json:"stages"`
}

// queue reads the frontier with the attempt ceiling the running loop judges by, so everything that
// counts or marks a stuck row agrees with it.
func (s *Server) queue() store.Frontier {
	opts := store.FrontierOptions{Closure: s.QueueClosure}
	if s.Discovery != nil {
		opts.StuckAfter = s.Discovery.Status().StuckAfter
	}
	return s.Store.Frontier(opts)
}

func (s *Server) objective(w http.ResponseWriter, r *http.Request) {
	out := Objective{Progress: []store.DepthProgress{}, Recent: []store.CycleSpend{}}

	q := s.queue()
	if s.Discovery != nil {
		out.MaxDepth = s.Discovery.Status().MaxDepth
	}
	out.StuckAfter = q.StuckAfterAttempts()
	progress, err := q.Completeness()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	out.Progress = progress
	out.Working, out.HasOutstanding = store.ShallowestIncomplete(progress)
	if out.Stages, err = q.Stages(); err != nil {
		writeJSON(w, nil, err)
		return
	}

	if out.Recent, err = s.Store.RecentCycles(intParam(r, "cycles", 20)); err != nil {
		writeJSON(w, nil, err)
		return
	}
	if out.Totals, err = s.Store.CycleTotals(); err != nil {
		writeJSON(w, nil, err)
		return
	}
	inside, err := q.Inside()
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	reobservation, err := s.Store.ReobserveInside(0, inside)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	out.Unobserved = reobservation.Unobserved
	writeJSON(w, out, nil)
}
