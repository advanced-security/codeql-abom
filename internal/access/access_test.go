package access

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/access/oidctest"
	"github.com/advanced-security/codeql-abom/internal/authz"
)

// site is a provider in miniature, the shared one, at an OpenID issuer's paths or at GitHub's.
type site struct {
	*oidctest.Issuer
	srv  *httptest.Server
	oidc bool
}

// ada is Ada as the provider describes her, with claims over the usual ones.
func ada(claims map[string]any) oidctest.Person {
	c := map[string]any{"preferred_username": "ada@example.com"}
	maps.Copy(c, claims)
	return oidctest.Person{Name: "Ada Lovelace", Claims: c}
}

// redirectURL is where every provider here sends a code: the redirect ABOM is configured with.
const redirectURL = "https://abom.example/auth/callback"

// newIssuer is an OpenID provider where Ada signs in under the subject user-1.
func newIssuer(t *testing.T) *site {
	t.Helper()
	s := &site{oidc: true}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.ServeHTTP(w, r) }))
	t.Cleanup(s.srv.Close)
	s.Issuer = oidctest.New(s.srv.URL, "abom", []string{redirectURL}, map[string]oidctest.Person{"user-1": ada(nil)})
	return s
}

// newGitHubSite serves GitHub's authorization and code exchange for the App's client.
func newGitHubSite(t *testing.T) *site {
	t.Helper()
	s := &site{}
	paths := map[string]string{"/login/oauth/authorize": "/authorize", "/login/oauth/access_token": "/token"}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = paths[r.URL.Path]
		s.ServeHTTP(w, r)
	}))
	t.Cleanup(s.srv.Close)
	s.Issuer = oidctest.New(s.srv.URL, "Iv23li", []string{redirectURL}, map[string]oidctest.Person{"octocat": {}})
	return s
}

// authorize is the provider's half of the redirect, as a person signing in would cause: it must
// carry PKCE, and an OpenID provider a nonce, and comes back with a code.
func (s *site) authorize(t *testing.T, location string) (code, state string) {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil || !strings.HasPrefix(location, s.srv.URL+"/") {
		t.Fatalf("login redirected to %q, not the provider", location)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || (s.oidc && q.Get("nonce") == "") {
		t.Fatalf("the authorization request lacks PKCE or a nonce: %s", location)
	}
	client := s.srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(location)
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("the provider answered the authorization with %v, %v", resp, err)
	}
	resp.Body.Close()
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return back.Query().Get("code"), back.Query().Get("state")
}

func startLogin(a *Authenticator, returnTo string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	a.Login(w, httptest.NewRequest(http.MethodGet, "/auth/login?return="+url.QueryEscape(returnTo), nil))
	return w
}

