// Package access signs people in, through an OpenID Connect provider or through GitHub with ABOM's
// own App, and holds who they are and the ABOM role they hold, server-side, for the session.
package access

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/advanced-security/codeql-abom/internal/audit"
	"github.com/advanced-security/codeql-abom/internal/authz"
)

// defaultRoleMap reads Entra app role values, as an app registration defines them, as ABOM roles.
var defaultRoleMap = map[string]string{
	"ABOM.Viewer": authz.RoleViewer, "ABOM.Analyst": authz.RoleAnalyst, "ABOM.Operator": authz.RoleOperator, "ABOM.Admin": authz.RoleAdmin,
}

// Cookie names. The session is Strict; the login's own state rides Lax, because the provider's
// redirect back is a cross-site navigation and a Strict cookie would not come with it.
const (
	SessionCookie = "abom_session"
	loginCookie   = "abom_login"
)

// How long a session lasts without signing in again. An identity provider's roles are read once,
// from the ID token, so a session through one is short enough that a role it takes away is gone
// within the hour; GitHub sign-in reads memberships again before a change, so its lasts the day.
const (
	oidcSessionTTL   = time.Hour
	githubSessionTTL = 8 * time.Hour
)

const loginTTL = 10 * time.Minute

// A session nobody has used for the idle limit ends whatever its lifetime. When it was last used is
// written, and what another server recorded read back, at most every touchEvery, so following a
// session does not rewrite it on every request.
const (
	defaultIdle = 15 * time.Minute
	// minIdle is the shortest idle limit use can be seen within: the page reports it at most every half
	// minute, and the server records it at most every quarter of the limit, up to a minute.
	minIdle    = 3 * time.Minute
	touchEvery = time.Minute
)

// SessionStore keeps sessions where a restart or a rollout does not reach: an opaque record by the
// digest of the session cookie, never the cookie, so a copy of what is kept signs nobody in.
type SessionStore interface {
	PutSession(digest string, record []byte, now, expires time.Time) error
	// UpdateSession rewrites a session only while it is still kept, and reports whether it was.
	UpdateSession(digest string, record []byte, expires time.Time) (bool, error)
	Session(digest string, now time.Time) ([]byte, bool, error)
	DeleteSession(digest string) error
}

// maxReturn bounds where a browser returns to, which its login cookie carries.
const maxReturn = 2048

// Config names the provider and this client registration with it.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	// RedirectURL is this deployment's /auth/callback as registered with the provider; its scheme
	// decides whether cookies are Secure, and its host is the one this deployment answers on.
	RedirectURL string
	// RolesClaim is the ID token claim holding app roles; empty is "roles", which is Entra's.
	RolesClaim string
	// RoleMap reads claim values as ABOM roles; nil is defaultRoleMap.
	RoleMap map[string]string
	// Idle is how long a session nobody uses lasts; zero is 15 minutes.
	Idle time.Duration
	// Sessions keeps who is signed in across restarts; nil holds them in memory alone.
	Sessions SessionStore
	// Log is where a refused sign-in's own reason goes; the browser is told only which kind it was.
	Log io.Writer
}

// User is a person signed in, as the provider vouched for them.
type User struct {
	// ID is how decisions name the person: the provider's issuer and its subject for them, which a
	// changed address or a renamed account leaves alone.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Username is what the provider calls them: a user principal name, a preferred username or an
	// email address, or a GitHub login.
	Username string `json:"username"`
	// Role is the highest ABOM role their app roles grant; empty is none.
	Role string `json:"role"`
	// Claimed is what the provider sent that the role map names: app roles or groups, or the
	// memberships GitHub confirmed.
	Claimed []string `json:"claimed"`
	// Grants are the claims that granted a role, each with the role it granted; Role is the highest.
	Grants  []Grant   `json:"grants"`
	Expires time.Time `json:"expires"`
	// Provider is who vouched for them, as a sentence names it: GitHub, or the issuer's host.
	Provider string `json:"provider"`
}

// Grant is one claim or membership and the ABOM role it granted.
type Grant struct {
	By   string `json:"by"`
	Role string `json:"role"`
}

// Called is how a sentence names the person.
func (u User) Called() string { return cmp.Or(u.Username, u.Name, u.ID) }

