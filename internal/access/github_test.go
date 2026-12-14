package access

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/authz"
)

// gitHub stands in for the App: it says whose a user token is, and reports the memberships it was
// given by the login each account holds now.
type gitHub struct {
	person GitHubUser
	// logins is the login each account holds now; person holds theirs unless named here.
	logins map[int64]string
	// roles is a login's role by "org|login" or "org/team|login".
	roles map[string]string
	down  error
	// shown are the user tokens it was asked about.
	shown []string
	// answered, when set, runs once a role has been read and before it is returned.
	answered func()
	// absent are the teams, by "org/team", that do not exist.
	absent map[string]bool
	// asked counts the memberships read.
	asked atomic.Int64
	// revoked are the user tokens it was asked to revoke.
	revoked []string
}

func (g *gitHub) RevokeUserToken(_ context.Context, token string) error {
	g.revoked = append(g.revoked, token)
	return nil
}

func (g *gitHub) WhoIs(_ context.Context, token string) (GitHubUser, error) {
	g.shown = append(g.shown, token)
	return g.person, nil
}

func (g *gitHub) TeamExists(_ context.Context, org, team string) (bool, error) {
	if g.down != nil {
		return false, g.down
	}
	return !g.absent[org+"/"+team], nil
}

func (g *gitHub) Role(_ context.Context, org, team string, account int64) (string, error) {
	g.asked.Add(1)
	if g.down != nil {
		return "", g.down
	}
	login, renamed := g.logins[account]
	if !renamed && account == g.person.ID {
		login = g.person.Login
	}
	group := org
	if team != "" {
		group += "/" + team
	}
	role := g.roles[group+"|"+login]
	if g.answered != nil {
		g.answered()
	}
	return role, nil
}

func newGitHubSignIn(t *testing.T, g *gitHub, roleMap map[string]string) (*Authenticator, *site, *time.Time) {
	t.Helper()
	return newGitHubSignInWith(t, GitHubConfig{App: g, RoleMap: roleMap})
}

