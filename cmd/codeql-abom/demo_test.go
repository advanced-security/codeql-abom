package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/demo"
	"github.com/advanced-security/codeql-abom/internal/demo/demotest"
	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/expand"
	"github.com/advanced-security/codeql-abom/internal/runner"
	"github.com/advanced-security/codeql-abom/internal/scenario"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/toolchain"
)

func demoWorkspace(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := filepath.Join(t.TempDir(), "demo")
	var out bytes.Buffer
	// A history of its people alone: these tests cover serving, not the history a Demo replays.
	sources := demotest.Sources(t, filepath.Join("..", "..", "testdata", "corpus"))
	if err := run(t.Context(), []string{"demo", "init", "--dir", root, "--sources", sources}, &out, &out); err != nil {
		t.Fatalf("demo init: %v\n%s", err, out.String())
	}
	return root
}

// demo check passes a history that holds together, and fails naming each place one does not.
func TestDemoCheckSaysWhereTheHistoryContradictsItself(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := filepath.Join(t.TempDir(), "demo")
	sources := demotest.Sources(t, filepath.Join("..", "..", "testdata", "corpus"))
	var out bytes.Buffer
	if err := run(t.Context(), []string{"demo", "init", "--dir", root, "--sources", sources}, &out, &out); err != nil {
		t.Fatalf("demo init: %v\n%s", err, out.String())
	}
	var checked bytes.Buffer
	if err := run(t.Context(), []string{"demo", "check", "--dir", root}, &checked, &checked); err != nil {
		t.Fatalf("demo check: %v\n%s", err, checked.String())
	}
	if !strings.Contains(checked.String(), "contradicts itself nowhere") {
		t.Errorf("demo check printed %q", checked.String())
	}

	ws, err := demo.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	made, err := time.Parse(time.RFC3339, ws.Manifest.CreatedAt)
	_ = ws.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Stamped as the Demo was made, so the check reads it as part of the history.
	s, err := store.OpenBackend(demo.Layout{Root: root}.Database(), store.Options{Demo: true,
		Now: func() time.Time { return made }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SaveQueryRequest(store.QueryRequest{Title: "Contrived", Description: "contrived",
		Kind: store.RequestMissed, RequestedBy: "mallory", Compliant: "a", NonCompliant: "b"})
	_ = s.Close()
	if err != nil {
		t.Fatal(err)
	}
	checked.Reset()
	err = run(t.Context(), []string{"demo", "check", "--dir", root}, &checked, &checked)
	if err == nil || !strings.Contains(err.Error(), "contradicts itself in 1 place") ||
		!strings.Contains(checked.String(), `attribution: request 1: filed by "mallory"`) {
		t.Errorf("demo check over a request filed by nobody in the Demo: %v\n%s", err, checked.String())
	}
}

// A request's linked example is read from a repository the Demo serves, at the commit it serves,
// and a link to any other repository reads nothing.
func TestADemoReadsALinkedExampleFromItsOwnRepositoryAndNowhereElse(t *testing.T) {
	root := demoWorkspace(t)
	ws, err := demo.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	cfg, err := parseDemoServeArgs([]string{"--dir", root}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newDemoServer(cfg, ws, "http://127.0.0.1:1", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	read := func(link string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/query-requests/example",
			strings.NewReader(`{"side":"non-compliant","url":"`+link+`"}`))
		req.Host = "127.0.0.1"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Abom-Control", "1")
		got := httptest.NewRecorder()
		demoHandler(srv, nil).ServeHTTP(got, req)
		return got
	}
	got := read("https://github.com/acme-corp/payments/blob/main/.github/workflows/ci.yml#L2-L4")
	var example store.RequestExample
	if err := json.Unmarshal(got.Body.Bytes(), &example); got.Code != http.StatusOK || err != nil {
		t.Fatalf("reading a linked example answered %d: %s", got.Code, got.Body.String())
	}
	source, err := os.ReadFile(filepath.Join("..", "..", "testdata", "corpus", "acme-corp", "payments", ".github",
		"workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := ws.Manifest.Has("acme-corp/payments")
	want := strings.Join(strings.Split(string(source), "\n")[1:4], "\n")
	if strings.TrimRight(example.Text, "\n") != want || example.Commit != repo.Commit || example.StartLine != 2 {
		t.Errorf("the example reads %+v, want lines 2 to 4 of ci.yml at %s:\n%s", example, repo.Commit, want)
	}
	// A Demo reads its own repositories only, which is the reader's link to change, not a server fault.
	got = read("https://github.com/actions/checkout/blob/main/action.yml#L1")
	if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "the Demo serves no repository actions/checkout") {
		t.Errorf("a link to a repository the Demo does not serve answered %d, want 400 saying so: %s", got.Code, got.Body.String())
	}
}

// An ordinary server over practice data would treat synthetic ownership as an operator's estate.
func TestOrdinaryServeRefusesADemoDatabase(t *testing.T) {
	root := demoWorkspace(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	err := runServe(ctx, []string{"--db", demo.Layout{Root: root}.Database(), "--addr", "127.0.0.1:0"}, &out, &out)
	if !errors.Is(err, store.ErrDemoDatabase) {
		t.Fatalf("serve over a demo database: %v", err)
	}
}

// Demo takes its paths from the workspace alone; a production flag is a mistake to refuse, not
// a path to follow.
func TestDemoServeRefusesWhatOnlyAnOrdinaryServerTakes(t *testing.T) {
	root := demoWorkspace(t)
	for _, args := range [][]string{
		{"--dir", root, "--db", filepath.Join(t.TempDir(), "abom.db")},
		{"--dir", root, "--expand"},
		{"--dir", root, "--api-url", "https://api.github.com"},
		{"--dir", root, "--addr", "0.0.0.0:8099"},
		{"--dir", root, "--ql-mcp", "npx -y codeql-development-mcp-server"},
		{"--dir", root, "extra"},
	} {
		var out bytes.Buffer
		if _, err := parseDemoServeArgs(args, &out); err == nil {
			t.Errorf("demo serve accepted %q", args)
		}
	}
}

// A Demo instance is composed from local backends; a production reader built and then disabled
// is one mistake away from being used.
func TestDemoServerIsComposedOnlyFromLocalBackends(t *testing.T) {
	root := demoWorkspace(t)
	ws, err := demo.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	cfg, err := parseDemoServeArgs([]string{"--dir", root}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newDemoServer(cfg, ws, "http://127.0.0.1:1", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal([]string{srv.Instance.Mode, srv.Instance.Dataset, srv.Instance.Repositories},
		[]string{serve.ModeDemo, ws.Manifest.Dataset, "simulated"}) {
		t.Errorf("instance %+v", srv.Instance)
	}
	for name, absent := range map[string]bool{
		"Discovery":          srv.Discovery == nil,
		"Enumeration":        srv.Enumeration == nil,
		"CodeScanningWrites": srv.CodeScanningWrites == nil,
		"FindDatabase":       srv.FindDatabase == nil,
		"Comparer":           srv.Comparer == nil,
		"VerifyLock":         srv.VerifyLock == nil,
		"SnapshotSubmit":     srv.SnapshotSubmit == nil,
		"Events":             srv.Events == nil,
	} {
		if !absent {
			t.Errorf("a Demo server was given %s", name)
		}
	}
	// A run reaches only what the simulated GitHub holds; an upstream Action is named, never fetched.
	if srv.Served == nil || !srv.Served("acme-corp/payments") || srv.Served("actions/checkout") {
		t.Error("a Demo run is not bounded to the dataset's repositories")
	}
	// An example is read from the repositories this Demo serves, never from GitHub.
	if files, ok := srv.Files.(demo.Files); !ok || files.Layout != ws.Layout {
		t.Errorf("a Demo server reads examples through %#v", srv.Files)
	}
	// Nil here would fall back to the gh CLI and the operator's own credential.
	if slices.Contains([]bool{srv.Verify == nil, srv.ListRepositories == nil, srv.ReadProperties == nil}, true) {
		t.Fatal("a Demo server leaves an identity read to fall back to gh")
	}
	if _, err := srv.Verify(t.Context()); err == nil {
		t.Error("a Demo server verified an identity")
	}
	runsOnlyLocally(t, srv.Executor)
}

// runsOnlyLocally checks a Demo's runs evaluate offline and fetch only from its simulated GitHub.
func runsOnlyLocally(t *testing.T, e serve.RunExecutor) {
	t.Helper()
	executor, ok := e.(*expand.Executor)
	if !ok {
		t.Fatalf("executor %T", e)
	}
	// Installing a pack reaches a registry even when every dependency is cached.
	if r, ok := executor.Resolver.(*runner.Runner); !ok || !r.Offline {
		t.Fatalf("runs evaluate with %#v, want an offline runner", executor.Resolver)
	}
	checkout, ok := executor.Crawl.Fetcher.(*expand.Checkout)
	if !ok || checkout.BaseURL != "http://127.0.0.1:1/git" || checkout.Tokens != nil {
		t.Fatalf("runs fetch through %#v", executor.Crawl.Fetcher)
	}
	if executor.Crawl.SourcePolicy == nil {
		t.Error("runs fetch with no source policy to admit what they fetch")
	}
}

// recordAControl serves the workspace at root recording into dir as the personas of the scenario at out, and
// files one request as avery-analyst.
func recordAControl(t *testing.T, root, dir, out string) {
	t.Helper()
	ws, err := demo.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	// A CodeQL on no PATH names no release, so a machine with one installed records what CI does; a bare
	// name, since an absolute one would put the test's temporary directory in the recorded error.
	cfg, err := parseDemoServeArgs([]string{"--dir", root, "--record", dir, "--scenario", out,
		"--codeql", "codeql-abom-test-absent-codeql"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.recorder, err = startDemoRecording(cfg, ws); err != nil {
		t.Fatal(err)
	}
	srv, err := newDemoServer(cfg, ws, "http://127.0.0.1:1", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if executor, ok := srv.Executor.(*expand.Executor); !ok || executor.Remote == nil || !executor.RemoteOnly {
		t.Errorf("a recording Demo runs analyses through %#v, which keeps none of what they answer", srv.Executor)
	}
	// A replay decides each control as its persona's role, which it could not if the recording decided none.
	if srv.Access == nil {
		t.Error("a recording Demo decides its controls as nobody")
	}
	file := func(control bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/query-requests", strings.NewReader(
			`{"description":"Report a self-hosted runner.","compliant":"a","nonCompliant":"b","kind":"missed"}`))
		req.Host = "127.0.0.1"
		req.Header.Set("Content-Type", "application/json")
		if control {
			req.Header.Set("X-Abom-Control", "1")
		}
		req.Header.Set(scenario.PersonaHeader, "avery-analyst")
		got := httptest.NewRecorder()
		demoHandler(srv, cfg.recorder).ServeHTTP(got, req)
		return got
	}
	// Refused for how it was sent, it changes nothing, and is not kept: a replay would send it as a control.
	if got := file(false); got.Code != http.StatusForbidden {
		t.Fatalf("filing the request without the control header: %d %s", got.Code, got.Body)
	}
	if got := file(true); got.Code != http.StatusOK {
		t.Fatalf("filing the request: %d %s", got.Code, got.Body)
	}
	if err := cfg.recorder.Close(); err != nil {
		t.Fatal(err)
	}
}

// What demo serve --record keeps, demo export turns into a scenario, and a re-test recorded later is
// appended after it under the release it ran with.
func TestDemoExportTurnsWhatDemoServeRecordedIntoAScenario(t *testing.T) {
	root := demoWorkspace(t)
	out := t.TempDir()
	body, err := json.Marshal(scenario.Scenario{Format: scenario.Format, CodeQL: "2.27.6",
		Personas: []scenario.Persona{{Username: "avery-analyst", Name: "Avery", Role: authz.RoleAnalyst}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "scenario.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(t.TempDir(), "first")
	recordAControl(t, root, first, out)
	var said bytes.Buffer
	if err := run(t.Context(), []string{"demo", "export", "--recording", first, "--out", out}, &said, &said); err != nil {
		t.Fatalf("demo export: %v\n%s", err, said.String())
	}
	s, _, err := scenario.Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Capabilities; c == nil || !c.Tester || !c.Printer || !c.Files || !c.RunInstaller || c.Authoring {
		t.Errorf("the scenario records capabilities %+v; want tester, printer, file reader and run installer, "+
			"and, without Copilot, no authoring", c)
	}
	if len(s.Controls) != 1 || s.Controls[0].Persona != "avery-analyst" || s.Controls[0].Path != "/api/query-requests" {
		t.Fatalf("the scenario holds %+v, want the one request avery-analyst filed", s.Controls)
	}

	again := filepath.Join(t.TempDir(), "again")
	recordAControl(t, root, again, out)
	if err := run(t.Context(), []string{"demo", "export", "--recording", again, "--out", out, "--append", "2.27.7"},
		&said, &said); err != nil {
		t.Fatalf("demo export --append: %v\n%s", err, said.String())
	}
	if s, _, err = scenario.Load(out); err != nil {
		t.Fatal(err)
	}
	if len(s.Controls) != 2 || s.CodeQL != "2.27.7" || s.Controls[1].At <= s.Controls[0].At {
		t.Errorf("after appending, the scenario ends under %s with %+v; want the re-test after the history, under 2.27.7",
			s.CodeQL, s.Controls)
	}
}

// demo export needs a recording to turn into a scenario, and refuses to guess one.
func TestDemoExportNeedsARecording(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"demo", "export"}, &out, &out); err == nil ||
		!strings.Contains(err.Error(), "--recording") {
		t.Errorf("demo export with no recording answered %v", err)
	}
}

// No credential the container holds reaches Demo or anything it starts.
func TestDemoConfinesItsEnvironment(t *testing.T) {
	env := map[string]string{
		"PATH": "/usr/bin", "GITHUB_TOKEN": "ghu_x", "GH_TOKEN": "gho_x", "COPILOT_GITHUB_TOKEN": "x",
		"GH_ENTERPRISE_TOKEN": "x", "GITHUB_CODESPACE_TOKEN": "x", "MY_SECRET": "x", "HTTPS_PROXY": "http://elsewhere",
		"PGPASSFILE": "x", "OTEL_EXPORTER_OTLP_HEADERS": "x", "ABOM_EVENTS_RELAY": "x", "DATABASE_URL": "x",
	}
	var environ []string
	for k, v := range env {
		environ = append(environ, k+"="+v)
	}
	if err := confineEnvironment(environ, "/tmp/demo/home",
		func(k, v string) error { env[k] = v; return nil },
		func(k string) error { delete(env, k); return nil }); err != nil {
		t.Fatal(err)
	}
	for k := range env {
		if k != "PATH" && !strings.HasPrefix(k, "GIT_") && !strings.HasPrefix(k, "GH_") {
			t.Errorf("%s survived", k)
		}
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "GH_CONFIG_DIR": "/tmp/demo/home/gh",
	} {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	if env["PATH"] != "/usr/bin" {
		t.Errorf("PATH = %q", env["PATH"])
	}
}

// ABOM's own HTTP clients reach loopback only, whatever a reader built by mistake asks for.
func TestDemoTransportReachesOnlyLoopback(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer local.Close()
	client := &http.Client{Transport: loopbackOnly(http.DefaultTransport)}
	if resp, err := client.Get(local.URL); err != nil {
		t.Fatalf("loopback: %v", err)
	} else {
		resp.Body.Close()
	}
	for _, target := range []string{"https://api.github.com/user", "https://github.com/", "http://192.0.2.1/"} {
		if resp, err := client.Get(target); err == nil {
			resp.Body.Close()
			t.Errorf("%s was reached", target)
		} else if !strings.Contains(err.Error(), "Demo") {
			t.Errorf("%s: %v, want the Demo refusal", target, err)
		}
	}
}

// Copilot is the one real service a Demo may reach, and only through the egress proxy that bounds
// where a session connects; without one, authoring is unavailable rather than unbounded.
func TestDemoAuthoringNeedsTheEgressProxy(t *testing.T) {
	root := demoWorkspace(t)
	ws, err := demo.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	cli := filepath.Join(t.TempDir(), "copilot")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho 1.0.88\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		egress string
		want   string
	}{{"", "unavailable"}, {"http://127.0.0.1:8098", "copilot"}} {
		cfg, err := parseDemoServeArgs([]string{"--dir", root, "--copilot-cli", cli,
			"--ql-mcp", "codeql-development-mcp-server", "--egress-proxy", c.egress}, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		srv, err := newDemoServer(cfg, ws, "http://127.0.0.1:1", &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if srv.Instance.Authoring != c.want {
			t.Errorf("egress %q: authoring %q (%s), want %q", c.egress, srv.Instance.Authoring,
				srv.Instance.AuthoringReason, c.want)
		}
		if c.want == "unavailable" && (srv.Authoring != nil || !strings.Contains(srv.Instance.AuthoringReason, "egress")) {
			t.Errorf("without egress: sessions %v, reason %q", srv.Authoring != nil, srv.Instance.AuthoringReason)
		}
	}
}

// A child trusts the egress authority only when it is told to, and only alongside the proxy that
// presents it; neither alone is a configuration a Demo accepts.
func TestDemoChildrenTrustTheEgressAuthorityOnlyThroughTheProxy(t *testing.T) {
	root := demoWorkspace(t)
	ca := filepath.Join(t.TempDir(), "egress-ca.pem")
	authority, err := egress.NewAuthority([]string{"api.github.com"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca, authority.CertPEM(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := parseDemoServeArgs([]string{"--dir", root, "--egress-ca", ca}, &bytes.Buffer{}); err == nil {
		t.Error("an egress authority was accepted without the proxy that presents it")
	}
	notPEM := filepath.Join(t.TempDir(), "x.pem")
	_ = os.WriteFile(notPEM, []byte("nothing"), 0o644)
	if _, err := parseDemoServeArgs([]string{"--dir", root, "--egress-proxy", "http://127.0.0.1:8091",
		"--egress-ca", notPEM}, &bytes.Buffer{}); err == nil {
		t.Error("a file holding no certificate was accepted as the egress authority")
	}
	env := map[string]string{}
	if err := proxyChildren("http://127.0.0.1:8091", ca, func(k, v string) error { env[k] = v; return nil }); err != nil {
		t.Fatal(err)
	}
	if env["NODE_EXTRA_CA_CERTS"] != ca || env["HTTPS_PROXY"] != "http://127.0.0.1:8091" {
		t.Errorf("children were given %v", env)
	}
}

// The readiness panel tells a Demo user which script supplies Copilot's credential; a script that
// moved leaves them at a dead end the panel still points to.
func TestDemoCredentialRemedyNamesScriptsThatExist(t *testing.T) {
	root := demoWorkspace(t)
	ws, err := demo.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	cfg, err := parseDemoServeArgs([]string{"--dir", root}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := newDemoServer(cfg, ws, "http://127.0.0.1:1", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	chain, ok := srv.Toolchain.(*toolchain.Toolchain)
	if !ok {
		t.Fatalf("toolchain %T", srv.Toolchain)
	}
	remedy := chain.Credential.Remedy
	scripts := regexp.MustCompile(`\.devcontainer/[\w./-]+\.sh`).FindAllString(remedy, -1)
	if len(scripts) == 0 {
		t.Fatalf("the remedy names no Codespace script: %q", remedy)
	}
	for _, script := range scripts {
		if _, err := os.Stat(filepath.Join("..", "..", script)); err != nil {
			t.Errorf("the remedy names %s, which does not exist", script)
		}
	}
}
