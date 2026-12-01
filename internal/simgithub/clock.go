package simgithub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// ClockSegment is a stretch of simulated time: from Wall on, the clock runs from Sim at Accel simulated
// seconds a second. A run's schedule is its segments in order, and it is the run's input beside the
// world: history is fixed by the world, and the schedule decides when each commit lands.
type ClockSegment struct {
	Wall  time.Time `json:"wall"`
	Sim   time.Time `json:"sim"`
	Accel float64   `json:"accel"`
}

// maxAccel bounds the clock at a simulated year an hour.
const maxAccel = 24 * 365

// Now is simulated time, as the schedule runs it.
func (s *Server) Now() time.Time {
	return simAt(s.schedule(), s.wall()).Truncate(time.Second)
}

func (s *Server) wall() time.Time {
	if s.Wall != nil {
		return s.Wall()
	}
	return time.Now()
}

// schedule is the clock's segments, held at its start until a rate is first set.
func (s *Server) schedule() []ClockSegment {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	return s.scheduleLocked()
}

// scheduleLocked is schedule for a caller holding clockMu.
func (s *Server) scheduleLocked() []ClockSegment {
	if len(s.segments) == 0 {
		start := s.StartAt
		if start.IsZero() {
			start = s.World.Profile.Anchor
		}
		return []ClockSegment{{Wall: s.Started, Sim: start}}
	}
	return slices.Clone(s.segments)
}

// simAt is simulated time at a wall time, to the nanosecond.
func simAt(segments []ClockSegment, wall time.Time) time.Time {
	c := segments[0]
	for _, seg := range segments {
		if seg.Wall.After(wall) {
			break
		}
		c = seg
	}
	return c.Sim.Add(time.Duration(float64(wall.Sub(c.Wall)) * c.Accel))
}

// SetAccel runs the clock at accel from now on, continuing from where it stands, and answers the
// schedule. The schedule is read, continued and kept under one lock, so a rate set at the same time
// as another is neither lost nor continued from a schedule that omits it.
func (s *Server) SetAccel(accel float64) []ClockSegment {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	segments := s.scheduleLocked()
	wall := s.wall()
	s.segments = append(segments, ClockSegment{Wall: wall, Sim: simAt(segments, wall), Accel: accel})
	return slices.Clone(s.segments)
}

// clock sets how fast simulated time runs, which is how a stress run sets its load: the world's
// commits land as the clock reaches them.
func (s *Server) clock(w http.ResponseWriter, r *http.Request) {
	var set struct {
		Accel *float64 `json:"accel"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&set); err != nil || set.Accel == nil ||
		*set.Accel < 0 || *set.Accel > maxAccel {
		answer(w, http.StatusBadRequest, fmt.Sprintf("set {\"accel\": n}, simulated seconds a second from 0 to %d", maxAccel))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clock": s.SetAccel(*set.Accel), "now": s.Now()})
}