// newGitHubSignInWith signs people in to the home org acme, with what cfg leaves unset filled in.
func newGitHubSignInWith(t *testing.T, cfg GitHubConfig) (*Authenticator, *site, *time.Time) {
	t.Helper()
	s := newGitHubSite(t)
	cfg.Web, cfg.ClientID, cfg.ClientSecret, cfg.RedirectURL = s.srv.URL, "Iv23li", "s3cret", redirectURL
	cfg.HomeOrg = cmp.Or(cfg.HomeOrg, "acme")
	cfg.Refresh = cmp.Or(cfg.Refresh, 5*time.Minute)
	a, err := NewGitHub(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	return a, s, &now
}

var octocat = GitHubUser{ID: 583231, Login: "octocat", Name: "The Octocat"}

// GitHub vouches for the account, and the account's ID names the person: a renamed login is the
// same person. Each team that granted a role is said with the role it granted, the home org's owners
// only where the map names them, and the highest is the one that applies.
func TestGitHubMembershipsGrantTheHighestRoleTheMapGivesThem(t *testing.T) {
	viewers, operators := "acme/abom-viewers", "acme/abom-operators"
	for name, c := range map[string]struct {
		person  GitHubUser
		roles   map[string]string
		roleMap map[string]string
		role    string
		grants  []Grant
	}{
		"one team over another": {person: octocat,
			roles:   map[string]string{viewers + "|octocat": "member", operators + "|octocat": "member"},
			roleMap: map[string]string{viewers: authz.RoleViewer, operators: authz.RoleOperator},
			role:    authz.RoleOperator,
			grants:  []Grant{{By: operators, Role: authz.RoleOperator}, {By: viewers, Role: authz.RoleViewer}}},
		"an owner, where the map names owners": {person: octocat, roles: map[string]string{"acme|octocat": "admin"},
			roleMap: map[string]string{viewers: authz.RoleViewer, "acme:owners": authz.RoleAdmin}, role: authz.RoleAdmin,
			grants: []Grant{{By: "acme:owners", Role: authz.RoleAdmin}}},
		"a member, where the map names owners": {person: GitHubUser{ID: 1, Login: "hubot"},
			roles:   map[string]string{"acme|hubot": "member", viewers + "|hubot": "member"},
			roleMap: map[string]string{viewers: authz.RoleViewer, "acme:owners": authz.RoleAdmin}, role: authz.RoleViewer,
			grants: []Grant{{By: viewers, Role: authz.RoleViewer}}},
		"every membership, and ones not held": {person: octocat,
			roles: map[string]string{"acme|octocat": "admin", operators + "|octocat": "member"},
			roleMap: map[string]string{viewers: authz.RoleViewer, "acme:owners": authz.RoleAdmin,
				operators: authz.RoleOperator, "acme/other": authz.RoleAnalyst},
			role: authz.RoleAdmin, grants: []Grant{{By: operators, Role: authz.RoleOperator},
				{By: "acme:owners", Role: authz.RoleAdmin}}},
	} {
		t.Run(name, func(t *testing.T) {
			g := &gitHub{person: c.person, roles: c.roles}
			a, s, _ := newGitHubSignIn(t, g, c.roleMap)

			u, ok := a.User(as(signedIn(t, a, s), http.MethodGet))

			by := make([]string, 0, len(c.grants))
			for _, gr := range c.grants {
				by = append(by, gr.By)
			}
			if !ok || u.ID != s.srv.URL+"#"+strconv.FormatInt(c.person.ID, 10) || u.Username != c.person.Login || u.Name != c.person.Name ||
				u.Role != c.role || !slices.Equal(u.Grants, c.grants) || !slices.Equal(u.Claimed, by) {
				t.Errorf("User = %+v, %v; want %s by account ID as %q by %+v", u, ok, c.person.Login, c.role, c.grants)
			}
			if len(g.shown) != 1 {
				t.Errorf("the App was asked about %d user tokens; want the one the sign-in was exchanged for", len(g.shown))
			}
		})
	}
}

// Someone removed from every team that granted them a role is signed out by their first request
// after the refresh window, a read as much as a change; within it, the role read at sign-in stands.
func TestARemovedMemberIsSignedOutByTheirFirstRequestAfterTheRefreshWindow(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, s, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, s)
	delete(g.roles, "acme/abom-operators|octocat")

	*now = now.Add(4 * time.Minute)
	if u, ok := a.User(as(c, http.MethodGet)); !ok || u.Role != authz.RoleOperator {
		t.Errorf("within the window User = %+v, %v; want the role read at sign-in", u, ok)
	}
	*now = now.Add(2 * time.Minute)
	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Errorf("after the window a read ran as %+v; want the session ended", u)
	}
	g.roles["acme/abom-operators|octocat"] = "member"
	if _, ok := a.User(as(c, http.MethodGet)); ok {
		t.Error("a session ended for its role was honored again once the membership came back")
	}
}

// A role is read again for the account a session names, never its old login: once somebody renames
// and another account takes the login, the session ends rather than hold what that account is granted.
func TestARoleIsReadAgainForTheAccountNotTheLogin(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, s, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, s)
	g.logins = map[int64]string{octocat.ID: "octocat-renamed"}

	*now = now.Add(6 * time.Minute)
	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Errorf("the session ran as %+v, what the login's new holder is granted", u)
	}
}

// A role GitHub cannot be asked about is no role for that request, read or change, which fails
// closed; the session is not ended for it, so the next request asks again.
func TestAMembershipThatCannotBeReadIsNoRoleForThatRequest(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, s, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, s)
	g.down = errors.New("GitHub is unavailable")
	*now = now.Add(6 * time.Minute)

	for _, method := range []string{http.MethodPost, http.MethodGet} {
		if u, ok := a.User(as(c, method)); !ok || u.Role != "" {
			t.Errorf("a %s ran as %+v, %v while GitHub could not say; want signed in with no role", method, u, ok)
		}
	}
	g.down = nil
	if u, ok := a.User(as(c, http.MethodGet)); !ok || u.Role != authz.RoleOperator {
		t.Errorf("once GitHub answered again User = %+v, %v; want the role it reads", u, ok)
	}
}

