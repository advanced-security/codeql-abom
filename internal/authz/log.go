package authz

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Genesis is the chain value before the first entry.
var Genesis = strings.Repeat("0", 64)

// Entry is one assertion in the log, with the chain value that covers it and everything before it.
type Entry struct {
	Seq           int64           `json:"seq"`
	PredicateType string          `json:"predicateType"`
	Digest        string          `json:"digest"`
	Chain         string          `json:"chain"`
	Envelope      json.RawMessage `json:"envelope"`
	RecordedAt    string          `json:"recordedAt"`
}

// LogReader reads entries after a sequence number, oldest first; a limit of zero reads all.
type LogReader interface {
	Assertions(after int64, limit int) ([]Entry, error)
}

// Ledger is the append-only log. The store implements it; nothing here writes anywhere else.
type Ledger interface {
	LogReader
	// AppendAssertion records an assertion after the head, chaining it with NextChain.
	AppendAssertion(predicateType, digest string, envelope []byte, at time.Time) (Entry, error)
	// Head is the newest entry, and false when the log is empty.
	Head() (Entry, bool, error)
}

// NextChain is the chain value after an assertion: both are 64 hex digits, so concatenating them
// is unambiguous.
func NextChain(prev, digest string) string { return sha256Hex([]byte(prev + digest)) }

// envelope is the envelope e holds, refused when it is not the assertion e names.
func (e Entry) envelope() (Envelope, error) {
	var env Envelope
	if err := json.Unmarshal(e.Envelope, &env); err != nil {
		return Envelope{}, fmt.Errorf("its envelope is not JSON: %w", err)
	}
	if digest, err := env.Digest(); err != nil || digest != e.Digest {
		return Envelope{}, errors.New("its envelope is not the assertion it names")
	}
	return env, nil
}

// verifyAt verifies an entry by its place in the log: the assertion it names, signed by a key not
// retired before the log reached it, as the kind it is logged as. It answers the statement and the
// key that signed it.
func (b Bundle) verifyAt(e Entry) (Statement, string, error) {
	env, err := e.envelope()
	if err != nil {
		return Statement{}, "", err
	}
	st, by, err := b.openLogged(env, e.Seq)
	if err != nil {
		return Statement{}, "", fmt.Errorf("its signature does not verify: %w", err)
	}
	if st.PredicateType != e.PredicateType {
		return Statement{}, "", fmt.Errorf("it is logged as %s and signed as %s", e.PredicateType, st.PredicateType)
	}
	return st, by, nil
}

// checkpointNames reports whether st is a checkpoint naming the head before entry seq, whose chain
// value is prev.
func checkpointNames(st Statement, seq int64, prev string) bool {
	var cp checkpointPredicate
	return st.PredicateType == PredicateCheckpoint && json.Unmarshal(st.Predicate, &cp) == nil &&
		cp.Seq == seq-1 && cp.Chain == prev
}

// walk reads log after entry after, whose chain value is prev, up to page entries at a time, and
// hands visit each entry that sits where its sequence says and chains from the one before. It ends
// at a read that finds nothing more or once visit says done, answering the first entry that failed
// and why; err is a log it could not read.
func walk(log LogReader, after int64, prev string, page int,
	visit func(e Entry, prev string) (done bool, why string)) (failed int64, why string, err error) {
	want := after + 1
	for {
		entries, err := log.Assertions(want-1, page)
		if err != nil || len(entries) == 0 {
			return 0, "", err
		}
		for _, e := range entries {
			switch {
			case e.Seq != want:
				return want, fmt.Sprintf("entry %d is where entry %d should be", e.Seq, want), nil
			case NextChain(prev, e.Digest) != e.Chain:
				return want, "its chain does not follow from the entry before it", nil
			}
			done, why := visit(e, prev)
			if why != "" {
				return want, why, nil
			}
			if done {
				return 0, "", nil
			}
			prev, want = e.Chain, want+1
		}
	}
}

// Report is what verifying a log found.
type Report struct {
	Verified    int      `json:"verified"`
	Checkpoints int      `json:"checkpoints"`
	Head        string   `json:"head"`
	Failure     *Failure `json:"failure,omitempty"`
}

// Failure is the first entry that did not verify. Nothing after it is counted.
type Failure struct {
	Seq int64  `json:"seq"`
	Why string `json:"why"`
}

// verifyPage is how many entries one read takes while the whole log is verified.
const verifyPage = 1000

// VerifyLog walks a log from its first entry, a page at a time: each must be where its sequence
// says, chain from the one before, carry the assertion it names, verify with a key not retired
// before the log reached it and be recorded no earlier than the one before; a checkpoint must name
// the head before it. It stops at the first that does not; an error is a log it could not read.
func VerifyLog(log LogReader, b Bundle) (Report, error) {
	r := Report{Head: Genesis}
	var prevAt time.Time
	failed, why, err := walk(log, 0, Genesis, verifyPage, func(e Entry, prev string) (bool, string) {
		st, _, err := b.verifyAt(e)
		if err != nil {
			return false, err.Error()
		}
		at, err := time.Parse(time.RFC3339Nano, e.RecordedAt)
		switch {
		case err != nil:
			return false, "it records no time it was made"
		case at.Before(prevAt):
			return false, "it is recorded earlier than the entry before it, which ABOM never writes: something else wrote to the log"
		case e.PredicateType == PredicateCheckpoint && !checkpointNames(st, e.Seq, prev):
			return false, "its checkpoint does not name the head before it"
		case e.PredicateType == PredicateCheckpoint:
			r.Checkpoints++
		}
		prevAt, r.Head = at, e.Chain
		r.Verified++
		return false, ""
	})
	if why != "" {
		r.Failure = &Failure{Seq: failed, Why: why}
	}
	return r, err
}
