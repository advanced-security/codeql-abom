package serve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authoring"
	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/publish"
	"github.com/advanced-security/codeql-abom/internal/querypack"
	"github.com/advanced-security/codeql-abom/internal/regular"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// Publisher is the one writer ABOM holds: *publish.Publisher in production.
type Publisher interface {
	Target(context.Context) (publish.Target, error)
	Open(context.Context, publish.Target, publish.Export) (publish.Opened, error)
}

type exportAnswer struct {
	URL      string `json:"url"`
	Target   string `json:"target"`
	Decision string `json:"decision"`
	Bundle   string `json:"bundle"`
	// Reused is a pull request already open for this bundle, which answered without a new one.
	Reused bool `json:"reused"`
}

// exportQuery opens a pull request of one query version in the home repository: every file
// that makes it run and be tested, exactly the bundle you reviewed, and a record of the decision to
// send it. ABOM opens it; you merge it there, and that repository's own workflow tests and publishes.
func (s *Server) exportQuery(w http.ResponseWriter, r *http.Request) {
	if s.Publisher == nil {
		writeProblem(w, problemNoHomeApp, "no home App is configured; create one with `codeql-abom app create --home`, "+
			"and install it on the home repository")
		return
	}
	reviewed := r.URL.Query().Get("bundle")
	if reviewed == "" {
		writeProblem(w, problemBundleRequired, "name the bundle you reviewed with ?bundle=, the SHA-256 the components showed")
		return
	}
	m, q, ok := s.queryAndComponents(w, r)
	if !ok {
		return
	}
	if m.BundleSHA256 != reviewed {
		writeProblem(w, problemBundleChanged, "the query's files changed since you reviewed them: you saw bundle sha256:"+
			reviewed+", and they are sha256:"+m.BundleSHA256+" now; read the components again")
		return
	}
	target, err := s.Publisher.Target(r.Context())
	var misinstalled *publish.Misinstalled
	switch {
	case errors.As(err, &misinstalled):
		writeProblem(w, problemHomeAppMisinstall, err.Error())
		return
	case err != nil:
		writeProblem(w, problemUpstream, "the home App's installation could not be read", withUpstream(err.Error()))
		return
	}
	// The tests as they are before the files are read back: reading those back refuses any that
	// changed since the components were, so these are the tests exported.
	tests := s.testsOf(m, q)
	files, ok := s.exportedFiles(w, m)
	if !ok {
		return
	}
	evidence := publish.EvidenceOf(m, target, files)
	asker := requester(r)
	evidence.Route = asker.Route
	d, err := s.Store.Decide(r.Context(), authz.Request{Operation: authz.OpExportQuery, Principal: asker.Principal,
		Subject: authz.ExportSubject(m.Query, m.Version), Evidence: evidence, Allow: true})
	if err != nil {
		undecided(w, "the decision to export could not be recorded, so nothing was written", err)
		return
	}
	export, err := publish.Compose(m, evidence, files, d.Digest(), asker.Principal.Called(), tests)
	if err != nil {
		writeJSON(w, nil, err)
		return
	}
	opened, err := s.Publisher.Open(r.Context(), target, export)
	if err != nil {
		writeProblem(w, problemUpstream, "the pull request could not be opened", withUpstream(err.Error()))
		return
	}
	// Kept so the components can say what became of it; exporting the same bundle again keeps it.
	if err := s.Store.RecordExport(store.QueryExport{Query: m.Query, Version: m.Version, Bundle: m.BundleSHA256,
		Repository: target.String(), Number: opened.Number, URL: opened.URL, Branch: opened.Branch,
		Decision: d.Digest(), OpenedAt: time.Now()}); err != nil {
		writeJSON(w, nil, fmt.Errorf("%s is open, and could not be kept to follow: export it again to keep it: %w",
			opened.URL, err))
		return
	}
	writeJSON(w, exportAnswer{URL: opened.URL, Target: target.String(), Decision: d.Digest(), Bundle: m.BundleSHA256,
		Reused: opened.Reused}, nil)
}

// exportedFiles reads back what m bundles, answering why it cannot when a file is no longer the one
// whose digest was reviewed.
func (s *Server) exportedFiles(w http.ResponseWriter, m querypack.Manifest) ([]querypack.File, bool) {
	files, err := querypack.Files(s.QueryDir, m)
	var bad *querypack.ComponentError
	var refused *regular.Refused
	switch {
	case err == nil:
		return files, true
	case errors.As(err, &bad) && errors.Is(err, querypack.ErrChanged):
		writeProblem(w, problemComponentChanged, bad.Path+" changed since its components were read; read them again")
	case errors.As(err, &bad) && (errors.As(err, &refused) || errors.Is(err, fs.ErrNotExist)):
		writeProblem(w, problemComponentChanged, bad.Path+" is no longer a regular file; read the components again")
	case errors.As(err, &bad):
		writeJSON(w, nil, bad.Err)
	default:
		writeJSON(w, nil, err)
	}
	return nil, false
}

// testsOf is what ABOM recorded of m's tests at its version, and whether the run was of q's tests as
// they are now: the version leaves out the tests, so an expected result or a fixture changed since
// leaves it as it was, as Progress tells by the same digest.
func (s *Server) testsOf(m querypack.Manifest, q authoring.Query) publish.Tests {
	tests, err := s.Store.QueryTestsOf(m.Query)
	if err != nil {
		return publish.Tests{Unread: err}
	}
	for i := len(tests) - 1; i >= 0; i-- {
		t := tests[i]
		if t.QueryVersion != m.Version {
			continue
		}
		digest, err := authoring.DigestTests(s.QueryDir, q.Tests)
		if err != nil {
			return publish.Tests{Unread: err}
		}
		return publish.Tests{Ran: true, Passed: t.Total - t.Failed, Total: t.Total, CLIVersion: t.CLIVersion,
			Changed: t.TestDigest != digest}
	}
	return publish.Tests{}
}