// changed stands in for the store's record of the latest membership change GitHub reported.
type changed struct {
	since time.Time
	err   error
}

func (c *changed) SessionRolesStaleSince() (time.Time, bool, error) {
	return c.since, !c.since.IsZero(), c.err
}

// A membership change GitHub reports has every role read before it read again by the session's
// next request, inside the refresh window too; a role read after it stands. A change that cannot be
// looked up is taken to have happened.
func TestAMembershipChangeGitHubReportsHasEveryRoleReadBeforeItReadAgain(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	reported := &changed{}
	a, s, now := newGitHubSignInWith(t, GitHubConfig{App: g, RolesChanged: reported,
		RoleMap: map[string]string{"acme/abom-operators": authz.RoleOperator}})
	signedInAt := *now
	c := signedIn(t, a, s)
	reported.since = signedInAt.Add(-time.Second)
	*now = now.Add(time.Minute)
	read := g.asked.Load()
	if u, ok := a.User(as(c, http.MethodGet)); !ok || u.Role != authz.RoleOperator || g.asked.Load() != read {
		t.Errorf("a change reported before sign-in had the role read again: %+v, %v", u, ok)
	}

	reported.err = errors.New("the store is unavailable")
	if u, ok := a.User(as(c, http.MethodGet)); !ok || u.Role != authz.RoleOperator || g.asked.Load() == read {
		t.Errorf("with no word of a change User = %+v, %v after %d reads; want the role read again", u, ok, g.asked.Load()-read)
	}
	reported.err = nil

	delete(g.roles, "acme/abom-operators|octocat")
	reported.since = now.Add(time.Second)
	*now = now.Add(time.Minute)
	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Errorf("after a reported change took the role away, a read ran as %+v; want the session ended", u)
	}
}

// A role counts as read from when sign-in began reading it, so a membership GitHub ends, and reports,
// while the rest of someone's teams are still being read has it read again by their first request,
// rather than left standing until the refresh window passes.
func TestAMembershipChangeReportedDuringSignInHasTheRoleReadAgain(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	reported := &changed{}
	a, s, now := newGitHubSignInWith(t, GitHubConfig{App: g, RolesChanged: reported,
		RoleMap: map[string]string{"acme/abom-operators": authz.RoleOperator}})
	removed := false
	g.answered = func() {
		if removed {
			return
		}
		removed = true
		delete(g.roles, "acme/abom-operators|octocat")
		*now = now.Add(time.Second)
		reported.since = *now
		*now = now.Add(time.Second)
	}
	c := signedIn(t, a, s)

	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Errorf("a membership ended while signing in still let a read run as %+v; want the session ended", u)
	}
}

// GitHub signs people in as GitHub, and as the server's host when it is not github.com, and the
// page offers to sign in with it by that name.
func TestSigningInWithGitHubSaysSo(t *testing.T) {
	for web, want := range map[string]string{"https://github.com": "Sign in with GitHub<",
		"https://ghe.example.com": "Sign in with GitHub at ghe.example.com<"} {
		a, err := NewGitHub(context.Background(), GitHubConfig{App: &gitHub{}, Web: web, HomeOrg: "acme",
			ClientID: "Iv23li", ClientSecret: "s3cret", RedirectURL: redirectURL, Refresh: 5 * time.Minute,
			RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer}})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		a.Page(w, httptest.NewRequest(http.MethodGet, "/auth/", nil))
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("signing in through %s offers %q; want %q", web, w.Body.String(), want)
		}
	}
}