// Principal is the person as a decision names them: by ID, with what they were called as evidence.
func (u User) Principal() authz.Principal { return authz.SignedIn(u.ID, u.Called()) }

// login is one attempt to sign in. Its own cookie carries it under the server's MAC, so nothing is
// held for an attempt and however many anybody starts, none gives way to another.
type login struct {
	State    string    `json:"s"`
	Nonce    string    `json:"n"`
	Verifier string    `json:"v"`
	ReturnTo string    `json:"r"`
	Expires  time.Time `json:"e"`
}

// provider is who vouches for a person: an OpenID Connect issuer, or GitHub through ABOM's App.
type provider interface {
	// authorizeURL is where the browser goes to sign in, for one attempt.
	authorizeURL(l login) string
	// identify completes an attempt from the code the browser came back with.
	identify(ctx context.Context, code string, l login) (User, error)
	// reread reads a person's role again; false where a provider's roles cannot change under a session.
	reread(ctx context.Context, u User) (role string, rereads bool, err error)
	// name is the provider as a sentence names it.
	name() string
}

type held struct {
	user User
	// roleAt is when the role was last read, usedAt when the session was last used, and checkedAt when
	// this server last read back what another recorded.
	roleAt, usedAt, checkedAt time.Time
	// asked orders reads of the role by when they were asked, and changes counts what changed here:
	// neither is kept, so a server reading the session back starts both again.
	asked, changes uint64
}

// roleRead is the reads of one session's role under way here, and closed once none is.
type roleRead struct {
	n    int
	done chan struct{}
}

// keptSession is a held session as the store keeps it.
type keptSession struct {
	User   User      `json:"user"`
	RoleAt time.Time `json:"roleAt"`
	UsedAt time.Time `json:"usedAt"`
}

// Authenticator runs the authorization code flow with PKCE as a backend for the interface: tokens
// never reach the browser, which holds only an opaque session cookie.
type Authenticator struct {
	provider provider
	redirect string
	secure   bool
	ttl      time.Duration
	// refresh is how old a role may be before a request reads it again.
	refresh time.Duration
	// idle is how long a session nobody uses lasts, and every how often use is written and read back.
	idle, every time.Duration
	// changed reports membership changes, after which every role read earlier is read again.
	changed RolesChanged
	// noGrant says why someone nothing grants a role was not signed in.
	noGrant string
	log     io.Writer
	now     func() time.Time
	keep    SessionStore
	// mac is the key a login cookie is sealed with, this process's own.
	mac []byte

	mu       sync.Mutex
	sessions map[string]held
	// ended counts sessions forgotten here, so a session read back while one ended is read again.
	ended uint64
	// why is why each session ended here, by its digest, for as long as its cookie can be presented.
	why map[string]endedSession
	// asks numbers each read of a role as it is asked.
	asks uint64
	// reads are the reads of a role under way here, by session.
	reads map[string]*roleRead
}

func authenticate(p provider, redirectURL string, ttl, refresh, idle time.Duration, keep SessionStore, log io.Writer) (*Authenticator, error) {
	redirect, err := url.Parse(redirectURL)
	if err != nil || redirect.Host == "" {
		return nil, fmt.Errorf("access: %q is not an absolute redirect URL", redirectURL)
	}
	mac := make([]byte, 32)
	if _, err := rand.Read(mac); err != nil {
		return nil, err
	}
	if idle <= 0 {
		idle = defaultIdle
	}
	if idle < minIdle {
		return nil, fmt.Errorf("access: an idle limit of %s is shorter than %s: the page reports use at most every "+
			"half minute, so somebody using ABOM could be signed out as idle", idle, minIdle)
	}
	return &Authenticator{provider: p, redirect: redirectURL, secure: redirect.Scheme == "https", ttl: ttl,
		refresh: refresh, idle: idle, every: min(touchEvery, idle/4), keep: keep, log: log, now: time.Now, mac: mac,
		sessions: map[string]held{}, why: map[string]endedSession{}, reads: map[string]*roleRead{}}, nil
}

// roles refuses a role map naming no ABOM role, rather than read it as granting nothing.
func roles(m map[string]string) error {
	for key, role := range m {
		if authz.Rank(role) == 0 {
			return fmt.Errorf("access: %s=%s names no ABOM role; use viewer, analyst, operator or admin", key, role)
		}
	}
	return nil
}