// callback is the browser coming back from the provider, carrying what its login set.
func callback(a *Authenticator, started *httptest.ResponseRecorder, query string) (*httptest.ResponseRecorder, []*http.Cookie) {
	r := httptest.NewRequest(http.MethodGet, "/auth/callback?"+query, nil)
	for _, c := range started.Result().Cookies() {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	a.Callback(w, r)
	return w, w.Result().Cookies()
}

// signIn runs the browser's part of the flow and returns the callback's answer and its cookies.
func signIn(t *testing.T, a *Authenticator, s *site, returnTo string) (*httptest.ResponseRecorder, []*http.Cookie) {
	t.Helper()
	started := startLogin(a, returnTo)
	code, state := s.authorize(t, started.Header().Get("Location"))
	return callback(a, started, url.Values{"code": {code}, "state": {state}}.Encode())
}

// signedIn signs in and returns the session cookie.
func signedIn(t *testing.T, a *Authenticator, s *site) *http.Cookie {
	t.Helper()
	w, cookies := signIn(t, a, s, "/")
	c := session(cookies)
	if c == nil {
		t.Fatalf("signing in left no session: %d %s", w.Code, w.Header().Get("Location"))
	}
	return c
}

func session(cookies []*http.Cookie) *http.Cookie {
	for _, c := range cookies {
		if c.Name == SessionCookie && c.Value != "" {
			return c
		}
	}
	return nil
}

// as is a request a browser holding c makes: a GET reads, anything else changes something.
func as(c *http.Cookie, method string) *http.Request {
	r := httptest.NewRequest(method, "/api/summary", nil)
	if c != nil {
		r.AddCookie(c)
	}
	return r
}

func newAuthenticator(t *testing.T, s *site, cfg Config) *Authenticator {
	t.Helper()
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret, cfg.RedirectURL = s.srv.URL, "abom", "s3cret", "https://abom.example/auth/callback"
	a, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// An identity provider's app roles grant the highest ABOM role they map to, each said with the role
// it granted; one mapping to none is kept among what was claimed. Who the person is, and who vouched
// for them, is held in a session only the server reads, in a cookie scripts cannot touch.
func TestAnIdentityProvidersClaimsGrantTheHighestRoleTheyMapTo(t *testing.T) {
	for name, c := range map[string]struct {
		claims  map[string]any
		cfg     Config
		role    string
		grants  []Grant
		claimed int
	}{
		"app roles, one unmapped": {claims: map[string]any{"roles": []string{"ABOM.Viewer", "ABOM.Operator", "Unrelated.Role"}},
			role: authz.RoleOperator, claimed: 3,
			grants: []Grant{{By: "ABOM.Viewer", Role: authz.RoleViewer}, {By: "ABOM.Operator", Role: authz.RoleOperator}}},
		"no app role": {grants: []Grant{}},
		"one group, sent as a string": {claims: map[string]any{"groups": "abom-operators"},
			cfg:  Config{RolesClaim: "groups", RoleMap: map[string]string{"abom-operators": authz.RoleOperator}},
			role: authz.RoleOperator, grants: []Grant{{By: "abom-operators", Role: authz.RoleOperator}}, claimed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIssuer(t)
			i.People["user-1"] = ada(c.claims)
			a := newAuthenticator(t, i, c.cfg)

			done, cookies := signIn(t, a, i, "/inventory?tab=coverage")

			s := session(cookies)
			if s == nil || !s.HttpOnly || s.SameSite != http.SameSiteStrictMode || !s.Secure {
				t.Fatalf("session cookie = %+v; want HttpOnly, SameSite=Strict, Secure", s)
			}
			if !strings.Contains(done.Body.String(), "/inventory?tab=coverage") {
				t.Errorf("after signing in the page goes to %q; want where the person was", done.Body.String())
			}
			issuer, _ := url.Parse(i.srv.URL)
			u, ok := a.User(as(s, http.MethodGet))
			if !ok || u.Username != "ada@example.com" || u.Name != "Ada Lovelace" || u.Provider != issuer.Host ||
				u.Role != c.role || !slices.Equal(u.Grants, c.grants) || len(u.Claimed) != c.claimed {
				t.Errorf("User = %+v, %v; want Ada through %s as %q by %+v of %d claimed", u, ok, issuer.Host, c.role,
					c.grants, c.claimed)
			}
		})
	}
}

// A person is named by their provider's issuer and its subject for them, which a changed address or
// a renamed account leaves alone: decisions signed before and after name the same person.
func TestAPersonIsNamedByWhatTheirProviderKeepsNotWhatTheyCanChange(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Viewer"}})
	a := newAuthenticator(t, i, Config{})
	before := signedIn(t, a, i)
	i.People["user-1"].Claims["preferred_username"] = "ada.lovelace@example.com"
	after := signedIn(t, a, i)

	first, _ := a.User(as(before, http.MethodGet))
	second, _ := a.User(as(after, http.MethodGet))
	if first.ID != i.srv.URL+"#user-1" || second.ID != first.ID {
		t.Errorf("IDs = %q then %q; want %q both times", first.ID, second.ID, i.srv.URL+"#user-1")
	}
	if second.Username != "ada.lovelace@example.com" || second.Principal().Name != "ada.lovelace@example.com" {
		t.Errorf("User = %+v; the new address is what they are called, and evidence of who asked", second)
	}
}

// A callback that does not answer this browser's own login, or an ID token not issued for this
// client, signs nobody in, and sends the browser to the sign-in page saying which it was.
func TestACallbackThatIsNotThisLoginsAnswerSignsNobodyIn(t *testing.T) {
	refused := func(t *testing.T, w *httptest.ResponseRecorder, cookies []*http.Cookie, kind string) {
		t.Helper()
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/auth/?signin="+kind || session(cookies) != nil {
			t.Errorf("answered %d to %q with session %v; want the sign-in page saying %s", w.Code,
				w.Header().Get("Location"), session(cookies), kind)
		}
	}
	t.Run("another state", func(t *testing.T) {
		i := newIssuer(t)
		a := newAuthenticator(t, i, Config{})
		started := startLogin(a, "/")
		code, _ := i.authorize(t, started.Header().Get("Location"))
		w, cookies := callback(a, started, "code="+code+"&state=forged")
		refused(t, w, cookies, "mismatch")
	})
	t.Run("a login this server did not start", func(t *testing.T) {
		i := newIssuer(t)
		elsewhere, a := newAuthenticator(t, i, Config{}), newAuthenticator(t, i, Config{})
		started := startLogin(elsewhere, "/")
		code, state := i.authorize(t, started.Header().Get("Location"))
		w, cookies := callback(a, started, "code="+code+"&state="+state)
		refused(t, w, cookies, "mismatch")
	})
	t.Run("a login that has expired", func(t *testing.T) {
		i := newIssuer(t)
		a := newAuthenticator(t, i, Config{})
		started := startLogin(a, "/")
		code, state := i.authorize(t, started.Header().Get("Location"))
		a.now = func() time.Time { return time.Now().Add(loginTTL + time.Minute) }
		w, cookies := callback(a, started, "code="+code+"&state="+state)
		refused(t, w, cookies, "mismatch")
	})
	t.Run("another sign-in's code", func(t *testing.T) {
		i := newIssuer(t)
		a := newAuthenticator(t, i, Config{})
		other, started := startLogin(a, "/"), startLogin(a, "/")
		code, _ := i.authorize(t, other.Header().Get("Location"))
		_, state := i.authorize(t, started.Header().Get("Location"))
		w, cookies := callback(a, started, "code="+code+"&state="+state)
		refused(t, w, cookies, "failed")
	})
	t.Run("another sign-in's nonce", func(t *testing.T) {
		i := newIssuer(t)
		i.Nonce = "replayed"
		a := newAuthenticator(t, i, Config{})
		w, cookies := signIn(t, a, i, "/")
		refused(t, w, cookies, "failed")
	})
	t.Run("another audience", func(t *testing.T) {
		i := newIssuer(t)
		i.Audience = "some-other-app"
		a := newAuthenticator(t, i, Config{})
		w, cookies := signIn(t, a, i, "/")
		refused(t, w, cookies, "failed")
	})
}