// Only the home org grants a role: a team of its own, or its owners. A grant naming every member,
// another organization, or a team the home org does not have, is refused before anyone signs in.
func TestAGrantNamesATeamOfTheHomeOrgOrItsOwners(t *testing.T) {
	ready := func(g *gitHub, home string, roleMap map[string]string) error {
		_, err := NewGitHub(context.Background(), GitHubConfig{App: g, Web: "https://github.com", HomeOrg: home,
			ClientID: "Iv23li", ClientSecret: "s3cret", RedirectURL: redirectURL, RoleMap: roleMap, Refresh: 5 * time.Minute})
		return err
	}
	g := &gitHub{absent: map[string]bool{"acme/ghosts": true}}
	for _, bad := range []string{"acme", "other/abom-viewers", "other:owners", "acme/ghosts"} {
		if err := ready(g, "acme", map[string]string{bad: authz.RoleViewer}); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("a grant by %q was accepted, or refused without naming it: %v", bad, err)
		}
	}
	if err := ready(g, "acme", map[string]string{"ACME/abom-viewers": authz.RoleViewer, "acme:owners": authz.RoleAdmin}); err != nil {
		t.Errorf("grants by the home org's team and its owners were refused: %v", err)
	}
	if err := ready(g, "", map[string]string{"acme/abom-viewers": authz.RoleViewer}); err == nil {
		t.Error("sign-in was readied with no home org to grant a role")
	}
	down := &gitHub{down: errors.New("GitHub is unavailable")}
	if err := ready(down, "acme", map[string]string{"acme/abom-viewers": authz.RoleViewer}); err == nil ||
		!strings.Contains(err.Error(), "GitHub is unavailable") {
		t.Errorf("a team that could not be looked up was taken to exist: %v", err)
	}
}

// Signing in grants nothing by itself: someone no grant names is not signed in, the page says that
// no team of the home org grants them a role, and the log says which grants were checked.
func TestSomeoneNoGrantNamesIsNotSignedIn(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme|octocat": "member"}}
	var log strings.Builder
	a, s, _ := newGitHubSignInWith(t, GitHubConfig{App: g, Log: &log,
		RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer, "acme:owners": authz.RoleAdmin}})

	w, cookies := signIn(t, a, s, "/")
	if session(cookies) != nil || w.Header().Get("Location") != "/auth/?signin=no-role" {
		t.Fatalf("someone no grant names was signed in: %d %s", w.Code, w.Header().Get("Location"))
	}
	if !strings.Contains(log.String(), "acme/abom-viewers") || !strings.Contains(log.String(), "acme:owners") {
		t.Errorf("the log does not say which grants were checked: %s", log.String())
	}
	page := httptest.NewRecorder()
	a.Page(page, httptest.NewRequest(http.MethodGet, "/auth/?signin=no-role", nil))
	if !strings.Contains(page.Body.String(), "No team in acme grants you a role, so you were not signed in. Ask an owner of acme") {
		t.Errorf("the sign-in page says %q", page.Body.String())
	}
}

