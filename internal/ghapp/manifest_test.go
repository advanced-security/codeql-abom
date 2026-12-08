package ghapp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// sourceOf locates the packages a Use may name.
var sourceOf = map[string]string{
	"catalog": "../catalog", "expand": "../expand", "events": "../events", "harness": "../harness",
	"publish": "../publish", "ghapp": ".",
}

// writes reports whether a call, as the table names it, changes something on GitHub.
func writes(calls string) bool {
	for _, method := range []string{"POST ", "PATCH ", "PUT ", "DELETE "} {
		if strings.HasPrefix(calls, method) {
			return true
		}
	}
	return false
}

func parsePackage(t *testing.T, name string) []*ast.File {
	t.Helper()
	dir, ok := sourceOf[name]
	if !ok {
		t.Fatalf("no source directory for package %q", name)
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	fset := token.NewFileSet()
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", p, err)
		}
		files = append(files, f)
	}
	return files
}

func receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// declaration finds the top-level func, method or constant a caller names: pkg.Name or pkg.Type.Method.
func declaration(t *testing.T, caller string) ast.Node {
	t.Helper()
	parts := strings.Split(caller, ".")
	recv, name := "", parts[len(parts)-1]
	if len(parts) == 3 {
		recv = parts[1]
	}
	for _, f := range parsePackage(t, parts[0]) {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Name.Name == name && receiverName(d) == recv {
					return d
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok && recv == "" {
						for _, id := range vs.Names {
							if id.Name == name {
								return vs
							}
						}
					}
				}
			}
		}
	}
	return nil
}

