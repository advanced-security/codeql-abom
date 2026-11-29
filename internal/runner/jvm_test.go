package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// Every CodeQL process the runner starts carries the JVM options it was given, the servers it keeps
// among them: in a short-lived, CPU-capped worker, the JVM compiling itself is most of what an
// analysis spends, and one process left out spends it all again.
func TestEveryCodeQLProcessCarriesTheJVMOptionsItWasGiven(t *testing.T) {
	const want = "-J=-XX:TieredStopAtLevel=1"
	options := []string{"-XX:TieredStopAtLevel=1"}
	dir := t.TempDir()
	argsFile, stub := filepath.Join(dir, "args.txt"), filepath.Join(dir, "codeql")
	// A line an invocation, so a step a later one would overwrite is still read; a query is resolved
	// to one, so printing a tree goes on to run it and interpret what it wrote.
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho \"$@\" >> "+argsFile+"\n"+
		"if [ \"$1\" = resolve ] && [ \"$2\" = queries ]; then echo '[\"/tools/PrintAST.ql\"]'; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{CodeQLPath: stub, JVM: options}
	ctx := context.Background()
	src, db := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A server is started rather than run, so what it was started with is read once it has written it.
	recorded := func(name string) string {
		var got []byte
		waittest.Until(t, name+" to start CodeQL", func() bool {
			got, _ = os.ReadFile(argsFile)
			return len(got) > 0
		})
		return string(got)
	}
	for name, start := range map[string]func(){
		"print a tree": func() { _, _ = r.PrintAST(ctx, db, []string{"a.yml"}) },
		"pack install": func() {
			withCustomRoot(t, t.TempDir())
			write(t, filepath.Join(CustomPackRoot(), "qlpack.yml"), "name: abom/custom-queries\nversion: 0.0.1\n")
			_ = r.InstallPack(ctx)
		},
		"a command no server answered": func() { _, _ = r.ResolveMetadata(ctx, "/queries/A.ql") },
		"query run":                    func() { _ = r.RunQuery(ctx, db, "/queries/A.ql", filepath.Join(t.TempDir(), "a.bqrs")) },
		"run queries":                  func() { _, _ = r.RunQueries(ctx, db, []string{"/queries/A.ql"}) },
		"analyze": func() {
			_ = r.AnalyzeQueries(ctx, db, []string{"pack:suite.qls"}, filepath.Join(t.TempDir(), "a.sarif"))
		},
		"create":        func() { _ = r.CreateDatabase(ctx, src, filepath.Join(t.TempDir(), "db"), "actions") },
		"traced create": func() { _ = r.CreateDatabase(ctx, src, filepath.Join(t.TempDir(), "db"), "go") },
		"test run":      func() { _, _ = r.RunTests(ctx, []string{t.TempDir()}) },
		"query server":  func() { _ = (&QueryServer{CodeQLPath: stub, JVM: options}).start(ctx) },
		"cli server":    func() { _ = (&CLIServer{CodeQLPath: stub, JVM: options}).start(ctx) },
	} {
		_ = os.Remove(argsFile)
		start()
		got := recorded(name)
		for line := range strings.Lines(got) {
			if !strings.Contains(line, want) {
				t.Errorf("%s started CodeQL with %q, without %s", name, strings.TrimSpace(line), want)
			}
		}
	}
}
