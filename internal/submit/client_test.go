package submit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testClient(t *testing.T, srv *httptest.Server, allowed ...string) *Client {
	t.Helper()
	c := NewClient("test-token", allowed)
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	return c
}

// The guard has to exist in code rather than in an operator's memory: a submission cannot be
// withdrawn, and being asked to run a plan is not authorization to write to a third party's
// repository. The path check is defense in depth behind Build — a manifest naming a path GitHub
// analyzes would replace GitHub's own findings for that file.
func TestSubmitRefusesWhatItMustNotWriteWithoutReachingGitHub(t *testing.T) {
	claimsAWorkflow := func(snap *Snapshot) {
		snap.Manifests["ci"] = Manifest{Name: "ci", File: ManifestFile{SourceLocation: ".github/workflows/ci.yml"}}
	}
	for name, c := range map[string]struct {
		repository string
		mutate     func(*Snapshot)
		want       string
	}{
		"a repository outside the allow-list": {"advanced-security/some-production-repo", func(*Snapshot) {}, "not an approved"},
		"a path GitHub analyzes":              {"advanced-security/codeql-abom-test1", claimsAWorkflow, ".github/workflows/ci.yml"},
	} {
		var called bool
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
		m := meta()
		m.Repository = c.repository
		snap := Build(m, nil)
		c.mutate(&snap)

		_, err := testClient(t, srv, "advanced-security/codeql-abom-test1").Submit(context.Background(), m, snap)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want a refusal naming %q", name, err, c.want)
		}
		if called {
			t.Errorf("%s: the request reached the server despite the guard", name)
		}
	}
}

func TestSubmitPostsTheSnapshotToTheDependencyGraphEndpoint(t *testing.T) {
	var gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		gotBody = string(b)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"id": 1, "result": "SUCCESS"})
	}))
	defer srv.Close()

	c := testClient(t, srv, "advanced-security/codeql-abom-test1")
	m := meta()
	res, err := c.Submit(context.Background(), m, Build(m, nil))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if want := "/repos/advanced-security/codeql-abom-test1/dependency-graph/snapshots"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if !strings.Contains(gotBody, `"manifests":{}`) {
		t.Errorf("body did not carry the release manifests object: %s", gotBody)
	}
	if res.Result != "SUCCESS" {
		t.Errorf("result = %q, want SUCCESS", res.Result)
	}
}

// A snapshot GitHub does not accept must surface as an error, never as a submission that happened.
func TestSubmitSurfacesAnUnacceptedSnapshotAsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Validation Failed"}`, http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	m := meta()
	if _, err := testClient(t, srv, m.Repository).Submit(context.Background(), m, Build(m, nil)); err == nil ||
		!strings.Contains(err.Error(), "snapshot rejected") {
		t.Errorf("error = %v, want snapshot rejected", err)
	}
}
