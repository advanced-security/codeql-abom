package demo

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/demo/demotest"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// madeAt is when the manifest says ws was made, which bounds the history a check reads.
func madeAt(t *testing.T, ws Workspace) time.Time {
	t.Helper()
	made, err := time.Parse(time.RFC3339, ws.Manifest.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func TestAHistoryOfOnlyItsPeopleContradictsItselfNowhere(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	problems, err := Check(t.Context(), ws, madeAt(t, ws))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// A Demo made from the recorded scenario contradicts itself nowhere: demo init refuses one that does.
func TestADemoMadeFromItsScenarioIsConsistent(t *testing.T) {
	ws := initializedFrom(t, corpusSources)
	requests, err := ws.Store.QueryRequests()
	if err != nil || len(requests) == 0 {
		t.Fatalf("the Demo holds %d requests (%v), so its history was not replayed", len(requests), err)
	}
	problems, err := Check(t.Context(), ws, madeAt(t, ws))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// Each mistake a hand-written history makes.
func TestTheCheckNamesWhatAContrivedHistoryGetsWrong(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	repo, _ := ws.Manifest.Has("acme-corp/payments")
	request, err := ws.Store.SaveQueryRequest(store.QueryRequest{Title: "Contrived", Description: "contrived",
		Kind: "missed", QueryID: "acme/contrived", TargetSource: store.TargetOperator, RequestedBy: "operator",
		Compliant: "runs-on: ubuntu-latest", NonCompliant: "runs-on: self-hosted", Examples: []store.RequestExample{{
			Side: "non-compliant", Text: "runs-on: self-hosted",
			URL:        "https://github.com/acme-corp/payments/blob/main/.github/workflows/ci.yml#L900-L905",
			Repository: repo.Name, Path: ".github/workflows/ci.yml", Ref: "main", Commit: repo.Commit,
			StartLine: 900, EndLine: 905}, {Side: "compliant", Text: "runs-on: ubuntu-latest"}}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := ws.Store.StartAuthoringSession(request, "operator", "claude-opus-5")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Store.RecordAuthoringEvent(store.AuthoringEvent{SessionID: session, Hook: "session-start",
		Tool: "session", Decision: "noted", At: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	if err := ws.Store.EndAuthoringSession(session, store.SessionFinished, "done"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Store.RecordQueryTest(store.QueryTest{QueryID: "acme/contrived", QueryVersion: "v1",
		CLIVersion: "2.27.2", Passed: true, Total: 1, RanAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
		t.Fatal(err)
	}
	point, err := ws.Store.DecisionPoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	analyst := ws.Manifest.Personas[0]
	if analyst.Role != authz.RoleAnalyst {
		t.Fatalf("the first persona is %+v, want the analyst", analyst)
	}
	for _, r := range []authz.Request{
		{Operation: authz.OpQueryLifecycle, Principal: analyst.Principal(), Subject: "acme/contrived", Allow: true},
		{Operation: authz.OpQueryRequest, Principal: authz.SignedIn("https://elsewhere.invalid#mallory", "Mallory"),
			Subject: "acme/contrived", Allow: true},
	} {
		if _, err := point.Decide(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}

	problems, err := Check(t.Context(), ws, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ rule, about string }{
		{RuleAttribution, `filed by "operator"`},
		{RuleAttribution, `started by "operator"`},
		{RuleAttribution, "Mallory"},
		{RuleDecision, "allowed " + analyst.Username},
		{RuleReference, "lines 900 to 905"},
		{RuleSession, "no model, model calls or tokens"},
		{RuleTimeline, "session-start session event"},
		{RuleSession, "before any test of acme/contrived failed"},
		{RuleSession, "before any tree"},
		{RuleToolchain, `CodeQL "2.27.2"`},
	} {
		found := false
		for _, p := range problems {
			found = found || (p.Rule == want.rule && strings.Contains(p.String(), want.about))
		}
		if !found {
			t.Errorf("no %s problem names %q; the check found:\n%s", want.rule, want.about, listed(problems))
		}
	}
}

func listed(problems []Problem) string {
	lines := make([]string, len(problems))
	for i, p := range problems {
		lines[i] = "  " + p.String()
	}
	return strings.Join(lines, "\n")
}

// requested files a request for queryID as the Demo's analyst, whose history a check then reads.
func requested(t *testing.T, ws Workspace, queryID string) {
	t.Helper()
	if _, err := ws.Store.SaveQueryRequest(store.QueryRequest{Title: queryID, Description: queryID,
		Kind: store.RequestMissed, QueryID: queryID, TargetSource: store.TargetOperator,
		RequestedBy: ws.Manifest.Personas[0].Username, Compliant: "a", NonCompliant: "b"}); err != nil {
		t.Fatal(err)
	}
}

// tested records a test of version v of acme/q over fixtures, failing on a mark unless it passed.
func tested(t *testing.T, ws Workspace, v string, passed bool, fixtures string, marked map[string]string, at time.Time) {
	t.Helper()
	q := store.QueryTest{QueryID: "acme/q", QueryVersion: v, CLIVersion: ws.Manifest.CodeQL, Passed: passed, Total: 1,
		RanAt: at.UTC().Format(time.RFC3339Nano), FixturesDigest: fixtures, TestDigest: fixtures + v,
		MarkedFixtures: marked}
	none, one := int64(0), int64(1)
	if passed {
		q.Missing, q.Unexpected = &none, &none
	} else {
		q.Failed, q.FailureStage, q.Missing, q.Unexpected, q.Detail = 1, "RESULT", &one, &none, "missing a result"
	}
	if err := ws.Store.RecordQueryTest(q); err != nil {
		t.Fatal(err)
	}
}

// printed records a tree of acme/q's fixtures that ABOM printed for by, outside any session.
func printed(t *testing.T, ws Workspace, by, cli, fixtures string, at time.Time) {
	t.Helper()
	if _, err := ws.Store.RecordAuthoringAST(store.AuthoringAST{PrintedBy: by, QueryID: "acme/q",
		PrintedAt: at.UTC().Format(time.RFC3339Nano), Query: "PrintAST", Database: "q.testproj",
		CLIVersion: cli, TestDigest: fixtures, Body: "tree"}); err != nil {
		t.Fatal(err)
	}
}

func checked(t *testing.T, ws Workspace) []Problem {
	t.Helper()
	problems, err := Check(t.Context(), ws, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return problems
}

func naming(problems []Problem, rule, about string) bool {
	return slices.ContainsFunc(problems, func(p Problem) bool {
		return p.Rule == rule && strings.Contains(p.String(), about)
	})
}

// A tree printed through ABOM rather than a session is evidence a test may follow, made by someone, under a CodeQL.
func TestATreePrintedOutsideASessionIsCheckedAsEvidenceAndForWhoAndWhatPrintedIt(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	tested(t, ws, "v1", false, "f", map[string]string{"A.yml": "1"}, start)
	printed(t, ws, "mallory", "2.27.2", "f", start.Add(time.Minute))
	tested(t, ws, "v2", true, "f", map[string]string{"A.yml": "1"}, start.Add(2*time.Minute))
	problems := checked(t, ws)
	if naming(problems, RuleSession, "before any tree") {
		t.Errorf("a pass after a printed tree reads as before any tree:\n%s", listed(problems))
	}
	if !naming(problems, RuleAttribution, `printed a tree by "mallory"`) || !naming(problems, RuleToolchain, `"2.27.2"`) {
		t.Errorf("a tree mallory printed under CodeQL 2.27.2 went unremarked:\n%s", listed(problems))
	}
}

// Only a failure over the fixtures a pass ran on shows those fixtures could catch a wrong query.
func TestAFailureOverOtherFixturesDoesNotShowAPassFailedFirst(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	tested(t, ws, "v1", false, "a", map[string]string{"A.yml": "1"}, start)
	printed(t, ws, ws.Manifest.Personas[0].Username, ws.Manifest.CodeQL, "b", start.Add(time.Minute))
	tested(t, ws, "v2", true, "b", map[string]string{"B.yml": "2"}, start.Add(2*time.Minute))
	if problems := checked(t, ws); !naming(problems, RuleSession, "before any test of acme/q failed") {
		t.Errorf("a pass over fixtures B counted a failure over fixtures A as failing first:\n%s", listed(problems))
	}
}

// An advance is part of the history whether or not anything has analyzed the version since.
func TestAnAdvanceOfAVersionNeverAnalyzedIsChecked(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	tested(t, ws, "v1", false, "f", map[string]string{"A.yml": "1"}, start)
	tested(t, ws, "v2", true, "f", map[string]string{"A.yml": "1"}, start.Add(time.Minute))
	if err := ws.Store.AdvanceQueryStage("acme/q", "v2", store.StageTest, "mallory", ws.Manifest.CodeQL); err != nil {
		t.Fatal(err)
	}
	if problems := checked(t, ws); !naming(problems, RuleAttribution, `advanced to test by "mallory"`) {
		t.Errorf("an advance by mallory went unread:\n%s", listed(problems))
	}
}

// The store keeps a version's newest result, so a pass after an advance may have replaced the one it relied on.
func TestAPassRecordedAgainAfterAnAdvanceIsNotReadAsTheAdvanceComingFirst(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	tested(t, ws, "v1", false, "f", map[string]string{"A.yml": "1"}, start)
	tested(t, ws, "v2", true, "f", map[string]string{"A.yml": "1"}, start.Add(time.Minute))
	if err := ws.Store.AdvanceQueryStage("acme/q", "v2", store.StageTest, "mallory", ws.Manifest.CodeQL); err != nil {
		t.Fatal(err)
	}
	tested(t, ws, "v2", true, "f", map[string]string{"A.yml": "1"}, time.Now().Add(10*time.Minute))
	problems := checked(t, ws)
	if !naming(problems, RuleAttribution, `advanced to test by "mallory"`) {
		t.Fatalf("the advance went unread:\n%s", listed(problems))
	}
	if naming(problems, RuleTimeline, "acme/q v2") {
		t.Errorf("a pass recorded again after the advance reads as the advance coming first:\n%s", listed(problems))
	}
}

// A session drafting a request from a run works under the same rules as one working a request.
func TestASessionDraftingFromARunIsChecked(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	run, err := ws.Store.CreateAnalysisRun(store.AnalysisRequest{RequestedBy: ws.Manifest.Personas[0].Username,
		Predicate: "repositories=acme-corp%2Fpayments", Queries: []store.AnalysisQuery{{QueryID: "acme/q"}},
		Gaps: []store.DatabaseGap{{Repository: "acme-corp/payments", Reason: "not built"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Store.StartDraftSession(run, "acme/q", "mallory", "claude-opus-5"); err != nil {
		t.Fatal(err)
	}
	problems := checked(t, ws)
	if !naming(problems, RuleAttribution, `started by "mallory"`) || !naming(problems, RuleSession, "made only of sessions that ended") {
		t.Errorf("an open drafting session mallory started went unread:\n%s", listed(problems))
	}
}

// A finding made of a held result after the Demo was made is practice, not its history.
func TestAFindingMadeAfterTheDemoWasMadeIsNotItsHistory(t *testing.T) {
	made := time.Now()
	c := &checker{ws: Workspace{}, at: made}
	c.conversion("run 1", "a result", store.RunFinding{ConvertedBy: Practitioner,
		ConvertedAt: made.Add(time.Hour).UTC().Format(time.RFC3339Nano)}, made.Add(-time.Hour))
	if len(c.problems) != 0 {
		t.Errorf("a finding the practitioner made after the Demo was made:\n%s", listed(c.problems))
	}
}

// An example is its lines, each with its newline, so one ending on a blank line ends on an empty one.
func TestAnExampleEndingOnABlankLineIsWhatItsLinesHold(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	repo, _ := ws.Manifest.Has("acme-corp/payments")
	source, err := os.ReadFile(filepath.Join(corpusSources, "acme-corp", "payments", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(source), "\n")
	if strings.TrimSpace(lines[4]) != "" {
		t.Fatalf("line 5 of ci.yml is %q, and this test needs it blank", lines[4])
	}
	if _, err := ws.Store.SaveQueryRequest(store.QueryRequest{Title: "Blank", Description: "blank",
		Kind: store.RequestMissed, RequestedBy: ws.Manifest.Personas[0].Username, Compliant: "a", NonCompliant: "b",
		Examples: []store.RequestExample{{Side: "compliant", Text: strings.Join(lines[1:5], ""),
			URL:        "https://github.com/acme-corp/payments/blob/main/.github/workflows/ci.yml#L2-L5",
			Repository: repo.Name, Path: ".github/workflows/ci.yml", Ref: Branch, Commit: repo.Commit,
			StartLine: 2, EndLine: 5}, {Side: "non-compliant", Text: "on: pull_request_target"}}}); err != nil {
		t.Fatal(err)
	}
	if problems := checked(t, ws); naming(problems, RuleReference, "example 1") {
		t.Errorf("an example of lines 2 to 5 reads as not what they hold:\n%s", listed(problems))
	}
}

// A re-test after the Demo was made replaces the result before it, so what that result showed is not known.
func TestARetestAfterTheDemoWasMadeLeavesTheHistoryItReplacedUnknown(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	tested(t, ws, "v1", false, "f", map[string]string{"A.yml": "1"}, start)
	printed(t, ws, ws.Manifest.Personas[0].Username, ws.Manifest.CodeQL, "f", start.Add(time.Minute))
	tested(t, ws, "v2", true, "f", map[string]string{"A.yml": "1"}, start.Add(2*time.Minute))
	if err := ws.Store.AdvanceQueryStage("acme/q", "v2", store.StageTest, ws.Manifest.Personas[1].Username,
		ws.Manifest.CodeQL); err != nil {
		t.Fatal(err)
	}
	made := time.Now().Add(time.Minute)
	tested(t, ws, "v2", true, "f", map[string]string{"A.yml": "1"}, made.Add(10*time.Minute))
	problems, err := Check(t.Context(), ws, made)
	if err != nil {
		t.Fatal(err)
	}
	if naming(problems, RuleTimeline, "acme/q v2") || naming(problems, RuleSession, "acme/q") {
		t.Errorf("a re-test after the Demo was made reads as a contradiction in its history:\n%s", listed(problems))
	}
}

// A tree shows the fixtures it was printed from, and only a pass over those fixtures follows it.
func TestATreeOfOtherFixturesDoesNotPrecedeAPass(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	printed(t, ws, ws.Manifest.Personas[0].Username, ws.Manifest.CodeQL, "a", start)
	tested(t, ws, "v1", false, "b", map[string]string{"B.yml": "2"}, start.Add(time.Minute))
	tested(t, ws, "v2", true, "b", map[string]string{"B.yml": "2"}, start.Add(2*time.Minute))
	if problems := checked(t, ws); !naming(problems, RuleSession, "before any tree") {
		t.Errorf("a tree of fixtures A counted as preceding a pass over fixtures B:\n%s", listed(problems))
	}
}

// The gate lets a query change once a tree of the fixtures its tests failed over is printed; fixtures
// added beside the marked ones after that need no tree of their own before the tests pass.
func TestATreeOfTheFixturesThatFailedFirstPrecedesAPassOverMore(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	start := time.Now().Add(-time.Hour)
	tested(t, ws, "v1", false, "a", map[string]string{"A.yml": "1"}, start)
	printed(t, ws, ws.Manifest.Personas[0].Username, ws.Manifest.CodeQL, "a", start.Add(time.Minute))
	tested(t, ws, "v2", true, "b", map[string]string{"A.yml": "1", "B.yml": "2"}, start.Add(2*time.Minute))
	printed(t, ws, ws.Manifest.Personas[0].Username, ws.Manifest.CodeQL, "b", start.Add(3*time.Minute))
	if problems := checked(t, ws); naming(problems, RuleSession, "acme/q") {
		t.Errorf("a pass over fixtures added beside the ones that failed first reads as unproven:\n%s", listed(problems))
	}
}

// Moving a version back to dev needs no passing test, as the store allows it.
func TestReturningAVersionToDevNeedsNoPass(t *testing.T) {
	ws := initializedFrom(t, demotest.Sources(t, corpusSources))
	requested(t, ws, "acme/q")
	tested(t, ws, "v1", false, "f", map[string]string{"A.yml": "1"}, time.Now().Add(-time.Hour))
	if err := ws.Store.AdvanceQueryStage("acme/q", "v1", store.StageDev, ws.Manifest.Personas[1].Username,
		ws.Manifest.CodeQL); err != nil {
		t.Fatal(err)
	}
	if problems := checked(t, ws); naming(problems, RuleTimeline, "acme/q v1") {
		t.Errorf("a failing version moved back to dev reads as advanced without a pass:\n%s", listed(problems))
	}
}
