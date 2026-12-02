package authz

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Operation is one entry in the guard registry: a thing that needs a permission, who may be given
// it, and what it lets someone do, in the words the interface shows.
type Operation struct {
	Name  string
	Role  string
	Words string
}

// The operations the registry knows.
const (
	OpDeclareScope     = "abom/declare-scope"
	OpDiscoveryControl = "abom/discovery-control"
	OpVerifyIdentity   = "abom/verify-identity"
	OpLockVerify       = "abom/lock-verify"
	OpEnableScanning   = "abom/enable-code-scanning"
	OpConfigure        = "abom/configure"
	OpPolicy           = "abom/policy"
	OpQueryLifecycle   = "abom/query-lifecycle"
	OpQueryTest        = "abom/query-test"
	OpQueryRequest     = "abom/query-request"
	OpAuthoring        = "abom/authoring"
	OpRequestedRun     = "abom/requested-run"
	OpSavedView        = "abom/saved-view"
	OpPrune            = "abom/prune"
	OpSubmitSnapshot   = "abom/submit-snapshot"
	OpExportQuery      = "abom/export-query"
)

// The roles an operation can require, least to most.
const (
	RoleViewer   = "viewer"
	RoleAnalyst  = "analyst"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

// Rank orders roles; a role nobody granted is below them all.
func Rank(role string) int {
	return slices.Index([]string{RoleViewer, RoleAnalyst, RoleOperator, RoleAdmin}, role) + 1
}

// Highest is the highest-ranked of roles, and empty when none is a role.
func Highest(roles ...string) string {
	best := ""
	for _, r := range roles {
		if Rank(r) > Rank(best) {
			best = r
		}
	}
	return best
}

// Permits reports whether role is enough to perform op. One needing a role no ranking knows, as one
// nobody registered does, is permitted to nobody.
func (op Operation) Permits(role string) bool {
	return Rank(op.Role) > 0 && Rank(role) >= Rank(op.Role)
}

// registry is every operation a decision can be made about, by name.
var registry = map[string]Operation{
	OpDeclareScope:     {Role: RoleOperator, Words: "Declare the accounts ABOM covers"},
	OpDiscoveryControl: {Role: RoleOperator, Words: "Start, pause and steer discovery"},
	OpVerifyIdentity:   {Role: RoleOperator, Words: "Check who you are on GitHub"},
	OpLockVerify:       {Role: RoleOperator, Words: "Verify a repository's lock file"},
	OpEnableScanning:   {Role: RoleOperator, Words: "Turn on code scanning"},
	OpConfigure:        {Role: RoleAdmin, Words: "Change how ABOM is configured"},
	OpPolicy:           {Role: RoleOperator, Words: "Write policies and waivers"},
	OpQueryLifecycle:   {Role: RoleOperator, Words: "Advance a query through its stages"},
	OpQueryTest:        {Role: RoleAnalyst, Words: "Run a query's tests"},
	OpQueryRequest:     {Role: RoleAnalyst, Words: "File and edit query requests"},
	OpAuthoring:        {Role: RoleAnalyst, Words: "Run query authoring sessions"},
	OpRequestedRun:     {Role: RoleAnalyst, Words: "Run queries over chosen repositories"},
	OpSavedView:        {Role: RoleViewer, Words: "Save named views"},
	OpPrune:            {Role: RoleOperator, Words: "Remove what the declared scope no longer reaches"},
	OpSubmitSnapshot:   {Role: RoleOperator, Words: "Submit dependency snapshots"},
	OpExportQuery:      {Role: RoleOperator, Words: "Export a query as a pull request"},
}

// Operations lists the registry, by name.
func Operations() []Operation {
	out := make([]Operation, 0, len(registry))
	for _, name := range slices.Sorted(maps.Keys(registry)) {
		op, _ := Lookup(name)
		out = append(out, op)
	}
	return out
}

// Lookup reads one operation from the registry. One it does not hold permits nobody.
func Lookup(name string) (Operation, bool) {
	op, ok := registry[name]
	op.Name = name
	return op, ok
}

// The kinds of principal a decision is made for: whoever reaches ABOM without signing in, or a person
// signed in through a provider.
const (
	principalOperator = "operator"
	principalUser     = "user"
)

// Principal is who asked. ID never changes for one person; Name is what they were called when they
// asked, kept as evidence and for reading, and absent where the ID is already a name.
type Principal struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Called is how a reader knows the principal: by name where one was given.
func (p Principal) Called() string { return cmp.Or(p.Name, p.ID) }

// Requester is who asked for the request a handler serves, and the digest of the decision that
// admitted it, so a decision the handler then makes about its content names the same person and
// cites the one before it. Empty from anywhere no route decision is made.
type Requester struct {
	Principal Principal
	Route     string
}

type requesterKey struct{}

// WithRequester carries who asked into what serves the request.
func WithRequester(ctx context.Context, r Requester) context.Context {
	return context.WithValue(ctx, requesterKey{}, r)
}

// RequesterOf is who asked, if a route decision said so.
func RequesterOf(ctx context.Context) (Requester, bool) {
	r, ok := ctx.Value(requesterKey{}).(Requester)
	return r, ok
}

// The principals a decision names, and the subjects it is about. Their text is signed into the log,
// so it changes here or nowhere.

// SignedIn is a person signed in, by the identifier their provider keeps for them and the name it
// gave when they signed in.
func SignedIn(id, name string) Principal { return Principal{Kind: principalUser, ID: id, Name: name} }

// Local is whoever reaches this process without signing in: the interface on loopback, or, with
// channel, another way in such as the command line.
func Local(channel string) Principal {
	id := "local operator"
	if channel != "" {
		id += " (" + channel + ")"
	}
	return Principal{Kind: principalOperator, ID: id}
}

// Remote is whoever reaches this process without signing in through a host it allows.
func Remote(host string) Principal {
	return Principal{Kind: principalOperator, ID: "operator via " + host}
}

func RouteSubject(pattern string) string         { return "abom/route:" + pattern }
func ExportSubject(query, version string) string { return "abom/export:" + query + "@" + version }
func CommandSubject(name string) string          { return "abom/command:" + name }
func ScopeSubject(declarationDigest string) string {
	return "abom/owned-scope@sha256:" + declarationDigest
}

// RouteEvidence is what a route decision is decided over: the request as the boundary admitted it.
type RouteEvidence struct {
	Route string `json:"route"`
	Path  string `json:"path"`
	Query string `json:"query,omitempty"`
	Host  string `json:"host"`
	// Body is the SHA-256 of exactly what was sent, so the log binds the request, not its route.
	Body string `json:"body"`
}

// Verdicts.
const (
	VerdictAllow  = "allow"
	VerdictRefuse = "refuse"
)

// Request is what a decision is asked about; the caller evaluates the guard and says the verdict.
type Request struct {
	Operation string
	Principal Principal
	Subject   string
	// Evidence is what the verdict was reached from, recorded in the decision with its digest.
	Evidence any
	Allow    bool
	Reason   string
}

type decisionPredicate struct {
	Operation      string          `json:"operation"`
	Principal      Principal       `json:"principal"`
	Subject        string          `json:"subject"`
	Evidence       json.RawMessage `json:"evidence"`
	EvidenceDigest string          `json:"evidenceDigest"`
	Verdict        string          `json:"verdict"`
	Reason         string          `json:"reason"`
	IssuedAt       string          `json:"issuedAt"`
}

// Decision is a signed verdict. Its fields are this package's alone: one comes only from the
// decision point or from verifying a logged entry, so a guarded write that takes a Decision cannot be
// handed one nobody decided. The zero value is never valid.
type Decision struct {
	digest string
	p      decisionPredicate
}

func (d Decision) Valid() bool               { return d.digest != "" }
func (d Decision) Allowed() bool             { return d.Valid() && d.p.Verdict == VerdictAllow }
func (d Decision) Operation() string         { return d.p.Operation }
func (d Decision) Principal() Principal      { return d.p.Principal }
func (d Decision) Subject() string           { return d.p.Subject }
func (d Decision) Reason() string            { return d.p.Reason }
func (d Decision) Digest() string            { return d.digest }
func (d Decision) Evidence() json.RawMessage { return d.p.Evidence }
func (d Decision) IssuedAt() string          { return d.p.IssuedAt }

// Allows says why d does not allow op, or nil when it does; check, when given, says why what d was
// decided about is not what the caller is about to act on.
func (d Decision) Allows(op string, check func(Decision) error) error {
	switch {
	case !d.Valid():
		return errors.New("nothing was decided")
	case d.p.Operation != op:
		return fmt.Errorf("it decided %s, not %s", d.p.Operation, op)
	case d.p.Verdict != VerdictAllow:
		return fmt.Errorf("it refused: %s", d.p.Reason)
	case check != nil:
		return check(d)
	}
	return nil
}

// OnRoute reports whether d was decided over pattern for the request whose path fills pattern's
// wildcards with values, in order.
func (d Decision) OnRoute(pattern string, values ...string) bool {
	var asked RouteEvidence
	if d.p.Subject != RouteSubject(pattern) || json.Unmarshal(d.p.Evidence, &asked) != nil || asked.Route != pattern {
		return false
	}
	_, path, _ := strings.Cut(pattern, " ")
	segments := strings.Split(path, "/")
	for i, s := range segments {
		if strings.HasPrefix(s, "{") && len(values) > 0 {
			segments[i], values = values[0], values[1:]
		}
	}
	return asked.Path == strings.Join(segments, "/")
}

// DecisionOf verifies a log entry as the decision it holds, by its place in the log rather than the
// time its row records. One a retired key signed is honored only once the chain from it, read from
// log, reaches a checkpoint by a key still deciding; pins remembers what that has been shown for.
func (b Bundle) DecisionOf(e Entry, log LogReader, pins *Pins) (Decision, error) {
	st, by, err := b.verifyAt(e)
	if err != nil {
		return Decision{}, fmt.Errorf("authz: entry %d: %w", e.Seq, err)
	}
	if b.retired(by) {
		if err := pins.vouch(b, e, log); err != nil {
			return Decision{}, err
		}
	}
	if st.PredicateType != PredicateDecision {
		return Decision{}, fmt.Errorf("authz: %s is not a decision", st.PredicateType)
	}
	var p decisionPredicate
	if err := json.Unmarshal(st.Predicate, &p); err != nil {
		return Decision{}, fmt.Errorf("authz: reading a decision: %w", err)
	}
	return Decision{digest: e.Digest, p: p}, nil
}

// Claim is what a logged decision says it decided, read without verifying it.
type Claim struct {
	Operation string
	Verdict   string
}

// ClaimOf reads what a logged envelope says it decided, without verifying its signature. An index
// built from it may narrow what is honored, never widen it: whatever acts on a decision verifies it.
func ClaimOf(envelope []byte) (Claim, error) {
	var env Envelope
	if err := json.Unmarshal(envelope, &env); err != nil {
		return Claim{}, fmt.Errorf("authz: not an envelope: %w", err)
	}
	st, err := env.Unverified()
	if err != nil {
		return Claim{}, err
	}
	p, err := Predicate[decisionPredicate](st, PredicateDecision)
	if err != nil {
		return Claim{}, err
	}
	return Claim{Operation: p.Operation, Verdict: p.Verdict}, nil
}

// checkpointEvery is how many assertions a checkpoint covers.
const checkpointEvery = 100

// Point is the decision point: it signs what was decided and appends it to the log.
type Point struct {
	Signer Signer
	Ledger Ledger
	// Keys is the directory whose trust bundle names Signer. Once that bundle retires Signer, as a
	// rotation by another process does, Point signs nothing more; empty checks nothing.
	Keys string
	Now  func() time.Time
}

func (p *Point) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Decide signs a verdict on a registered operation. A refusal is signed and logged as a grant is:
// what was refused is as much part of the record as what was allowed.
func (p *Point) Decide(ctx context.Context, r Request) (Decision, error) {
	if _, ok := Lookup(r.Operation); !ok {
		return Decision{}, fmt.Errorf("authz: %q is not a registered operation", r.Operation)
	}
	evidence, err := json.Marshal(r.Evidence)
	if err != nil {
		return Decision{}, fmt.Errorf("authz: encoding the evidence for %s: %w", r.Operation, err)
	}
	now := p.now()
	pred := decisionPredicate{Operation: r.Operation, Principal: r.Principal, Subject: r.Subject,
		Evidence: evidence, EvidenceDigest: sha256Hex(evidence), Verdict: VerdictRefuse, Reason: r.Reason,
		IssuedAt: now.Format(time.RFC3339Nano)}
	if r.Allow {
		pred.Verdict = VerdictAllow
	}
	body, err := json.Marshal(pred)
	if err != nil {
		return Decision{}, err
	}
	_, digest, err := p.assert(ctx, Statement{
		Subject:       []Subject{{Name: r.Subject, Digest: map[string]string{"sha256": pred.EvidenceDigest}}},
		PredicateType: PredicateDecision, Predicate: body}, now)
	if err != nil {
		return Decision{}, err
	}
	return Decision{digest: digest, p: pred}, nil
}

type checkpointPredicate struct {
	Seq      int64  `json:"seq"`
	Chain    string `json:"chain"`
	IssuedAt string `json:"issuedAt"`
}

// assert signs a statement and logs it, checkpointing the head when the cadence says so.
func (p *Point) assert(ctx context.Context, st Statement, now time.Time) (Envelope, string, error) {
	env, err := SealBy(ctx, st, p.Signer)
	if err != nil {
		return Envelope{}, "", err
	}
	digest, err := env.Digest()
	if err != nil {
		return Envelope{}, "", err
	}
	body, err := json.Marshal(env)
	if err != nil {
		return Envelope{}, "", err
	}
	// Checked last before appending: an entry a retired key signs past the head it retired at fails
	// the log for good.
	if err := p.deciding(); err != nil {
		return Envelope{}, "", err
	}
	entry, err := p.Ledger.AppendAssertion(st.PredicateType, digest, body, now)
	if err != nil {
		return Envelope{}, "", fmt.Errorf("authz: logging an assertion: %w", err)
	}
	// By sequence rather than a counter, so the cadence survives a restart; every+1 because each
	// checkpoint takes a sequence number of its own.
	if st.PredicateType != PredicateCheckpoint && entry.Seq%(checkpointEvery+1) == checkpointEvery {
		if err := p.checkpoint(ctx, entry, now); err != nil {
			return Envelope{}, "", err
		}
	}
	return env, digest, nil
}

// deciding refuses to sign once the bundle in Keys no longer has Signer deciding.
func (p *Point) deciding() error {
	if p.Keys == "" {
		return nil
	}
	b, err := ReadBundle(p.Keys)
	if err != nil {
		return fmt.Errorf("authz: reading whether %s still decides: %w", p.Signer.KeyID(), err)
	}
	if b.retired(p.Signer.KeyID()) {
		return fmt.Errorf("authz: %s no longer decides: %s retired it, so nothing more is signed with it",
			p.Signer.KeyID(), BundleFile)
	}
	return nil
}

// Sign signs any statement with the decision key and logs it, as a grant is.
func (p *Point) Sign(ctx context.Context, st Statement) (Envelope, string, error) {
	return p.assert(ctx, st, p.now())
}

// Checkpoint signs the log's head now, as a server does when it stops.
func (p *Point) Checkpoint(ctx context.Context) error {
	head, ok, err := p.Ledger.Head()
	if err != nil || !ok || head.PredicateType == PredicateCheckpoint {
		return err
	}
	return p.checkpoint(ctx, head, p.now())
}

func (p *Point) checkpoint(ctx context.Context, head Entry, now time.Time) error {
	body, err := json.Marshal(checkpointPredicate{Seq: head.Seq, Chain: head.Chain, IssuedAt: now.Format(time.RFC3339Nano)})
	if err != nil {
		return err
	}
	_, _, err = p.assert(ctx, Statement{
		Subject:       []Subject{{Name: "abom_authz_log", Digest: map[string]string{"sha256": head.Chain}}},
		PredicateType: PredicateCheckpoint, Predicate: body}, now)
	return err
}

// Limiter bounds the decisions each principal may have signed: a burst, then one per Every. The log
// is append-only and signing may spend a quota, so nobody asking repeatedly may grow either for good.
type Limiter struct {
	Every time.Duration
	Burst int
	Now   func() time.Time

	mu sync.Mutex
	// next is when each principal's allowance is next whole; one whole is forgotten.
	next map[Principal]time.Time
}

// Allow reports whether p may have one more decision signed now, and counts it if so.
func (l *Limiter) Allow(p Principal) bool {
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.next == nil {
		l.next = map[Principal]time.Time{}
	}
	who := Principal{Kind: p.Kind, ID: p.ID}
	whole := l.next[who]
	if whole.Before(now) {
		whole = now
	}
	if whole.Sub(now) > time.Duration(l.Burst-1)*l.Every {
		return false
	}
	l.next[who] = whole.Add(l.Every)
	for q, t := range l.next {
		if !t.After(now) {
			delete(l.next, q)
		}
	}
	return true
}