// oidcProvider signs people in through an OpenID Connect issuer, whose ID token carries their roles.
type oidcProvider struct {
	issuer     string
	oauth      oauth2.Config
	verifier   *oidc.IDTokenVerifier
	rolesClaim string
	roleMap    map[string]string
}

// New discovers the provider and readies the client. A role map naming no ABOM role is refused here,
// before the provider is asked anything.
func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("access: an issuer, a client ID and a redirect URL are required")
	}
	if err := roles(cfg.RoleMap); err != nil {
		return nil, err
	}
	discovered, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("access: discovering %s: %w", cfg.Issuer, err)
	}
	issuer, _ := url.Parse(cfg.Issuer)
	p := &oidcProvider{
		issuer: cmp.Or(issuer.Host, cfg.Issuer),
		oauth: oauth2.Config{ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, RedirectURL: cfg.RedirectURL,
			Endpoint: discovered.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "profile", "email"}},
		verifier:   discovered.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		rolesClaim: cmp.Or(cfg.RolesClaim, "roles"),
		roleMap:    cfg.RoleMap,
	}
	if p.roleMap == nil {
		p.roleMap = defaultRoleMap
	}
	return authenticate(p, cfg.RedirectURL, oidcSessionTTL, 0, cfg.Idle, cfg.Sessions, cfg.Log)
}

// Host is the name this deployment answers on, from its redirect URL.
func (a *Authenticator) Host() string {
	u, _ := url.Parse(a.redirect)
	return u.Host
}

func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Login sends the browser to the provider, carrying this attempt's state, nonce and verifier in a
// cookie only this server can have sealed.
func (a *Authenticator) Login(w http.ResponseWriter, r *http.Request) {
	l := login{State: random(), Nonce: random(), Verifier: oauth2.GenerateVerifier(),
		ReturnTo: localPath(r.URL.Query().Get("return")), Expires: a.now().Add(loginTTL)}
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Value: a.seal(l), Path: "/auth/", MaxAge: int(loginTTL.Seconds()),
		HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, a.provider.authorizeURL(l), http.StatusFound)
}

// seal is a login as its cookie carries it: the attempt, then its MAC.
func (a *Authenticator) seal(l login) string {
	body, _ := json.Marshal(l)
	payload := base64.RawURLEncoding.EncodeToString(body)
	return payload + "." + base64.RawURLEncoding.EncodeToString(a.sum(payload))
}

