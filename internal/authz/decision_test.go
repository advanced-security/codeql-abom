package authz

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// logOf reads a log by position, as a copy someone altered would be read, and at most two entries a
// read, as a reader may answer fewer than asked for, so every walk crosses pages.
type logOf []Entry

func (l logOf) Assertions(after int64, limit int) ([]Entry, error) {
	if after < 0 || after >= int64(len(l)) {
		return nil, nil
	}
	end := int(after) + 2
	if limit > 0 {
		end = min(end, int(after)+limit)
	}
	return l[after:min(end, len(l))], nil
}

// memLedger is the store's log without a database: what Point appends, chained the same way.
type memLedger struct{ entries []Entry }

func (m *memLedger) AppendAssertion(predicateType, digest string, envelope []byte, at time.Time) (Entry, error) {
	prev := Genesis
	if n := len(m.entries); n > 0 {
		prev = m.entries[n-1].Chain
	}
	e := Entry{Seq: int64(len(m.entries) + 1), PredicateType: predicateType, Digest: digest,
		Chain: NextChain(prev, digest), Envelope: envelope, RecordedAt: at.UTC().Format(time.RFC3339Nano)}
	m.entries = append(m.entries, e)
	return e, nil
}

func (m *memLedger) Assertions(after int64, limit int) ([]Entry, error) {
	return logOf(m.entries).Assertions(after, limit)
}

func (m *memLedger) Head() (Entry, bool, error) {
	if len(m.entries) == 0 {
		return Entry{}, false, nil
	}
	return m.entries[len(m.entries)-1], true, nil
}

var declare = Request{Operation: OpDeclareScope, Principal: Local("octocat"),
	Subject: "octo", Evidence: map[string]string{"role": "admin"}, Allow: true, Reason: "an owner of octo"}