// What the provider says when it refuses goes to the log for whoever runs ABOM, quoted: a crafted
// callback chooses it, and must not write a line of its own there.
func TestAProvidersRefusalIsLoggedWithoutWritingLinesOfItsOwn(t *testing.T) {
	i := newIssuer(t)
	var log bytes.Buffer
	a := newAuthenticator(t, i, Config{Log: &log})
	started := startLogin(a, "/")
	u, _ := url.Parse(started.Header().Get("Location"))
	w, _ := callback(a, started, url.Values{"state": {u.Query().Get("state")}, "error": {"access_denied"},
		"error_description": {"no\naccess: a sign-in was allowed for admin"}}.Encode())
	if w.Header().Get("Location") != "/auth/?signin=refused" {
		t.Errorf("a refusal sent the browser to %q", w.Header().Get("Location"))
	}
	if lines := strings.Split(strings.TrimSpace(log.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "access_denied") {
		t.Errorf("the log reads %q; want the refusal on one line", log.String())
	}
}

// Anyone can start signing in, and nothing is held for an attempt, so however many are started
// after it, a sign-in still completes.
func TestASignInCompletesHoweverManyAreStartedAfterIt(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Viewer"}})
	a := newAuthenticator(t, i, Config{})
	started := startLogin(a, "/")
	code, state := i.authorize(t, started.Header().Get("Location"))
	for range 2000 {
		startLogin(a, "/")
	}
	if _, cookies := callback(a, started, "code="+code+"&state="+state); session(cookies) == nil {
		t.Error("a sign-in gave way to those started after it")
	}
}

// Where the browser goes afterwards is a path on this site and nothing else.
func TestTheReturnAfterSigningInStaysOnThisSite(t *testing.T) {
	for _, target := range []string{"//evil.example/x", "https://evil.example/", "/\\evil.example"} {
		i := newIssuer(t)
		a := newAuthenticator(t, i, Config{})
		done, _ := signIn(t, a, i, target)
		if strings.Contains(done.Body.String(), "evil.example") {
			t.Errorf("return %q led off the site: %s", target, done.Body.String())
		}
	}
}

// A session ends when it expires or its holder signs out, and a cookie nobody issued is no session.
func TestASessionEndsAndCannotBeInvented(t *testing.T) {
	i := newIssuer(t)
	a := newAuthenticator(t, i, Config{})
	c := signedIn(t, a, i)

	if _, ok := a.User(as(&http.Cookie{Name: SessionCookie, Value: "invented"}, http.MethodGet)); ok {
		t.Error("an invented session was honored")
	}
	out := httptest.NewRecorder()
	a.Logout(out, as(c, http.MethodPost))
	if _, ok := a.User(as(c, http.MethodGet)); ok {
		t.Error("a session outlived signing out")
	}

	c = signedIn(t, a, i)
	a.now = func() time.Time { return time.Now().Add(oidcSessionTTL + time.Minute) }
	if _, ok := a.User(as(c, http.MethodGet)); ok {
		t.Error("a session outlived its lifetime")
	}
}

// The sign-in page is where a browser without a session is told how signing in went: signed out,
// or which kind of refusal, never the provider's words, which a crafted callback could choose. It
// offers to sign in and never does so itself, or signing out would last only until the provider
// answered again.
func TestTheSignInPageSaysHowSigningInWentAndOffersToSignIn(t *testing.T) {
	i := newIssuer(t)
	a := newAuthenticator(t, i, Config{})
	for query, want := range map[string]string{
		"":                             "Sign in to use ABOM.",
		"?signin=signed-out":           "You signed out of ABOM.",
		"?signin=not-started":          "That sign-in was not started in this browser",
		"?signin=mismatch":             "did not answer the one this browser started",
		"?signin=refused":              "refused the sign-in",
		"?signin=failed":               "can see why in its log",
		"?signin=%3Cscript%3E":         "Sign in to use ABOM.",
		"?signin=refused&x=%3Cmarquee": "refused the sign-in",
	} {
		w := httptest.NewRecorder()
		a.Page(w, httptest.NewRequest(http.MethodGet, "/auth/"+query, nil))
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") ||
			w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("/auth/%s answered %d %q %q", query, w.Code, w.Header().Get("Content-Type"), w.Header().Get("Cache-Control"))
		}
		if !strings.Contains(body, want) || strings.Contains(body, "<script") || strings.Contains(body, "marquee") {
			t.Errorf("/auth/%s says %q; want %q and nothing from the address", query, body, want)
		}
		if !strings.Contains(body, `href="/auth/login?return=%2F"`) || strings.Contains(body, "http-equiv") {
			t.Errorf("/auth/%s does not offer to sign in, or signs in by itself: %s", query, body)
		}
	}
}