// A session that has ended says why to the request that carries it, so the interface can send the
// person to a page that says so and waits for them, rather than to GitHub, which would sign them
// straight back in: idle, past its lifetime, its role gone, or just ended when this server cannot
// tell. A browser that holds no session is told nothing.
func TestARequestWhoseSessionEndedIsToldWhy(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-viewers|octocat": "member"}}
	a, site, now := newGitHubSignInWith(t, GitHubConfig{App: g,
		RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer}})
	start := *now

	idle := signedIn(t, a, site)
	*now = start.Add(defaultIdle + time.Minute)
	if _, ok := a.User(as(idle, http.MethodGet)); ok {
		t.Fatal("a session unused past the idle limit was honored")
	}
	if why := a.Ended(as(idle, http.MethodGet)); why != "idle" {
		t.Errorf("a session that ended unused says %q", why)
	}

	*now = start
	old := signedIn(t, a, site)
	for step := time.Duration(0); step <= githubSessionTTL; step += defaultIdle / 2 {
		*now = start.Add(step)
		_ = activity(a, old)
	}
	*now = start.Add(githubSessionTTL + time.Minute)
	if _, ok := a.User(as(old, http.MethodGet)); ok {
		t.Fatal("a session past its lifetime was honored")
	}
	if why := a.Ended(as(old, http.MethodGet)); why != "expired" {
		t.Errorf("a session past its lifetime says %q", why)
	}

	*now = start
	gone := signedIn(t, a, site)
	delete(g.roles, "acme/abom-viewers|octocat")
	*now = start.Add(6 * time.Minute)
	if _, ok := a.User(as(gone, http.MethodPost)); ok {
		t.Fatal("a session whose role is gone was honored")
	}
	if why := a.Ended(as(gone, http.MethodGet)); why != "role-gone" {
		t.Errorf("a session whose role is gone says %q", why)
	}

	if why := a.Ended(as(&http.Cookie{Name: SessionCookie, Value: "from-another-server"}, http.MethodGet)); why != "ended" {
		t.Errorf("a session this server cannot place says %q", why)
	}
	if why := a.Ended(as(nil, http.MethodGet)); why != "" {
		t.Errorf("a browser with no session is told %q", why)
	}
}

// The interface warns before a session ends unused, so it is told how long the session has left and
// the whole of the limit, counted from when the person last did something; reading never moves it.
// A session that has ended, or none, has nothing left and no limit.
func TestASessionSaysHowLongItHasBeforeItEndsUnused(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-viewers|octocat": "member"}}
	a, site, now := newGitHubSignInWith(t, GitHubConfig{App: g,
		RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer}})
	start := *now
	c := signedIn(t, a, site)

	*now = start.Add(5 * time.Minute)
	if left, limit := a.Idle(as(c, http.MethodGet)); left != 10*time.Minute || limit != defaultIdle {
		t.Errorf("five minutes after signing in, the session has %s of %s left", left, limit)
	}
	if w := activity(a, c); w.Code != http.StatusNoContent {
		t.Fatalf("saying the person did something answered %d", w.Code)
	}
	*now = start.Add(6 * time.Minute)
	if left, _ := a.Idle(as(c, http.MethodGet)); left != 14*time.Minute {
		t.Errorf("a minute after the person did something, the session has %s left", left)
	}
	*now = start.Add(6*time.Minute + defaultIdle + time.Second)
	if left, limit := a.Idle(as(c, http.MethodGet)); left != 0 || limit != 0 {
		t.Errorf("a session past the idle limit has %s of %s left", left, limit)
	}
	if left, limit := a.Idle(as(nil, http.MethodGet)); left != 0 || limit != 0 {
		t.Errorf("no session has %s of %s left", left, limit)
	}
}

// The page reports use at most every half minute, and the server records it at most every quarter
// of the idle limit, up to a minute: under three minutes, somebody using ABOM could be asked whether
// they are still there, or signed out as idle. Such a limit is refused, not taken.
func TestAnIdleLimitTooShortForUseToBeSeenIsRefused(t *testing.T) {
	cfg := GitHubConfig{App: &gitHub{}, HomeOrg: "acme", Web: "https://github.com", ClientID: "Iv23li",
		ClientSecret: "s3cret", RedirectURL: redirectURL, RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer},
		Refresh: 5 * time.Minute}
	for _, idle := range []time.Duration{20 * time.Second, 2*time.Minute + 59*time.Second} {
		cfg.Idle = idle
		if _, err := NewGitHub(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "3m0s") {
			t.Errorf("an idle limit of %s = %v; want it refused, naming the shortest", idle, err)
		}
	}
	cfg.Idle = 3 * time.Minute
	if _, err := NewGitHub(context.Background(), cfg); err != nil {
		t.Errorf("an idle limit of three minutes = %v", err)
	}
}

