package supervisor

import (
	"time"

	"github.com/advanced-security/codeql-abom/internal/enumerate"
)

// Loop states, as the interface shows them. Stopped and paused differ on purpose: "paused" on a
// loop that never ran reads as an interruption and sends the operator looking for what went wrong.
const (
	StateStopped = "stopped"
	StatePaused  = "paused"
	StatePausing = "pausing"
	StateWorking = "working"
	StateIdle    = "idle"
)

// Problem is something the operator has to fix, paired with how; it matches ghauth's shape.
type Problem struct {
	Reason string `json:"reason"`
	Remedy string `json:"remedy"`
}

// Status is what the loop is doing, for an operator deciding whether to leave it alone.
type Status struct {
	State string `json:"state"`
	// Cycle counts rounds since this process started, so a stuck loop is a number that stops moving.
	Cycle       int    `json:"cycle"`
	CycleStart  string `json:"cycleStart"`
	LastCycleAt string `json:"lastCycleAt"`
	NextWakeAt  string `json:"nextWakeAt"`

	Reclaimed int `json:"reclaimed"`
	Analyzed  int `json:"analyzed"`
	// Skipped counts repositories the ledger already had; without it a re-analysis of a current
	// corpus moves no number and reads as a loop doing nothing.
	Skipped int `json:"skipped"`
	// Reused counts checkouts served from the cache rather than cloned. Not a skip.
	Reused      int `json:"reused"`
	Settled     int `json:"settled"`
	Failed      int `json:"failed"`
	Unavailable int `json:"unavailable"`
	// Nothing counts starting points read in full with nothing to analyze.
	Nothing    int `json:"nothing"`
	Discovered int `json:"discovered"`
	Edges      int `json:"edges"`
	Rechecked  int `json:"rechecked"`
	Drifted    int `json:"drifted"`

	// ReachPending counts dependencies ingested since reach was last measured: non-zero means the
	// screen is behind the graph.
	ReachPending int `json:"reachPending"`
	// ReachThreshold is how many arrivals trigger a recount, the denominator of ReachPending.
	ReachThreshold    int    `json:"reachThreshold"`
	LastRebuildReason string `json:"lastRebuildReason"`
	LastRebuildMillis int64  `json:"lastRebuildMillis"`

	// LastError is the most recent failure; the loop keeps going, so this is the only place it shows.
	LastError   string   `json:"lastError"`
	LastErrorAt string   `json:"lastErrorAt"`
	Problem     *Problem `json:"problem"`

	// Concurrency and WorkDir price Start: it clones repositories and runs CodeQL over each.
	Concurrency int    `json:"concurrency"`
	WorkDir     string `json:"workDir"`
	// ClaimsPerCycle bounds how much work one cycle takes on.
	ClaimsPerCycle int `json:"claimsPerCycle"`
	// MaxDepth tells "complete" from "complete as far as we may look".
	MaxDepth int `json:"maxDepth"`
	// StuckAfter is the loop's attempt ceiling.
	StuckAfter int `json:"stuckAfter"`
	// CodeScanningUnasked says why the crawl asks code scanning for nothing; empty when it asks.
	CodeScanningUnasked string `json:"codeScanningUnasked"`
	// Readings is what is read beside the loop of the repositories listings handed over; absent if nothing.
	Readings *enumerate.ReadingsProgress `json:"readings,omitempty"`
}

// Status returns a copy of the current state.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.status
	if !s.started {
		out.State = StateStopped
	} else if !s.running && out.State == StateWorking {
		// A pause lands between cycles; "working" until then reads as a button that did nothing.
		out.State = StatePausing
	}
	out.Concurrency = s.Options.Concurrency
	out.WorkDir = s.Options.WorkDir
	out.ClaimsPerCycle = s.Options.Limit
	out.ReachThreshold = s.Aggregates.afterEdges()
	out.CodeScanningUnasked = s.Expander.CodeScanningUnasked()
	out.MaxDepth = s.Queue.DepthLimit()
	out.StuckAfter = s.Queue.StuckAfterAttempts()
	if s.Readings != nil {
		progress := s.Readings.Progress()
		out.Readings = &progress
	}
	return out
}

func (s *Supervisor) setState(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.State = state
}

func (s *Supervisor) beginCycle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Cycle++
	s.status.CycleStart = s.timestamp()
	s.status.State = StateWorking
}

func (s *Supervisor) record(apply func(*Status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	apply(&s.status)
	s.status.LastCycleAt = s.timestamp()
}

// fail records a failure and asks for a full interval before retrying, so a persistent error backs off.
func (s *Supervisor) fail(doing string, err error) time.Duration {
	s.mu.Lock()
	s.status.LastError = doing + ": " + err.Error()
	s.status.LastErrorAt = s.timestamp()
	s.mu.Unlock()
	s.logf("FAILED %s: %v", doing, err)
	return s.interval()
}

func (s *Supervisor) timestamp() string { return s.now().UTC().Format(time.RFC3339) }
