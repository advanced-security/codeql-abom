package simgithub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"sync"
	"time"
)

// Deliveries is how GitHub fails to deliver webhooks: a share it never sends, and how long the rest may
// wait to be. Each delivery's fate is drawn from its id, so a run repeated on the same world and
// schedule loses and holds back the same ones.
type Deliveries struct {
	Lost        float64
	DelayedUpTo time.Duration
}

// relay publishes deliveries on a channel the way smee.io does: each to the streams reading it then,
// so one sent while nobody reads is lost, as one GitHub sends to a dropped channel is, and so is one
// sent while every reader is too far behind to take it.
type relay struct {
	mu      sync.Mutex
	readers map[chan []byte]struct{}
	// outcomes counts deliveries by event and by sent, unheard, dropped or lost; delayed counts those
	// held back by event, whatever became of them.
	outcomes map[[2]string]int64
	delayed  map[string]int64
}

// relayBuffer is how far a reader may fall behind before what it would be sent is dropped.
const relayBuffer = 4096

// relayStream is the channel, read as ABOM's relay reads smee.io.
func (s *Server) relayStream(w http.ResponseWriter, r *http.Request) {
	if s.Relay == "" || r.PathValue("channel") != s.Relay {
		answer(w, http.StatusNotFound, "Not Found")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		answer(w, http.StatusInternalServerError, "streaming is not supported here")
		return
	}
	stream := s.relay.listen(relayBuffer)
	defer s.relay.leave(stream)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "event: ready\ndata: {}\n\n")
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-stream:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// listen adds a reader that may fall buffer deliveries behind.
func (r *relay) listen(buffer int) chan []byte {
	stream := make(chan []byte, buffer)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.readers == nil {
		r.readers = map[chan []byte]struct{}{}
	}
	r.readers[stream] = struct{}{}
	return stream
}

func (r *relay) leave(stream chan []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.readers, stream)
}

func (r *relay) reading() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.readers)
}

// publish sends a delivery of event, signed with the App's webhook secret over its exact body, to
// every stream reading the channel.
func (s *Server) publish(event, delivery string, body []byte) {
	mac := hmac.New(sha256.New, s.WebhookSecret)
	mac.Write(body)
	data, err := json.Marshal(map[string]any{
		"x-github-event": event, "x-github-delivery": delivery, "content-type": "application/json",
		"x-hub-signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil)),
		"body":                json.RawMessage(body), "timestamp": s.wall().UnixMilli(),
	})
	if err != nil {
		return
	}
	if s.Deliveries.Lost > 0 && draw(delivery, "lost") < s.Deliveries.Lost {
		s.relay.mu.Lock()
		defer s.relay.mu.Unlock()
		s.relay.count(event, "lost")
		return
	}
	if wait := time.Duration(draw(delivery, "delay") * float64(s.Deliveries.DelayedUpTo)); wait > 0 {
		s.relay.mu.Lock()
		if s.relay.delayed == nil {
			s.relay.delayed = map[string]int64{}
		}
		s.relay.delayed[event]++
		s.relay.mu.Unlock()
		after := s.after
		if after == nil {
			after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
		}
		after(wait, func() { s.send(event, data) })
		return
	}
	s.send(event, data)
}

// draw is a number in [0, 1) that the delivery's id and purpose alone decide.
func draw(delivery, purpose string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(delivery + "\x00" + purpose))
	return float64(h.Sum64()>>11) / (1 << 53)
}

func (r *relay) count(event, outcome string) {
	if r.outcomes == nil {
		r.outcomes = map[[2]string]int64{}
	}
	r.outcomes[[2]string{event, outcome}]++
}

// send hands a delivery to every stream reading the channel now.
func (s *Server) send(event string, data []byte) {
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	outcome := "unheard"
	for stream := range s.relay.readers {
		select {
		case stream <- data:
			outcome = "sent"
		default:
			if outcome == "unheard" {
				outcome = "dropped"
			}
		}
	}
	s.relay.count(event, outcome)
}
