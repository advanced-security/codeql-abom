package ghapp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/loopback"
)

// Setup serves the manifest flow on loopback; the operator's click on GitHub's page is what creates the App.
type Setup struct {
	Owner      string
	OwnerKind  string
	Name       string
	Homepage   string
	WebhookURL string
	WebURL     string
	APIURL     string
	Dir        string
	// RedirectURL is where GitHub sends the operator back, set once the listener is bound.
	RedirectURL string
	HTTP        *http.Client
	Now         func() time.Time
	// Created receives the saved credentials once GitHub's code has been exchanged.
	Created chan Credentials
	// Home creates the home App, which exports queries and signs people in, rather than the reader.
	Home bool
	// SignInURL is where the home App returns a person who signs in; empty registers none yet.
	SignInURL string

	mu     sync.Mutex
	states map[string]time.Time
}

// stateLifetime is GitHub's limit on completing the manifest flow.
const stateLifetime = time.Hour

const controlHeader = "X-Abom-Control"

func (s *Setup) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Handler serves the flow, refusing any request not addressed to this machine by a loopback name.
func (s *Setup) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("POST /manifest", s.manifest)
	mux.HandleFunc("GET /callback", s.callback)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		// The callback's URL carries the code, and its page links to GitHub.
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !loopback.Is(r.Host) {
			http.Error(w, "this setup answers only on a loopback address", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Setup) manifest(w http.ResponseWriter, r *http.Request) {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		http.Error(w, "a cross-site request cannot ask for the manifest", http.StatusForbidden)
		return
	}
	if r.Header.Get(controlHeader) == "" {
		http.Error(w, "missing "+controlHeader, http.StatusForbidden)
		return
	}
	if Configured(s.Dir) {
		http.Error(w, fmt.Sprintf("an App is already configured in %s; move it aside to create another", s.Dir),
			http.StatusConflict)
		return
	}
	state, err := s.issue()
	if err != nil {
		http.Error(w, "drawing a state: "+err.Error(), http.StatusInternalServerError)
		return
	}
	manifest, err := json.Marshal(s.wanted())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"action": NewAppURL(s.WebURL, s.Owner, s.OwnerKind, state), "manifest": string(manifest),
	})
}

func (s *Setup) issue() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	state := hex.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = map[string]time.Time{}
	}
	now := s.now()
	maps.DeleteFunc(s.states, func(_ string, until time.Time) bool { return !now.Before(until) })
	s.states[state] = now.Add(stateLifetime)
	return state, nil
}

// spend reports whether state was issued here and is unexpired, and makes sure it never is again.
func (s *Setup) spend(state string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.states[state]
	delete(s.states, state)
	return ok && state != "" && s.now().Before(until)
}