func (a *Authenticator) sum(payload string) []byte {
	m := hmac.New(sha256.New, a.mac)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// opened is the login a cookie carries, when this server sealed it and it has not expired.
func (a *Authenticator) opened(cookie string) (login, bool) {
	payload, mac, ok := strings.Cut(cookie, ".")
	sum, err := base64.RawURLEncoding.DecodeString(mac)
	if !ok || err != nil || !hmac.Equal(sum, a.sum(payload)) {
		return login{}, false
	}
	body, err := base64.RawURLEncoding.DecodeString(payload)
	var l login
	if err != nil || json.Unmarshal(body, &l) != nil || a.now().After(l.Expires) {
		return login{}, false
	}
	return l, true
}

func (o *oidcProvider) authorizeURL(l login) string {
	return o.oauth.AuthCodeURL(l.State, oidc.Nonce(l.Nonce), oauth2.S256ChallengeOption(l.Verifier))
}

// identify exchanges the code with this attempt's verifier; the ID token must verify for this client
// and carry the attempt's nonce.
func (o *oidcProvider) identify(ctx context.Context, code string, l login) (User, error) {
	token, err := o.oauth.Exchange(ctx, code, oauth2.VerifierOption(l.Verifier))
	if err != nil {
		return User{}, fmt.Errorf("the code could not be exchanged: %w", err)
	}
	raw, _ := token.Extra("id_token").(string)
	idToken, err := o.verifier.Verify(ctx, raw)
	if err != nil {
		return User{}, fmt.Errorf("the provider's ID token does not verify: %w", err)
	}
	if idToken.Nonce != l.Nonce {
		return User{}, errors.New("the provider's ID token answers another sign-in")
	}
	return o.user(idToken)
}

// reread is never possible: the roles are the ID token's, read once at sign-in.
func (o *oidcProvider) reread(context.Context, User) (string, bool, error) { return "", false, nil }

func (o *oidcProvider) name() string { return o.issuer }

// Callback completes a login: the state must be this browser's, the code is exchanged with its
// verifier, and the ID token must verify for this client and carry the login's nonce.
func (a *Authenticator) Callback(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(loginCookie)
	if err != nil {
		a.refuse(w, r, "not-started", "no sign-in was started in this browser")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Path: "/auth/", MaxAge: -1, HttpOnly: true, Secure: a.secure})
	l, ok := a.opened(cookie.Value)
	if !ok || r.URL.Query().Get("state") != l.State {
		a.refuse(w, r, "mismatch", "the callback does not answer the sign-in started here")
		return
	}
	// Quoted: whoever crafts the callback chooses these, and they must not write lines of their own.
	if problem := r.URL.Query().Get("error"); problem != "" {
		a.refuse(w, r, "refused", fmt.Sprintf("the provider refused the sign-in: %q %q", problem,
			r.URL.Query().Get("error_description")))
		return
	}
	// A role is as old as the first membership read: a change reported while the rest are read is newer.
	readFrom := a.now()
	u, err := a.provider.identify(r.Context(), r.URL.Query().Get("code"), l)
	if errors.As(err, new(noGrant)) {
		a.refuse(w, r, "no-role", err.Error())
		return
	}
	if errors.Is(err, errNeverExpires) {
		a.refuse(w, r, "token-never-expires", err.Error())
		return
	}
	if err != nil {
		a.refuse(w, r, "failed", err.Error())
		return
	}
	now := a.now()
	u.Expires, u.Provider = now.Add(a.ttl), a.provider.name()
	id := random()
	a.begin(id, held{user: u, roleAt: readFrom, usedAt: now, checkedAt: now})
	// No Max-Age: the browser forgets the session when it closes.
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: id, Path: "/", HttpOnly: true, Secure: a.secure,
		SameSite: http.SameSiteStrictMode})
	// A page that navigates on, rather than a redirect, so the Strict cookie goes with the next
	// request: a redirect would still count as the provider's cross-site navigation.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	target := html.EscapeString(l.ReturnTo)
	fmt.Fprintf(w, `<!doctype html><meta http-equiv="refresh" content="0;url=%s"><a href="%s">Continue to ABOM</a>`, target, target)
}

// refuse sends the browser to the sign-in page, which says only which kind of failure it was; the
// reason goes to the log, where a crafted callback cannot write it onto the page.
func (a *Authenticator) refuse(w http.ResponseWriter, r *http.Request, kind, reason string) {
	if a.log != nil {
		fmt.Fprintf(a.log, "access: a sign-in was refused (%s): %s\n", kind, reason)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/auth/?signin="+kind, http.StatusFound)
}

// Page says where signing in stands for a browser with no session, and offers to sign in. It never
// signs in by itself, or signing out would last only until the provider answered again.
func (a *Authenticator) Page(w http.ResponseWriter, r *http.Request) {
	said := "Sign in to continue."
	switch r.URL.Query().Get("signin") {
	case "signed-out":
		said = "You signed out. You may still be signed in to " + a.provider.name() +
			", which can sign you in again without asking."
	case "not-started":
		said = "That sign-in was not started in this browser, so it was not used."
	case "mismatch":
		said = "That sign-in did not answer the one this browser started, so it was not used."
	case "refused":
		said = a.provider.name() + " refused the sign-in."
	case "failed":
		said = "The sign-in could not be completed; whoever runs ABOM can see why in its log."
	case "no-role":
		said = cmp.Or(a.noGrant, "Nothing grants you a role, so you were not signed in.")
	case "idle":
		said = "Your session ended because nobody used it for " + spoken(a.idle) + "."
	case "expired":
		said = "Your session ended because it reached its " + hyphenated(a.ttl) + " limit."
	case "role-gone":
		said = "Nothing grants you a role any longer, so your session ended."
	case "ended":
		said = "Your session ended."
	case "token-never-expires":
		said = "The sign-in was refused: this deployment's GitHub App issues sign-in tokens that never expire. " +
			"Whoever runs it turns on Expire user authorization tokens in the App's settings."
	}
	back := url.QueryEscape(localPath(r.URL.Query().Get("return")))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, signInPage, html.EscapeString(said), html.EscapeString(back), html.EscapeString(a.provider.name()))
}