// A role GitHub sign-in never reads again would outlive a membership GitHub ended for the whole of
// the session, so a refresh interval that is not positive is refused rather than taken.
func TestARoleRefreshThatNeverComesIsRefused(t *testing.T) {
	cfg := GitHubConfig{App: &gitHub{}, HomeOrg: "acme", Web: "https://github.com", ClientID: "Iv23li",
		ClientSecret: "s3cret", RedirectURL: redirectURL, RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer},
		Refresh: 5 * time.Minute}
	for _, refresh := range []time.Duration{0, -time.Minute} {
		cfg.Refresh = refresh
		if _, err := NewGitHub(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "--github-role-refresh") {
			t.Errorf("a role refresh of %s = %v; want it refused, naming the flag", refresh, err)
		}
	}
}

// A membership change GitHub reported has a role read again whatever the refresh setting: the
// deliveries are what revocation rests on, and no setting turns them off.
func TestAMembershipChangeIsReadAgainWhateverTheRefreshSetting(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	stale := &changed{}
	a.changed, a.refresh = stale, 0
	c := signedIn(t, a, site)
	delete(g.roles, "acme/abom-operators|octocat")

	*now = now.Add(time.Minute)
	stale.since = *now
	*now = now.Add(time.Second)
	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Errorf("after GitHub reported a membership change, with no refresh window, the session ran as %+v", u)
	}
}

// A GitHub App can issue user tokens that never expire. ABOM drops the one it signs a person in
// with, unrevoked, so it is only safe while GitHub expires it: one that never would signs nobody in,
// and the page and the log say which setting to turn back on.
func TestATokenThatNeverExpiresSignsNobodyIn(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-viewers|octocat": "member"}}
	var log strings.Builder
	a, s, _ := newGitHubSignInWith(t, GitHubConfig{App: g, Log: &log,
		RoleMap: map[string]string{"acme/abom-viewers": authz.RoleViewer}})
	s.NoExpiry = true

	w, cookies := signIn(t, a, s, "/")
	if session(cookies) != nil || w.Header().Get("Location") != "/auth/?signin=token-never-expires" {
		t.Fatalf("a token that never expires signed someone in: %d %s", w.Code, w.Header().Get("Location"))
	}
	if !strings.Contains(log.String(), "Expire user authorization tokens") {
		t.Errorf("the log does not name the setting: %s", log.String())
	}
	// Refused, it is revoked: left alone it would stay valid for ever, which is what the refusal is for.
	if len(g.revoked) != 1 || g.revoked[0] == "" || len(g.shown) != 0 {
		t.Errorf("the token that never expires was revoked %v and shown %v; want revoked once, never used", g.revoked, g.shown)
	}

	// One that expires is left as GitHub issued it, so the person's authorization of the App stands.
	s.NoExpiry = false
	if _, cookies := signIn(t, a, s, "/"); session(cookies) == nil || len(g.revoked) != 1 {
		t.Errorf("signing in with an expiring token revoked %v", g.revoked)
	}
}

// gitHubSignInKept signs people in to acme with their sessions kept, so a test can restart the server.
func gitHubSignInKept(t *testing.T, g *gitHub, s *site, sessions SessionStore, now *time.Time) *Authenticator {
	t.Helper()
	a, err := NewGitHub(context.Background(), GitHubConfig{App: g, Web: s.srv.URL, HomeOrg: "acme", ClientID: "Iv23li",
		ClientSecret: "s3cret", RedirectURL: redirectURL, Refresh: 5 * time.Minute, Sessions: sessions,
		RoleMap: map[string]string{"acme/abom-operators": authz.RoleOperator, "acme/abom-viewers": authz.RoleViewer}})
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return *now }
	return a
}