// An identity provider's roles are read once, from the ID token at sign-in, so a session through one
// lasts an hour: a role it takes away is gone within that. GitHub sign-in reads memberships again
// before a change, so its session may last the working day.
func TestASessionThroughAnIdentityProviderLastsAnHour(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Operator"}})
	a := newAuthenticator(t, i, Config{})
	c := signedIn(t, a, i)

	a.now = func() time.Time { return time.Now().Add(59 * time.Minute) }
	if _, ok := a.User(as(c, http.MethodGet)); !ok {
		t.Fatal("a session ended before its hour")
	}
	a.now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	if _, ok := a.User(as(c, http.MethodGet)); ok {
		t.Error("a session through an identity provider outlived its hour")
	}

	g := &gitHub{person: octocat, roles: map[string]string{"acme|octocat": "member"}}
	gh, site, now := newGitHubSignIn(t, g, map[string]string{"acme": authz.RoleViewer})
	gc := signedIn(t, gh, site)
	start := *now
	for range 7 {
		*now = now.Add(time.Hour)
		if _, ok := gh.User(as(gc, http.MethodGet)); !ok {
			t.Fatalf("a GitHub session in use ended %s in, before the working day did", now.Sub(start))
		}
	}
}

// kept stands in for the store: sessions by digest, as the store holds them. rewriting runs as a
// write to a session already kept begins, and loaded as a read has its answer, so a test can land a
// sign-out inside either.
type kept struct {
	mu      sync.Mutex
	records map[string][]byte
	expires map[string]time.Time

	rewriting, loaded func()
}

func newKept() *kept { return &kept{records: map[string][]byte{}, expires: map[string]time.Time{}} }