// spoken is a duration as a person says it: "15 minutes", "1 hour", "2 hours".
func spoken(d time.Duration) string {
	n, unit := int(d/time.Minute), "minute"
	if d >= time.Hour && d%time.Hour == 0 {
		n, unit = int(d/time.Hour), "hour"
	}
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

// hyphenated is a duration before a noun: "8-hour", "90-minute".
func hyphenated(d time.Duration) string {
	n, unit, _ := strings.Cut(spoken(d), " ")
	return n + "-" + strings.TrimSuffix(unit, "s")
}

// signInPage stands alone: the interface's own styles need a session, like everything it serves. It
// opens with the interface's heading, GitHub's mark then the product's name, so it reads as the same
// product. The mark is the one the bar draws (ui/Layout/Brand.razor), unaltered, in the scheme's
// black or white, with a quarter of its size clear around it, as GitHub's logo guidelines ask.
const signInPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in to Actions Bill of Materials</title>
<style>
:root { color-scheme: light dark; font-family: system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; }
body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: Canvas; color: CanvasText; }
main { max-width: 32rem; padding: 2rem; text-align: center; }
h1 { --mark: 2.5rem; display: flex; align-items: center; justify-content: center; gap: calc(var(--mark) / 4 * 1.5);
     margin: 0 0 1.25rem; font-size: 1.5rem; font-weight: 600; }
h1 svg { display: block; flex-shrink: 0; width: var(--mark); height: var(--mark); margin: calc(var(--mark) / 4);
         margin-right: 0; fill: CanvasText; }
h1 span { display: flex; align-items: baseline; gap: 0.75rem; }
h1 small { font-size: 0.875rem; font-weight: 400; opacity: 0.72; }
p { margin: 0 0 1.5rem; line-height: 1.5; }
a { display: inline-block; padding: 0.5rem 1.25rem; border-radius: 6px; background: #1f6feb; color: #fff;
    font-weight: 600; text-decoration: none; }