// decideOn appends r, decided with s, to l at the time given.
func decideOn(t *testing.T, s Signer, l Ledger, at time.Time, r Request) Decision {
	t.Helper()
	d, err := (&Point{Signer: s, Ledger: l, Now: func() time.Time { return at }}).Decide(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// verified is VerifyLog over a log that can always be read.
func verified(t *testing.T, log LogReader, b Bundle) Report {
	t.Helper()
	r, err := VerifyLog(log, b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A permission nobody registered cannot be decided: the registry is the list of what needs one, and
// an operation outside it would be a check with no entry anybody could audit.
func TestOnlyARegisteredOperationIsDecided(t *testing.T) {
	s, _ := signer(t)
	ledger := &memLedger{}
	if _, err := (&Point{Signer: s, Ledger: ledger}).Decide(context.Background(),
		Request{Operation: "abom/never-registered", Allow: true}); err == nil {
		t.Error("an unregistered operation was decided")
	}
	if len(ledger.entries) != 0 {
		t.Errorf("a refused request was logged %d times", len(ledger.entries))
	}
}

// Every decision is signed and logged, a refusal as much as a grant, and opens again from the log
// as the same decision; the zero value is never a decision, so a caller cannot make one up.
func TestEveryDecisionIsSignedLoggedAndOpensAgainFromTheLog(t *testing.T) {
	s, dir := signer(t)
	ledger := &memLedger{}
	allowed := decideOn(t, s, ledger, t0.Add(time.Second), declare)
	refusal := declare
	refusal.Allow, refusal.Reason, refusal.Subject = false, "a member of acme, which supports no declaration", "acme"
	refused := decideOn(t, s, ledger, t0.Add(2*time.Second), refusal)
	if !allowed.Valid() || !allowed.Allowed() || !refused.Valid() || refused.Allowed() {
		t.Errorf("allowed %v/%v, refused %v/%v", allowed.Valid(), allowed.Allowed(), refused.Valid(), refused.Allowed())
	}
	if (Decision{}).Valid() || (Decision{}).Allowed() {
		t.Error("the zero Decision passes for one")
	}
	if allowed.Operation() != OpDeclareScope || allowed.Subject() != "octo" || allowed.Principal() != Local("octocat") {
		t.Errorf("decision = %s %s %+v", allowed.Operation(), allowed.Subject(), allowed.Principal())
	}
	if len(ledger.entries) != 2 || ledger.entries[0].Digest != allowed.Digest() || ledger.entries[1].Digest != refused.Digest() {
		t.Fatalf("logged %+v", ledger.entries)
	}
	opened, err := bundle(t, dir).DecisionOf(ledger.entries[0], ledger, nil)
	if err != nil || opened.Digest() != allowed.Digest() || !opened.Allowed() {
		t.Errorf("reopened %+v, %v", opened, err)
	}
}

// What a decision allows is the operation it decided, as allowed, about what the caller acts on:
// anything else is said, so a gate refuses rather than acting on another decision.
func TestADecisionAllowsOnlyTheOperationItAllowedOnWhatItWasAbout(t *testing.T) {
	s, _ := signer(t)
	ledger := &memLedger{}
	drafts, stop := "POST /api/runs/{id}/drafts", "POST /api/runs/{id}/drafts/stop"
	asked := func(allow bool, route, path string) Decision {
		return decideOn(t, s, ledger, t0, Request{Operation: OpAuthoring, Principal: Local(""), Allow: allow,
			Subject: RouteSubject(route), Evidence: RouteEvidence{Route: route, Path: path}, Reason: "decided"})
	}
	onRun7 := func(d Decision) error {
		if !d.OnRoute(drafts, "7") {
			return errors.New("decided over another run")
		}
		return nil
	}
	for name, c := range map[string]struct {
		d     Decision
		op    string
		check func(Decision) error
		ok    bool
	}{
		"allowed on its run":     {d: asked(true, drafts, "/api/runs/7/drafts"), op: OpAuthoring, check: onRun7, ok: true},
		"allowed on another run": {d: asked(true, drafts, "/api/runs/8/drafts"), op: OpAuthoring, check: onRun7},
		"stopping its run":       {d: asked(true, stop, "/api/runs/7/drafts/stop"), op: OpAuthoring, check: onRun7},
		"refused":                {d: asked(false, drafts, "/api/runs/7/drafts"), op: OpAuthoring, check: onRun7},
		"another operation":      {d: asked(true, drafts, "/api/runs/7/drafts"), op: OpPrune},
		"nothing decided":        {op: OpAuthoring},
		"allowed, unchecked":     {d: asked(true, drafts, "/api/runs/8/drafts"), op: OpAuthoring, ok: true},
	} {
		if err := c.d.Allows(c.op, c.check); (err == nil) != c.ok {
			t.Errorf("%s: Allows = %v", name, err)
		}
	}
}

// A signed checkpoint over the head lands every checkpointEvery assertions, so a log cut short after
// one is detectable by anybody holding it.
func TestACheckpointIsSignedOverTheHeadEveryNAssertions(t *testing.T) {
	s, dir := signer(t)
	ledger := &memLedger{}
	for i := range checkpointEvery + 1 {
		decideOn(t, s, ledger, t0.Add(time.Duration(i)*time.Second), declare)
	}
	var checkpoints []int64
	for _, e := range ledger.entries {
		if e.PredicateType == PredicateCheckpoint {
			checkpoints = append(checkpoints, e.Seq)
		}
	}
	if len(ledger.entries) != checkpointEvery+2 || !slices.Equal(checkpoints, []int64{checkpointEvery + 1}) {
		t.Fatalf("%d entries with checkpoints at %v; want one after the first %d decisions", len(ledger.entries),
			checkpoints, checkpointEvery)
	}
	if r := verified(t, ledger, bundle(t, dir)); r.Failure != nil || r.Verified != checkpointEvery+2 || r.Checkpoints != 1 ||
		r.Head != ledger.entries[checkpointEvery+1].Chain {
		t.Errorf("report = %+v", r)
	}
}

// The log is evidence: an altered entry, two entries swapped or one taken out is found where it
// happened, and nothing after it is counted as verified.
func TestAVerifierFindsTheFirstAlteredReorderedOrMissingEntryAndTrustsNothingAfter(t *testing.T) {
	s, dir := signer(t)
	ledger := &memLedger{}
	for i := range 5 {
		decideOn(t, s, ledger, t0.Add(time.Duration(i)*time.Second), declare)
	}
	b := bundle(t, dir)
	if r := verified(t, ledger, b); r.Failure != nil {
		t.Fatalf("an intact log failed: %+v", r.Failure)
	}
	intact := ledger.entries

	refusal := declare
	refusal.Allow = false
	scratch := &memLedger{}
	decideOn(t, s, scratch, t0, refusal)
	altered := slices.Clone(intact)
	altered[1].Envelope = scratch.entries[0].Envelope
	swapped := slices.Clone(intact)
	swapped[1], swapped[2] = swapped[2], swapped[1]
	missing := append(slices.Clone(intact[:2]), intact[3:]...)
	rechained := slices.Clone(intact)
	rechained[2].Chain = strings.Repeat("0", 64)

	for name, c := range map[string]struct {
		log []Entry
		at  int64
	}{"altered": {altered, 2}, "swapped": {swapped, 2}, "missing": {missing, 3}, "rechained": {rechained, 3}} {
		r := verified(t, logOf(c.log), b)
		if r.Failure == nil || r.Failure.Seq != c.at || r.Verified != int(c.at)-1 || r.Failure.Why == "" {
			t.Errorf("%s: report %+v, want a failure at %d and %d verified", name, r, c.at, c.at-1)
		}
	}
}

// An operation needing a role no ranking knows could be performed by nobody, or, compared as rank
// zero, by anybody signed in; every registered one names a ranked role, and is listed by its name.
func TestEveryRegisteredOperationNeedsARankedRole(t *testing.T) {
	ops := Operations()
	if len(ops) != len(registry) || !slices.IsSortedFunc(ops, func(a, b Operation) int { return strings.Compare(a.Name, b.Name) }) {
		t.Errorf("Operations lists %d of %d, sorted %v", len(ops), len(registry), ops)
	}
	for _, op := range ops {
		if Rank(op.Role) == 0 || !strings.HasPrefix(op.Name, "abom/") || op.Words == "" {
			t.Errorf("%q needs the role %q, which no ranking knows, or says nothing of what it lets you do", op.Name, op.Role)
		}
	}
}

// An operation is permitted to the role it names and every role above it, and to nobody without one.
// One naming a role no ranking knows, as one nobody registered does, is permitted to nobody at all:
// a guard that looked up a name nobody registered must refuse rather than admit every role.
func TestAnOperationPermitsItsRoleAndThoseAboveIt(t *testing.T) {
	op := Operation{Name: "abom/test-permits", Role: RoleOperator}
	unknown := Operation{Name: "abom/test-unknown", Role: "owner"}
	unregistered, ok := Lookup("abom/never-registered")
	for role, want := range map[string]bool{"": false, "owner": false, RoleViewer: false, RoleAnalyst: false,
		RoleOperator: true, RoleAdmin: true} {
		if got := op.Permits(role); got != want {
			t.Errorf("%q: permitted %v, want %v", role, got, want)
		}
		if unknown.Permits(role) || unregistered.Permits(role) || ok {
			t.Errorf("%q is permitted an operation needing a role no ranking knows, or one nobody registered", role)
		}
	}
}

// Asking again and again signs a decision each time, and the log keeps each for good, so whoever asks
// is held to a burst and then a steady allowance of their own, which time restores.
func TestEachPrincipalIsHeldToAnAllowanceOfDecisions(t *testing.T) {
	now := t0
	l := &Limiter{Every: time.Second, Burst: 3, Now: func() time.Time { return now }}
	ada, renamed, bob := SignedIn("ada", "Ada"), SignedIn("ada", "Ada L."), SignedIn("bob", "Bob")
	for i := range 3 {
		if !l.Allow(ada) {
			t.Fatalf("decision %d of a burst of 3 was held back", i+1)
		}
	}
	if l.Allow(renamed) {
		t.Error("a fourth decision at once was allowed, under a name the same person was given")
	}
	if !l.Allow(bob) {
		t.Error("another person was held to the first one's allowance")
	}
	now = now.Add(time.Second)
	if !l.Allow(ada) || l.Allow(ada) {
		t.Error("a second restored other than one decision")
	}
}