func (s *Setup) callback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if !s.spend(query.Get("state")) {
		http.Error(w, "this redirect carries no state this setup issued, or one already used; "+
			"start again from the setup page", http.StatusForbidden)
		return
	}
	code := query.Get("code")
	if code == "" {
		http.Error(w, "GitHub redirected back without a code", http.StatusBadRequest)
		return
	}
	conversion, err := Convert(r.Context(), s.HTTP, s.APIURL, code)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	creds, err := Save(s.Dir, conversion, s.WebhookURL, s.APIURL)
	if err != nil {
		http.Error(w, "GitHub created App "+fmt.Sprint(conversion.ID)+" but saving it failed: "+err.Error()+
			". Generate a new private key in its settings, or delete it there and start again.",
			http.StatusInternalServerError)
		return
	}
	// The home App signs people in, and GitHub shows its client secret only now.
	if s.Home && conversion.ClientSecret != "" {
		if err := SaveClientSecret(s.Dir, conversion.ClientSecret); err != nil {
			http.Error(w, "GitHub created App "+fmt.Sprint(conversion.ID)+" but keeping its client secret failed: "+
				err.Error()+". Generate a client secret in its settings for signing in.", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = createdPage.Execute(w, map[string]any{
		"Slug": creds.Slug, "AppID": creds.AppID, "Owner": creds.Owner, "User": creds.OwnerKind == "user",
		"Home": s.Home, "Dir": s.Dir, "Mismatch": granted(conversion, s.wanted()),
		"Install": strings.TrimSuffix(creds.HTMLURL, "/") + "/installations/new",
	})
	select {
	case s.Created <- creds:
	default:
	}
}

// wanted is the manifest this setup asks GitHub for.
func (s *Setup) wanted() Manifest {
	if s.Home {
		return newHomeManifest(s.Name, s.Homepage, s.WebhookURL, s.RedirectURL, s.SignInURL)
	}
	return NewManifest(s.Name, s.Homepage, s.WebhookURL, s.RedirectURL)
}

// granted names any difference between what GitHub created and what was requested.
func granted(c Conversion, want Manifest) string {
	diff := PermissionSet(want.DefaultPermissions).Diff(c.Permissions)
	if got, w := slices.Sorted(slices.Values(c.Events)), slices.Sorted(slices.Values(want.DefaultEvents)); !slices.Equal(got, w) {
		diff = append(diff, fmt.Sprintf("events are %v, requested %v", got, w))
	}
	return strings.Join(diff, "; ")
}

// pageParts are shared by both pages: their style, the account an App is for, and which repositories
// to choose on GitHub's install page, which starts at all of them.
var pageParts = template.Must(template.New("parts").Parse(`
{{define "style"}}<style>
body{font-family:system-ui,sans-serif;max-width:56rem;margin:2rem auto;padding:0 1rem;color:#1f2328;line-height:1.5}
h1{font-size:1.6rem}h2{font-size:1.2rem;margin-top:1.75rem}
dl{display:grid;grid-template-columns:max-content 1fr;gap:.35rem 1rem;margin:1rem 0;padding:.75rem 1rem;
border:1px solid #d0d7de;border-radius:6px;background:#f6f8fa}dt{font-weight:600}dd{margin:0}
table{border-collapse:collapse;width:100%}td,th{border:1px solid #d0d7de;padding:.4rem;text-align:left;vertical-align:top}
td ul{margin:0;padding-left:1.1rem}li{margin:.2rem 0}
button{font-size:1rem;padding:.5rem 1rem}.problem{color:#cf222e}.owner{white-space:nowrap;font-weight:600}
</style>{{end}}
{{define "owner"}}<span class="owner">{{.Owner}}</span>{{end}}
{{define "account"}}<dt>{{if .User}}Personal account{{else}}Organization{{end}}</dt><dd>{{template "owner" .}}</dd>{{end}}
{{define "choose"}}{{if .Home}}the home repository alone, where queries are built and released{{else}}only the repositories ABOM should read{{end}}{{end}}
{{define "refused"}}{{if .Home}} ABOM refuses the home App while it can reach any other repository.{{end}}{{end}}
`))

var createdPage = template.Must(template.Must(pageParts.Clone()).New("created").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Created {{.Slug}} for {{.Owner}}</title>{{template "style"}}</head>
<body>
<h1>Created {{.Slug}} for {{template "owner" .}}</h1>
<dl>
{{template "account" .}}
<dt>App</dt><dd>{{.Slug}}, App {{.AppID}}: ABOM's {{if .Home}}home{{else}}reading{{end}} App</dd>
<dt>Kept in</dt><dd><code>{{.Dir}}</code>. Only your user on this machine can read its private key and secrets.</dd>
</dl>
{{if .Mismatch}}<p class="problem"><strong>GitHub granted something other than what was requested:</strong> {{.Mismatch}}</p>{{end}}
<h2>Next: install it on {{template "owner" .}}</h2>
<ol>
<li>Open <a href="{{.Install}}">{{.Install}}</a>, and check that GitHub's page names {{template "owner" .}}.</li>
<li>Its page starts at <strong>All repositories</strong> of {{template "owner" .}}. Choose <strong>Only select repositories</strong>,
then {{template "choose" .}}, and click <strong>Install</strong>.{{template "refused" .}}</li>
</ol>
<p>You can close this tab. The command that served it has finished.</p>
</body></html>
`))

// setupPage carries no state: its script fetches that from the guarded endpoint, which a forged page cannot.
var setupPage = template.Must(template.Must(pageParts.Clone()).New("setup").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Create {{.Name}} for {{.Owner}}</title>{{template "style"}}</head>
<body>
<h1>Create {{.Name}} for {{template "owner" .}}</h1>
<dl>
{{template "account" .}}
<dt>App</dt><dd>{{.Name}}, ABOM's {{if .Home}}home App. It opens pull requests of query exports in one home
repository, signs people in to ABOM by {{template "owner" .}}'s teams, and makes Copilot requests for query
authoring, billed to {{template "owner" .}}.{{else}}reading App. It reads the repositories it is installed on, and
requests no write access.{{end}} No account but {{template "owner" .}} can install it.</dd>
<dt>Deliveries go to</dt><dd><code>{{.WebhookURL}}</code></dd>
{{if .SignInURL}}<dt>Sign-in returns to</dt><dd><code>{{.SignInURL}}</code></dd>{{end}}
</dl>
<h2>Steps</h2>
<ol>
<li><strong>Continue to GitHub</strong>, below. GitHub's page creates the App for {{template "owner" .}}: check that
it names {{template "owner" .}}, then click <strong>Create GitHub App</strong>. Nothing is created before that click,
which is your approval. GitHub then returns you here.</li>
<li>Install it on {{template "owner" .}}. GitHub's install page starts at <strong>All repositories</strong>: choose
<strong>Only select repositories</strong>, then {{template "choose" .}}.{{template "refused" .}}</li>
</ol>
<h2>Permissions it requests, and nothing else</h2>
<table><thead><tr><th>Permission</th><th>Access</th><th>Needed by</th></tr></thead><tbody>
{{range .Permissions}}<tr><td>{{.Permission}}</td><td>{{.Access}}</td><td><ul>
{{- range .Calls}}<li><code>{{.}}</code></li>{{end}}
{{- range .Events}}<li><code>{{.}}</code> events</li>{{end -}}
</ul></td></tr>
{{end}}</tbody></table>
<p id="events">Events it receives: {{range $i, $e := .Events}}{{if $i}}, {{end}}<code>{{$e}}</code>{{end}}</p>
<p><button id="go" disabled>Continue to GitHub</button></p>
<p id="problem" class="problem" role="alert"></p>
<script>
(async () => {
  const problem = document.getElementById("problem");
  const res = await fetch("/manifest", {method: "POST", headers: {"X-Abom-Control": "1"}});
  if (!res.ok) { problem.textContent = await res.text(); return; }
  const m = await res.json();
  const go = document.getElementById("go");
  go.disabled = false;
  go.onclick = () => {
    const form = document.createElement("form");
    form.method = "post";
    form.action = m.action;
    const input = document.createElement("input");
    input.type = "hidden";
    input.name = "manifest";
    input.value = m.manifest;
    form.appendChild(input);
    document.body.appendChild(form);
    form.submit();
  };
})();
</script>
</body></html>
`))

func (s *Setup) page(w http.ResponseWriter, _ *http.Request) {
	grants, subscriptions := Permissions, Events
	if s.Home {
		grants, subscriptions = homeGrants, HomeEvents
	}
	var events []string
	for _, e := range subscriptions {
		events = append(events, e.Event)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = setupPage.Execute(w, map[string]any{
		"Name": s.Name, "Owner": s.Owner, "User": s.OwnerKind == "user", "Home": s.Home,
		"WebhookURL": s.WebhookURL, "SignInURL": s.SignInURL,
		"Permissions": requestedFrom(grants, subscriptions), "Events": events,
	})
}