// A request that read the session before it ended for its role must not bring it back when it
// records that the session was used, even where GitHub then cannot be asked again.
func TestARequestThatReadTheSessionEarlierNeverBringsBackOneEndedForItsRole(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, site)
	*now = now.Add(10 * time.Minute)
	delete(g.roles, "acme/abom-operators|octocat")

	base := a.now
	hook, reached, release := pause()
	a.now = func() time.Time { hook(); return base() }
	done := make(chan bool)
	go func() { _, ok := a.User(as(c, http.MethodPost)); done <- ok }()
	<-reached
	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Fatalf("a read after the membership ended ran as %+v", u)
	}
	g.down = errors.New("GitHub is unavailable")
	release()
	if <-done {
		t.Error("a change that read the session before it ended was signed in")
	}
	if u, ok := a.User(as(c, http.MethodGet)); ok {
		t.Errorf("a request that read the session earlier brought it back as %+v", u)
	}
}

// A read that comes while another request reads the role again waits for what that read finds: none
// answers with the role from before, however long GitHub takes, so a membership GitHub ended grants
// nothing in the meantime.
func TestAReadWhileTheRoleIsReadAgainWaitsForWhatItFinds(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, site)
	delete(g.roles, "acme/abom-operators|octocat")
	*now = now.Add(6 * time.Minute)
	hook, reached, release := pause()
	g.answered = hook
	changed := make(chan bool)
	go func() { _, ok := a.User(as(c, http.MethodPost)); changed <- ok }()
	<-reached

	read := make(chan string, 1)
	go func() {
		u, ok := a.User(as(c, http.MethodGet))
		read <- map[bool]string{true: "signed in as " + u.Role, false: "not signed in"}[ok]
	}()
	select {
	case got := <-read:
		t.Fatalf("a read answered while the role was read again: %s", got)
	case <-time.After(100 * time.Millisecond):
	}
	release()

	if <-changed {
		t.Error("the change ran signed in after the membership ended")
	}
	if got := <-read; got != "not signed in" {
		t.Errorf("the read that waited was %s", got)
	}
}

// Two changes read the role at once: the one asked first, answered last, is older than the other's,
// and never replaces it.
func TestAnOlderReadOfARoleNeverReplacesANewerOne(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{
		"acme/abom-operators|octocat": "member", "acme/abom-viewers|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{
		"acme/abom-operators": authz.RoleOperator, "acme/abom-viewers": authz.RoleViewer})
	c := signedIn(t, a, site)
	*now = now.Add(10 * time.Minute)

	var reached chan struct{}
	var release func()
	g.answered, reached, release = pause()
	done := make(chan struct{})
	go func() { defer close(done); a.User(as(c, http.MethodPost)) }()
	<-reached
	delete(g.roles, "acme/abom-operators|octocat")
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != authz.RoleViewer {
		t.Fatalf("a change after the operators team dropped them ran as %q", u.Role)
	}
	release()
	<-done

	if u, _ := a.User(as(c, http.MethodPost)); u.Role != authz.RoleViewer {
		t.Errorf("an older read of the role replaced the newer one: %q", u.Role)
	}
}

// Changes kept out of the order they were made in still leave the newest kept, for the next server.
func TestTheNewestChangeToASessionIsTheOneKept(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{
		"acme/abom-operators|octocat": "member", "acme/abom-viewers|octocat": "member"}}
	s := newGitHubSite(t)
	sessions := newKept()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	a := gitHubSignInKept(t, g, s, sessions, &now)
	next := gitHubSignInKept(t, g, s, sessions, &now)
	c := signedIn(t, a, s)
	now = now.Add(10 * time.Minute)
	delete(g.roles, "acme/abom-operators|octocat")

	var reached chan struct{}
	var release func()
	sessions.rewriting, reached, release = pause()
	done := make(chan struct{})
	go func() { defer close(done); a.User(as(c, http.MethodPost)) }()
	<-reached
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != authz.RoleViewer {
		t.Fatalf("a change after the operators team dropped them ran as %q", u.Role)
	}
	g.down = errors.New("GitHub is unavailable")
	release()
	<-done

	if u, ok := next.User(as(c, http.MethodGet)); !ok || u.Role != authz.RoleViewer {
		t.Errorf("after a restart the session reads %+v, %v; want the newest role kept", u, ok)
	}
}