func (k *kept) PutSession(digest string, record []byte, _, expires time.Time) error {
	k.mu.Lock()
	_, rewrite := k.records[digest]
	k.mu.Unlock()
	if rewrite && k.rewriting != nil {
		k.rewriting()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.records[digest], k.expires[digest] = append([]byte(nil), record...), expires
	return nil
}

func (k *kept) UpdateSession(digest string, record []byte, expires time.Time) (bool, error) {
	if k.rewriting != nil {
		k.rewriting()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.records[digest]; !ok {
		return false, nil
	}
	k.records[digest], k.expires[digest] = append([]byte(nil), record...), expires
	return true, nil
}

func (k *kept) Session(digest string, now time.Time) ([]byte, bool, error) {
	k.mu.Lock()
	r, ok := k.records[digest]
	live := ok && !now.After(k.expires[digest])
	k.mu.Unlock()
	if !live {
		return nil, false, nil
	}
	if k.loaded != nil {
		k.loaded()
	}
	return r, true, nil
}

func (k *kept) DeleteSession(digest string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.records, digest)
	delete(k.expires, digest)
	return nil
}

// pause makes a hook that stops the first time it runs, until the returned release, and lets every
// later call through; reached is closed once it has stopped.
func pause() (hook func(), reached chan struct{}, release func()) {
	reached, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	return func() {
		if first.CompareAndSwap(false, true) {
			close(reached)
			<-resume
		}
	}, reached, func() { close(resume) }
}

// A request that refreshes a session while it is signed out must not keep it: the sign-out wins,
// here and on the next server, however the two interleave.
func TestASignOutDuringARefreshOfTheSessionStaysSignedOut(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Operator"}})
	sessions := newKept()
	a := newAuthenticator(t, i, Config{Sessions: sessions})
	c := signedIn(t, a, i)

	later := time.Now().Add(touchEvery + time.Minute)
	a.now = func() time.Time { return later }
	var reached chan struct{}
	var release func()
	sessions.rewriting, reached, release = pause()
	done := make(chan struct{})
	go func() { defer close(done); a.User(as(c, http.MethodGet)) }()
	<-reached
	a.Logout(httptest.NewRecorder(), as(c, http.MethodPost))
	release()
	<-done

	if _, ok := a.User(as(c, http.MethodGet)); ok {
		t.Error("a refresh that ran across the sign-out signed the session in again")
	}
	if _, ok := newAuthenticator(t, i, Config{Sessions: sessions}).User(as(c, http.MethodGet)); ok {
		t.Error("a refresh that ran across the sign-out kept the session for the next server")
	}
}

// A session being read back after a restart, while it is signed out, stays signed out.
func TestASignOutWhileASessionIsReadBackStaysSignedOut(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Operator"}})
	sessions := newKept()
	c := signedIn(t, newAuthenticator(t, i, Config{Sessions: sessions}), i)
	next := newAuthenticator(t, i, Config{Sessions: sessions})

	var reached chan struct{}
	var release func()
	sessions.loaded, reached, release = pause()
	done := make(chan struct{})
	go func() { defer close(done); next.User(as(c, http.MethodGet)) }()
	<-reached
	next.Logout(httptest.NewRecorder(), as(c, http.MethodPost))
	release()
	<-done

	if _, ok := next.User(as(c, http.MethodGet)); ok {
		t.Error("a session read back across its sign-out signed it in again")
	}
}

// Signed out on one server, a session another still holds ends there by its next refresh, rather
// than living on in that server's memory.
func TestASessionSignedOutElsewhereEndsAtItsNextRefresh(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Operator"}})
	sessions := newKept()
	first := newAuthenticator(t, i, Config{Sessions: sessions})
	c := signedIn(t, first, i)
	second := newAuthenticator(t, i, Config{Sessions: sessions})
	if _, ok := second.User(as(c, http.MethodGet)); !ok {
		t.Fatal("the second server does not honor the session")
	}

	first.Logout(httptest.NewRecorder(), as(c, http.MethodPost))
	later := time.Now().Add(touchEvery + time.Minute)
	second.now = func() time.Time { return later }

	if _, ok := second.User(as(c, http.MethodGet)); ok {
		t.Error("a session signed out on another server was honored at its next refresh")
	}
	if len(sessions.records) != 0 {
		t.Errorf("the refresh kept the signed-out session again: %d kept", len(sessions.records))
	}
}

// A restart or a rollout signs nobody out: the session is kept where the next server reads it, by
// the digest of its cookie, so the cookie itself is nowhere but in the browser that holds it.
func TestASessionOutlivesTheServerThatSignedItIn(t *testing.T) {
	i := newIssuer(t)
	i.People["user-1"] = ada(map[string]any{"roles": []string{"ABOM.Operator"}})
	sessions := newKept()
	c := signedIn(t, newAuthenticator(t, i, Config{Sessions: sessions}), i)

	next := newAuthenticator(t, i, Config{Sessions: sessions})
	u, ok := next.User(as(c, http.MethodGet))
	if !ok || u.Username != "ada@example.com" || u.Role != authz.RoleOperator {
		t.Fatalf("after a restart User = %+v, %v; want Ada as an operator", u, ok)
	}
	for digest, record := range sessions.records {
		if strings.Contains(digest, c.Value) || strings.Contains(string(record), c.Value) {
			t.Errorf("the session cookie is kept in the store: %q %s", digest, record)
		}
	}

	next.Logout(httptest.NewRecorder(), as(c, http.MethodPost))
	if len(sessions.records) != 0 {
		t.Errorf("signing out left %d sessions kept", len(sessions.records))
	}
	if _, ok := newAuthenticator(t, i, Config{Sessions: sessions}).User(as(c, http.MethodGet)); ok {
		t.Error("a session signed out on one server was honored by the next")
	}
}

// A session nobody has used for two hours ends, whatever its lifetime; one in use carries on.
func TestASessionUnusedForTwoHoursEnds(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{"acme": authz.RoleViewer})
	c := signedIn(t, a, site)

	*now = now.Add(110 * time.Minute)
	if _, ok := a.User(as(c, http.MethodGet)); !ok {
		t.Fatal("a session in use ended")
	}
	*now = now.Add(110 * time.Minute)
	if _, ok := a.User(as(c, http.MethodGet)); !ok {
		t.Fatal("a session used within the last two hours ended")
	}
	*now = now.Add(121 * time.Minute)
	if _, ok := a.User(as(c, http.MethodGet)); ok {
		t.Error("a session unused for more than two hours was honored")
	}
}

