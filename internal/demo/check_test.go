package demo

import (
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

// Until a recorded history replaces it, a Demo's queries are seeded as someone none of its people are.
func TestTheCheckReadsTheSeededHistoryOfADemoThatNamesNobody(t *testing.T) {
	ws := initialized(t)
	if len(ws.Manifest.Personas) != 0 {
		t.Fatalf("the corpus names %+v, and this test is of one that names nobody", ws.Manifest.Personas)
	}
	problems, err := Check(t.Context(), ws, madeAt(t, ws))
	if err != nil {
		t.Fatal(err)
	}
	filed := 0
	for _, p := range problems {
		if p.Rule == RuleAttribution && strings.Contains(p.Detail, `filed by "operator"`) {
			filed++
		}
	}
	requests, err := ws.Store.QueryRequests()
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) == 0 || filed != len(requests) {
		t.Errorf("%d of %d seeded requests are named as filed by nobody in the Demo; the check found:\n%s", filed,
			len(requests), listed(problems))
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