func stringLiterals(n ast.Node) []string {
	var out []string
	ast.Inspect(n, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

// processorRoutes maps each event in events.handlers to the Processor method it names, or "".
func processorRoutes(t *testing.T) map[string]string {
	t.Helper()
	spec, ok := declaration(t, "events.handlers").(*ast.ValueSpec)
	if !ok || len(spec.Values) != 1 {
		t.Fatal("events.handlers is gone; the event table cannot be traced")
	}
	table, ok := spec.Values[0].(*ast.CompositeLit)
	if !ok {
		t.Fatal("events.handlers is not a table; the event table cannot be traced")
	}
	routes := map[string]string{}
	for _, elt := range table.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		lit, ok := kv.Key.(*ast.BasicLit)
		if !ok {
			continue
		}
		event, _ := strconv.Unquote(lit.Value)
		routes[event] = processorMethod(kv.Value)
	}
	return routes
}

// processorMethod names the Processor method expr is, as `(*Processor).name`, or nothing.
func processorMethod(expr ast.Expr) string {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	paren, ok := sel.X.(*ast.ParenExpr)
	if !ok {
		return ""
	}
	star, ok := paren.X.(*ast.StarExpr)
	if !ok {
		return ""
	}
	if id, ok := star.X.(*ast.Ident); !ok || id.Name != "Processor" {
		return ""
	}
	return "events.Processor." + sel.Sel.Name
}

// documentedWithoutPermission are the events GitHub's webhook documentation names no repository or
// organization permission for; meta's "Meta" app permission is in no permission table and no manifest.
var documentedWithoutPermission = map[string]bool{
	"installation_target": true, "security_advisory": true, "meta": true,
}

// checkAccessIsWhatItsCallsDo holds a write grant to a call that writes, and a read grant to none.
func checkAccessIsWhatItsCallsDo(t *testing.T, g Grant) {
	t.Helper()
	written := slices.ContainsFunc(g.Uses, func(u Use) bool { return writes(u.Calls) })
	switch g.Access {
	case "read":
		if written {
			t.Errorf("%s is requested to read, and a call it is traced to writes", g.Permission)
		}
	case "write":
		if !written {
			t.Errorf("%s: write requested, and no call it is traced to writes", g.Permission)
		}
	default:
		t.Errorf("%s: %s requested; the App asks to read, or to write where a call writes", g.Permission, g.Access)
	}
}

// checkEventsAreHandled holds each subscription to a permission requested for it and to the processor
// method that handles it.
func checkEventsAreHandled(t *testing.T, events []Subscription, requested map[string]bool) {
	t.Helper()
	routes := processorRoutes(t)
	subscribed := map[string]bool{}
	for _, s := range events {
		if subscribed[s.Event] {
			t.Errorf("%s is subscribed twice", s.Event)
		}
		subscribed[s.Event] = true
		if s.Permission == "" && !documentedWithoutPermission[s.Event] {
			t.Errorf("%s names no permission, and GitHub documents one for it", s.Event)
		}
		for _, needs := range []string{s.Permission, s.Also} {
			if needs != "" && !requested[needs] {
				t.Errorf("%s needs %s, which is not requested", s.Event, needs)
			}
		}
		if got, ok := routes[s.Event]; !ok || got != s.Handler || got == "" {
			t.Errorf("%s is handled by %q in the processor, not %q", s.Event, got, s.Handler)
		}
	}
}

// checkGrantsAreTraced holds every grant to an existing call that makes its request, a write to a
// call that writes, and each to something that needs it, answering what the grants request.
func checkGrantsAreTraced(t *testing.T, grants []Grant, events []Subscription) map[string]bool {
	t.Helper()
	requested := map[string]bool{}
	neededByEvent := map[string]bool{}
	for _, s := range events {
		neededByEvent[s.Permission] = true
		neededByEvent[s.Also] = true
	}
	for _, g := range grants {
		if requested[g.Permission] {
			t.Errorf("%s is listed twice", g.Permission)
		}
		requested[g.Permission] = true
		checkAccessIsWhatItsCallsDo(t, g)
		if g.Doc == "" {
			t.Errorf("%s names no GitHub documentation that says it covers its uses", g.Permission)
		}
		if len(g.Uses) == 0 && !neededByEvent[g.Permission] {
			t.Errorf("%s is requested and nothing needs it", g.Permission)
		}
		for _, u := range g.Uses {
			decl := declaration(t, u.Caller)
			if decl == nil {
				t.Errorf("%s: %s is justified by %s, which does not exist", g.Permission, u.Calls, u.Caller)
				continue
			}
			if !slices.ContainsFunc(stringLiterals(decl), func(s string) bool { return strings.Contains(s, u.Literal) }) {
				t.Errorf("%s: %s does not make %s; no %q in it", g.Permission, u.Caller, u.Calls, u.Literal)
			}
		}
	}
	return requested
}

// The home App is traced as the reader is: each permission and event it asks for names the call or
// handler that needs it, and its manifest requests exactly those, with deliveries switched on.
func TestEveryPermissionAndEventTheHomeAppRequestsIsTracedToANamedCall(t *testing.T) {
	requested := checkGrantsAreTraced(t, homeGrants, HomeEvents)
	checkEventsAreHandled(t, HomeEvents, requested)
	if want := permissionSetOf(homeGrants); !maps.Equal(HomePermissions, want) {
		t.Errorf("home tokens carry %v; want the traced grants %v", HomePermissions, want)
	}
	m := newHomeManifest("abom-home-test", "https://example.com", "https://smee.io/h",
		"http://127.0.0.1:1/callback", "https://abom.example.com/auth/callback")
	if got := PermissionSet(m.DefaultPermissions); !maps.Equal(got, HomePermissions) {
		t.Errorf("manifest permissions %v, want exactly the home grants %v", got, HomePermissions)
	}
	var wantEvents []string
	for _, s := range HomeEvents {
		wantEvents = append(wantEvents, s.Event)
	}
	if got := slices.Sorted(slices.Values(m.DefaultEvents)); !slices.Equal(got, slices.Sorted(slices.Values(wantEvents))) {
		t.Errorf("manifest events %v, want exactly the home events %v", got, wantEvents)
	}
	if !m.HookAttributes.Active || m.HookAttributes.URL != "https://smee.io/h" {
		t.Errorf("hook = %+v; membership changes must reach ABOM, so deliveries are on", m.HookAttributes)
	}
	if !slices.Equal(m.CallbackURLs, []string{"https://abom.example.com/auth/callback"}) {
		t.Errorf("callback URLs = %v; people sign in through the home App at this deployment's callback", m.CallbackURLs)
	}
}

// Who may sign in is the home organization's to say, so the reader, installed on every monitored
// organization, reads repositories and never people.
func TestTheReaderAppReadsNobodysMembership(t *testing.T) {
	if access, ok := readerPermissions["members"]; ok {
		t.Errorf("the reader requests members: %s; only the home App reads memberships", access)
	}
	if access, ok := readerPermissions["organization_copilot_requests"]; ok {
		t.Errorf("the reader requests organization_copilot_requests: %s; Copilot is billed to the home org "+
			"through the home App alone", access)
	}
	for _, s := range Events {
		if s.Permission == "members" {
			t.Errorf("the reader subscribes to %s, a membership event", s.Event)
		}
	}
}

// Each requested permission and event names an existing call that makes the request; a write would be
// requested only for a call that writes, and nothing is requested that no call needs.
func TestEveryRequestedPermissionAndEventIsTracedToANamedCall(t *testing.T) {
	requested := checkGrantsAreTraced(t, Permissions, Events)
	checkEventsAreHandled(t, Events, requested)

	m := NewManifest("abom-test", "https://example.com", "https://smee.io/x", "http://127.0.0.1:1/callback")
	want := map[string]string{}
	for _, g := range Permissions {
		want[g.Permission] = g.Access
	}
	if !reflect.DeepEqual(m.DefaultPermissions, want) {
		t.Errorf("manifest permissions %v, want exactly the table %v", m.DefaultPermissions, want)
	}
	var wantEvents []string
	for _, s := range Events {
		wantEvents = append(wantEvents, s.Event)
	}
	if got := slices.Sorted(slices.Values(m.DefaultEvents)); !slices.Equal(got, slices.Sorted(slices.Values(wantEvents))) {
		t.Errorf("manifest events %v, want exactly the table %v", got, wantEvents)
	}
	// GitHub delivers these to every App and refuses a subscription to them.
	for _, automatic := range []string{"installation", "installation_repositories", "ping"} {
		if slices.Contains(m.DefaultEvents, automatic) {
			t.Errorf("the manifest subscribes to %s, which GitHub sends every App unasked", automatic)
		}
	}
	if !m.HookAttributes.Active || m.HookAttributes.URL != "https://smee.io/x" || m.RedirectURL == "" {
		t.Errorf("manifest = %+v, want an active hook at the given URL and a redirect", m)
	}
}

// covers says whether a Use's literal accounts for a path. One ending in a placeholder names the
// resource itself, so it covers only itself: everything beneath a repository is another request.
func covers(use, path string) bool {
	if strings.HasSuffix(use, "%s") {
		return use == path
	}
	return strings.Contains(path, use)
}

// A REST path added to either App without a permission fails here, not as a 403 on the first
// installation: every path the reader or the home App builds is covered by a call its App requests for.
func TestEveryPathAnAppBuildsIsCoveredByAPermissionItRequests(t *testing.T) {
	for _, app := range []struct {
		name, pkg string
		grants    []Grant
		isPath    func(string) bool
	}{
		{"reader", "catalog", Permissions, func(lit string) bool {
			return strings.Contains(lit, "/repos/") || strings.Contains(lit, "/orgs/") || strings.Contains(lit, "/users/")
		}},
		// A lone "/" joins the owner to the repository; it names no request.
		{"home App", "publish", homeGrants, func(lit string) bool { return strings.HasPrefix(lit, "/") && lit != "/" }},
	} {
		var uses []Use
		for _, g := range app.grants {
			for _, u := range g.Uses {
				if strings.HasPrefix(u.Caller, app.pkg+".") {
					uses = append(uses, u)
				}
			}
		}
		checked := 0
		for _, f := range parsePackage(t, app.pkg) {
			for _, lit := range stringLiterals(f) {
				if !app.isPath(lit) {
					continue
				}
				checked++
				if !slices.ContainsFunc(uses, func(u Use) bool { return covers(u.Literal, lit) }) {
					t.Errorf("the %s builds %q, and no permission it requests covers it", app.name, lit)
				}
			}
		}
		if checked == 0 {
			t.Errorf("found no REST paths in %s; the scan is looking in the wrong place", app.pkg)
		}
	}
}

// A token can carry only what the manifest asked for, and a grant no token is minted with is
// approved by every installation for nothing.
func TestEveryMintedPermissionSetIsWithinTheManifestAndUsesAllOfIt(t *testing.T) {
	manifest := map[string]string{}
	for _, g := range Permissions {
		manifest[g.Permission] = g.Access
	}
	sets := map[string]PermissionSet{"crawl": CrawlPermissions, "worker": workerPermissions}
	minted := map[string]string{}
	for name, set := range sets {
		if missing := set.missingFrom(manifest); len(missing) > 0 {
			t.Errorf("the %s token asks for %v, which the manifest does not request", name, missing)
		}
		for permission, access := range set {
			if accessLevel[access] > accessLevel[minted[permission]] {
				minted[permission] = access
			}
		}
	}
	for permission, access := range manifest {
		if minted[permission] != access {
			t.Errorf("the manifest requests %s: %s, and no token is minted with it (highest: %q)",
				permission, access, minted[permission])
		}
	}
	for permission, access := range CrawlPermissions {
		if access != "read" || permission == "organization_copilot_requests" {
			t.Errorf("the crawl token carries %s: %s; it reads, and makes no Copilot requests", permission, access)
		}
	}
}

// The home App mints a members token to sign people in and its whole set to export; each is within
// what it requested, and between them they use all of it.
func TestEveryHomeTokenIsWithinItsManifestAndUsesAllOfIt(t *testing.T) {
	minted := map[string]string{}
	for name, set := range map[string]PermissionSet{"sign-in": MembersPermissions, "export": ExportPermissions,
		"Copilot": CopilotPermissions, "status": StatusPermissions} {
		if missing := set.missingFrom(HomePermissions); len(missing) > 0 {
			t.Errorf("the %s token asks for %v, which the home App does not request", name, missing)
		}
		for permission, access := range set {
			if accessLevel[access] > accessLevel[minted[permission]] {
				minted[permission] = access
			}
		}
	}
	for permission, access := range HomePermissions {
		if minted[permission] != access {
			t.Errorf("the home App requests %s: %s, and no token is minted with it (highest: %q)",
				permission, access, minted[permission])
		}
	}
}