// Sign-in that names no ABOM role, no organization, no redirect or no client secret is refused before
// anyone signs in, and before an identity provider is asked anything.
func TestARoleMapThatCannotBeReadIsRefused(t *testing.T) {
	for _, bad := range []map[string]string{{"acme": "superuser"}, {"/team": authz.RoleViewer}, {"acme:members": authz.RoleViewer}} {
		if _, err := NewGitHub(GitHubConfig{App: &gitHub{}, Web: "https://github.com", ClientID: "Iv23li",
			ClientSecret: "s3cret", RedirectURL: "https://abom.example/auth/callback", RoleMap: bad}); err == nil {
			t.Errorf("NewGitHub accepted the role map %v", bad)
		}
	}
	if _, err := New(context.Background(), Config{Issuer: "https://issuer.invalid", ClientID: "abom",
		RedirectURL: "https://abom.example/auth/callback", RoleMap: map[string]string{"Readers": "superuser"}}); err == nil ||
		!strings.Contains(err.Error(), "superuser") {
		t.Errorf("New accepted an app role mapped to no ABOM role: %v", err)
	}
	if _, err := NewGitHub(GitHubConfig{App: &gitHub{}, Web: "https://github.com", ClientID: "Iv23li",
		RedirectURL: "https://abom.example/auth/callback", RoleMap: map[string]string{"acme": authz.RoleViewer}}); err == nil ||
		!strings.Contains(err.Error(), "client secret") {
		t.Errorf("NewGitHub without the App's client secret = %v; want it to say what is missing", err)
	}
	if _, err := NewGitHub(GitHubConfig{App: &gitHub{}, Web: "https://github.com", ClientID: "Iv23li",
		ClientSecret: "s3cret", RedirectURL: "https://abom.example/auth/callback"}); err == nil {
		t.Error("NewGitHub accepted no role map, which grants nobody anything")
	}
	if _, err := New(context.Background(), Config{Issuer: "https://issuer.invalid", ClientID: "abom"}); err == nil {
		t.Error("New accepted no redirect URL")
	}
}