a:focus-visible { outline: 2px solid #1f6feb; outline-offset: 2px; }
</style>
</head>
<body>
<main>
<h1><svg viewBox="0 0 24 24" aria-hidden="true" focusable="false"><path d="M10.226 17.284c-2.965-.36-5.054-2.493-5.054-5.256 0-1.123.404-2.336 1.078-3.144-.292-.741-.247-2.314.09-2.965.898-.112 2.111.36 2.83 1.01.853-.269 1.752-.404 2.853-.404 1.1 0 1.999.135 2.807.382.696-.629 1.932-1.1 2.83-.988.315.606.36 2.179.067 2.942.72.854 1.101 2 1.101 3.167 0 2.763-2.089 4.852-5.098 5.234.763.494 1.28 1.572 1.28 2.807v2.336c0 .674.561 1.056 1.235.786 4.066-1.55 7.255-5.615 7.255-10.646C23.5 6.188 18.334 1 11.978 1 5.62 1 .5 6.188.5 12.545c0 4.986 3.167 9.12 7.435 10.669.606.225 1.19-.18 1.19-.786V20.63a2.9 2.9 0 0 1-1.078.224c-1.483 0-2.359-.808-2.987-2.313-.247-.607-.517-.966-1.034-1.033-.27-.023-.359-.135-.359-.27 0-.27.45-.471.898-.471.652 0 1.213.404 1.797 1.235.45.651.921.943 1.483.943.561 0 .92-.202 1.437-.719.382-.381.674-.718.944-.943"></path></svg><span><span>ABOM</span><small>Actions Bill of Materials</small></span></h1>
<p data-abom-signin>%s</p>
<a href="/auth/login?return=%s">Sign in with %s</a>
</main>
</body>
</html>
`

func (o *oidcProvider) user(t *oidc.IDToken) (User, error) {
	var claims map[string]any
	if err := t.Claims(&claims); err != nil {
		return User{}, fmt.Errorf("the provider's claims cannot be read: %w", err)
	}
	text := func(name string) string { s, _ := claims[name].(string); return s }
	u := User{ID: t.Issuer + "#" + t.Subject, Name: text("name"), Username: cmp.Or(text("preferred_username"), text("email")),
		Claimed: []string{}, Grants: []Grant{}}
	values, _ := claims[o.rolesClaim].([]any)
	if one, ok := claims[o.rolesClaim].(string); ok {
		values = []any{one}
	}
	for _, v := range values {
		claimed, ok := v.(string)
		if !ok {
			continue
		}
		u.Claimed = append(u.Claimed, claimed)
		if role := o.roleMap[claimed]; role != "" {
			u.Grants = append(u.Grants, Grant{By: claimed, Role: role})
		}
	}
	u.Role = highest(u.Grants)
	return u, nil
}

// User is who holds the request's session, if anyone. A session ends when it expires, once nobody
// has used it for the idle limit, and once a provider that reads roles again finds none granted. A
// role older than the refresh window, or than a membership change GitHub reported, is read again
// first; one that cannot be read is no role for that request. Only a request that changes something
// is use: reading, which the interface does by itself, is not.
func (a *Authenticator) User(r *http.Request) (User, bool) {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		return User{}, false
	}
	id := cookie.Value
	s, ok := a.held(id)
	if !ok {
		return User{}, false
	}
	now := a.now()
	if now.Sub(s.checkedAt) > a.every || now.Sub(s.usedAt) > a.idle {
		if s, ok = a.reload(id, now); !ok {
			return User{}, false
		}
	}
	if now.After(s.user.Expires) {
		a.end(id, "expired")
		return User{}, false
	}
	if now.Sub(s.usedAt) > a.idle {
		a.end(id, "idle")
		return User{}, false
	}
	if changes(r) && now.Sub(s.usedAt) > a.every {
		// Only when it was used: a request that read the session before its role changed holds the old one.
		if s, ok = a.change(id, func(h *held) { h.usedAt = later(h.usedAt, now) }); !ok {
			return User{}, false
		}
	}
	if !a.stale(s, now) {
		return s.user, true
	}
	return a.reread(r, id, s)
}

// stale reports whether a session's role is to be read again before this request: once the refresh
// window has passed, and whatever the window, once GitHub reported a membership change after it was read.
func (a *Authenticator) stale(s held, now time.Time) bool {
	if a.refresh > 0 && now.Sub(s.roleAt) > a.refresh {
		return true
	}
	if a.changed == nil {
		return false
	}
	since, ok, err := a.changed.SessionRolesStaleSince()
	return err != nil || (ok && since.After(s.roleAt))
}

// reread reads the session's role again. A change always reads it for itself. A read that comes while
// another request reads it waits for what that read finds, never answering with the role from before,
// which a membership GitHub ended would otherwise go on granting for as long as GitHub took.
func (a *Authenticator) reread(r *http.Request, id string, s held) (User, bool) {
	a.mu.Lock()
	if _, still := a.sessions[id]; !still {
		a.mu.Unlock()
		return User{}, false
	}
	if under, reading := a.reads[id]; reading && !changes(r) {
		a.mu.Unlock()
		select {
		case <-under.done:
		case <-r.Context().Done():
			return User{}, false
		}
		// Decided afresh: the role that read found, or, where it found none to keep, a read of its own.
		return a.User(r)
	}
	under := a.reads[id]
	if under == nil {
		under = &roleRead{done: make(chan struct{})}
		a.reads[id] = under
	}
	under.n++
	a.asks++
	asked, at := a.asks, a.now()
	a.mu.Unlock()
	defer a.read(id)

	role, rereads, err := a.provider.reread(r.Context(), s.user)
	switch {
	case !rereads:
		return s.user, true
	case err != nil:
		if a.log != nil {
			fmt.Fprintf(a.log, "access: %s's role could not be read again, so this request runs with none: %v\n",
				s.user.Called(), err)
		}
		u := s.user
		u.Role = ""
		return u, true
	}
	// A read asked before the one already applied, here or on another server, is older than it, however
	// late it answered.
	gone, still := false, false
	if s, still = a.change(id, func(h *held) {
		if asked > h.asked && !at.Before(h.roleAt) {
			h.user.Role, h.roleAt, h.asked = role, at, asked
		}
		gone = h.user.Role == ""
	}); !still {
		return User{}, false
	}
	if gone {
		if a.log != nil {
			fmt.Fprintf(a.log, "access: nothing grants %s a role any longer, so their session ended\n", s.user.Called())
		}
		a.end(id, "role-gone")
		return User{}, false
	}
	return s.user, true
}

// read is a read of a session's role finished; the last one under way lets those waiting on it go.
func (a *Authenticator) read(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if under, ok := a.reads[id]; ok {
		if under.n--; under.n == 0 {
			close(under.done)
			delete(a.reads, id)
		}
	}
}

// reload brings a session held here up to date with where it is kept: use and a newer role another
// server recorded, or its end there. Where it cannot be read, the session goes on as held.
func (a *Authenticator) reload(id string, now time.Time) (held, bool) {
	var k keptSession
	found, err := true, error(nil)
	if a.keep != nil {
		var record []byte
		if record, found, err = a.keep.Session(sessionDigest(id), now); err == nil && found {
			err = json.Unmarshal(record, &k)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[id]
	switch {
	case !ok:
		return held{}, false
	case err != nil:
		if a.log != nil {
			fmt.Fprintf(a.log, "access: %s's kept session could not be read back: %v\n", s.user.Called(), err)
		}
		return s, true
	case !found:
		delete(a.sessions, id)
		a.ended++
		return held{}, false
	}
	if a.keep != nil {
		merged := false
		if k.UsedAt.After(s.usedAt) {
			s.usedAt, merged = k.UsedAt, true
		}
		if k.RoleAt.After(s.roleAt) {
			s.user.Role, s.roleAt, merged = k.User.Role, k.RoleAt, true
		}
		if merged {
			s.changes++
		}
	}
	s.checkedAt = now
	a.sessions[id] = s
	return s, true
}

// Activity records that the person did something in the interface, which is what keeps a session
// from ending for being idle.
func (a *Authenticator) Activity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := a.User(r); !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// held is the session a cookie names, from memory or, after a restart, from where it is kept.
func (a *Authenticator) held(id string) (held, bool) {
	for {
		a.mu.Lock()
		s, ok := a.sessions[id]
		ended := a.ended
		a.mu.Unlock()
		if ok || a.keep == nil {
			return s, ok
		}
		record, found, err := a.keep.Session(sessionDigest(id), a.now())
		if err != nil && a.log != nil {
			fmt.Fprintf(a.log, "access: a kept session could not be read, so it signs nobody in: %v\n", err)
		}
		var k keptSession
		if !found || err != nil || json.Unmarshal(record, &k) != nil {
			return held{}, false
		}
		s = held{user: k.User, roleAt: k.RoleAt, usedAt: k.UsedAt, checkedAt: a.now()}
		a.mu.Lock()
		// A session ended while this one was read may be this one, read before it was deleted.
		if a.ended != ended {
			a.mu.Unlock()
			continue
		}
		a.sessions[id] = s
		a.mu.Unlock()
		return s, true
	}
}

// begin holds a new session, and keeps it where the next server reads it.
func (a *Authenticator) begin(id string, s held) {
	a.mu.Lock()
	a.sessions[id] = s
	a.mu.Unlock()
	if a.keep == nil {
		return
	}
	record, err := json.Marshal(keptSession{User: s.user, RoleAt: s.roleAt, UsedAt: s.usedAt})
	if err == nil {
		err = a.keep.PutSession(sessionDigest(id), record, a.now(), s.user.Expires)
	}
	if err != nil && a.log != nil {
		fmt.Fprintf(a.log, "access: %s's session could not be kept, so a restart signs them out: %v\n", s.user.Called(), err)
	}
}

// change applies edit to the session as it is held now, never to a copy a request read earlier, and
// keeps the result. It answers the session as changed, or false once it has ended: here while this
// request ran, or where it is kept, which a sign-out on another server does. It never brings an
// ended session back.
func (a *Authenticator) change(id string, edit func(*held)) (held, bool) {
	a.mu.Lock()
	s, still := a.sessions[id]
	if still {
		edit(&s)
		s.changes++
		a.sessions[id] = s
	}
	a.mu.Unlock()
	if !still || a.keep == nil {
		return s, still
	}
	return s, a.keepNewest(id, s)
}

// keepNewest writes a session where it is kept until what is kept is what is held: two changes
// written out of order would otherwise leave the older one for the next server.
func (a *Authenticator) keepNewest(id string, s held) bool {
	for {
		record, err := json.Marshal(keptSession{User: s.user, RoleAt: s.roleAt, UsedAt: s.usedAt})
		kept := false
		if err == nil {
			kept, err = a.keep.UpdateSession(sessionDigest(id), record, s.user.Expires)
		}
		if err != nil {
			if a.log != nil {
				fmt.Fprintf(a.log, "access: %s's session could not be kept, so a restart signs them out: %v\n", s.user.Called(), err)
			}
			return true
		}
		a.mu.Lock()
		newest, still := a.sessions[id]
		if !kept {
			delete(a.sessions, id)
		}
		a.mu.Unlock()
		if !kept || !still {
			return false
		}
		if newest.changes == s.changes {
			return true
		}
		s = newest
	}
}

// forget ends a session here and wherever it is kept. It is let go of again once deleted, and
// counted, so a request holding or reading it back meanwhile cannot keep it.
func (a *Authenticator) forget(id string) {
	a.mu.Lock()
	delete(a.sessions, id)
	a.mu.Unlock()
	if a.keep != nil {
		if err := a.keep.DeleteSession(sessionDigest(id)); err != nil && a.log != nil {
			fmt.Fprintf(a.log, "access: an ended session is still kept, until it expires: %v\n", err)
		}
	}
	a.mu.Lock()
	delete(a.sessions, id)
	a.ended++
	a.mu.Unlock()
}

// endedSession is why a session ended, and when.
type endedSession struct {
	why string
	at  time.Time
}

// maxEnded bounds how many ended sessions are remembered at once; the oldest beyond it are let go.
const maxEnded = 4096

// end ends a session and remembers why, so the next request presenting it can be told.
func (a *Authenticator) end(id, why string) {
	a.forget(id)
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.why[sessionDigest(id)] = endedSession{why: why, at: now}
	if len(a.why) <= maxEnded {
		return
	}
	for digest, e := range a.why {
		if now.Sub(e.at) > a.ttl {
			delete(a.why, digest)
		}
	}
	for len(a.why) > maxEnded {
		oldest := ""
		for digest, e := range a.why {
			if oldest == "" || e.at.Before(a.why[oldest].at) {
				oldest = digest
			}
		}
		delete(a.why, oldest)
	}
}

// Ended says why the session a request presents, which User refused, is no longer live: "idle",
// "expired" or "role-gone", or "ended" where it ended on another server or before this one started.
// It is empty for a request that presents no session at all.
func (a *Authenticator) Ended(r *http.Request) string {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil || cookie.Value == "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.why[sessionDigest(cookie.Value)]; ok {
		return e.why
	}
	return "ended"
}

// Idle is how long the request's session has before it ends unused, and the whole of that limit,
// counted from when the person last did something; both are zero with no live session.
func (a *Authenticator) Idle(r *http.Request) (left, limit time.Duration) {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		return 0, 0
	}
	s, ok := a.held(cookie.Value)
	now := a.now()
	if !ok || now.After(s.user.Expires) || now.Sub(s.usedAt) > a.idle {
		return 0, 0
	}
	return a.idle - now.Sub(s.usedAt), a.idle
}

// sessionDigest is how a session is named where it is kept: never by the cookie itself.
func sessionDigest(id string) string { return audit.Digest([]byte(id)) }

// changes reports whether a request may change something, which is use of the session.
func changes(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// Logout ends the session here. The provider's own session is the provider's to end.
func (a *Authenticator) Logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(SessionCookie); err == nil {
		a.forget(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: a.secure,
		SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
}

// highest is the highest role grants grant.
func highest(grants []Grant) string {
	roles := make([]string, 0, len(grants))
	for _, g := range grants {
		roles = append(roles, g.Role)
	}
	return authz.Highest(roles...)
}

// localPath keeps where a browser returns to on this site: a path, never another host.
func localPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") || len(p) > maxReturn {
		return "/"
	}
	if u, err := url.Parse(p); err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return p
}
