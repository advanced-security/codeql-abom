package access

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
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
}

func (g *gitHub) WhoIs(_ context.Context, token string) (GitHubUser, error) {
	g.shown = append(g.shown, token)
	return g.person, nil
}

func (g *gitHub) Role(_ context.Context, org, team string, account int64) (string, error) {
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
	s := newGitHubSite(t)
	a, err := NewGitHub(GitHubConfig{App: g, Web: s.srv.URL, ClientID: "Iv23li", ClientSecret: "s3cret",
		RedirectURL: "https://abom.example/auth/callback", RoleMap: roleMap, Refresh: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	return a, s, &now
}

var octocat = GitHubUser{ID: 583231, Login: "octocat", Name: "The Octocat"}

// GitHub vouches for the account, and the account's ID names the person: a renamed login is the
// same person. Each membership that granted a role is said with the role it granted, owners only
// where the map names them, and the highest is the one that applies.
func TestGitHubMembershipsGrantTheHighestRoleTheMapGivesThem(t *testing.T) {
	for name, c := range map[string]struct {
		person  GitHubUser
		roles   map[string]string
		roleMap map[string]string
		role    string
		grants  []Grant
	}{
		"a team over its organization": {person: octocat,
			roles:   map[string]string{"acme|octocat": "member", "acme/abom-operators|octocat": "member"},
			roleMap: map[string]string{"acme": authz.RoleViewer, "acme/abom-operators": authz.RoleOperator},
			role:    authz.RoleOperator,
			grants:  []Grant{{By: "acme", Role: authz.RoleViewer}, {By: "acme/abom-operators", Role: authz.RoleOperator}}},
		"an owner, where the map names owners": {person: octocat, roles: map[string]string{"acme|octocat": "admin"},
			roleMap: map[string]string{"acme": authz.RoleViewer, "acme:owners": authz.RoleAdmin}, role: authz.RoleAdmin,
			grants: []Grant{{By: "acme", Role: authz.RoleViewer}, {By: "acme:owners", Role: authz.RoleAdmin}}},
		"a member, where the map names owners": {person: GitHubUser{ID: 1, Login: "hubot"},
			roles:   map[string]string{"acme|hubot": "member"},
			roleMap: map[string]string{"acme": authz.RoleViewer, "acme:owners": authz.RoleAdmin}, role: authz.RoleViewer,
			grants: []Grant{{By: "acme", Role: authz.RoleViewer}}},
		"every membership, and one not held": {person: octocat,
			roles: map[string]string{"acme|octocat": "admin", "acme/abom-operators|octocat": "member"},
			roleMap: map[string]string{"acme": authz.RoleViewer, "acme:owners": authz.RoleAdmin,
				"acme/abom-operators": authz.RoleOperator, "acme/other": authz.RoleAnalyst},
			role: authz.RoleAdmin, grants: []Grant{{By: "acme", Role: authz.RoleViewer},
				{By: "acme/abom-operators", Role: authz.RoleOperator}, {By: "acme:owners", Role: authz.RoleAdmin}}},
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

// Someone removed from a team loses what it granted the next time they change something after the
// refresh window, not whenever their session happens to end. Reading is not held up to ask.
func TestARemovedMemberLosesTheRoleOnTheirNextChangeAfterTheRefreshWindow(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, s, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, s)
	delete(g.roles, "acme/abom-operators|octocat")

	*now = now.Add(4 * time.Minute)
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != authz.RoleOperator {
		t.Errorf("within the window the role is %q; want it as read at sign-in", u.Role)
	}
	*now = now.Add(2 * time.Minute)
	if u, _ := a.User(as(c, http.MethodGet)); u.Role != authz.RoleOperator {
		t.Errorf("a read re-asked GitHub and saw %q; reads use the role read at sign-in", u.Role)
	}
	if u, ok := a.User(as(c, http.MethodPost)); !ok || u.Role != "" {
		t.Errorf("after the window a change runs as %+v, %v; want them signed in with no role", u, ok)
	}
}

// A role is read again for the account a session names, never its old login: once somebody renames
// and another account takes the login, the session holds what its own account is granted.
func TestARoleIsReadAgainForTheAccountNotTheLogin(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, s, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, s)
	g.logins = map[int64]string{octocat.ID: "octocat-renamed"}

	*now = now.Add(6 * time.Minute)
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != "" {
		t.Errorf("a change ran as %q, what the login's new holder is granted", u.Role)
	}
}

// A role GitHub cannot be asked about is no role for a change, which fails closed; reading carries on.
func TestAMembershipThatCannotBeReadRefusesTheChangeNotTheReading(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme/abom-operators|octocat": "member"}}
	a, s, now := newGitHubSignIn(t, g, map[string]string{"acme/abom-operators": authz.RoleOperator})
	c := signedIn(t, a, s)
	g.down = errors.New("GitHub is unavailable")
	*now = now.Add(6 * time.Minute)

	if u, _ := a.User(as(c, http.MethodPost)); u.Role != "" {
		t.Errorf("a change ran as %q while GitHub could not say; want no role", u.Role)
	}
	if u, _ := a.User(as(c, http.MethodGet)); u.Role != authz.RoleOperator {
		t.Errorf("a read ran as %q; want the role read at sign-in", u.Role)
	}
}

// GitHub signs people in as GitHub, and as the server's host when it is not github.com, and the
// page offers to sign in with it by that name.
func TestSigningInWithGitHubSaysSo(t *testing.T) {
	for web, want := range map[string]string{"https://github.com": "Sign in with GitHub<",
		"https://ghe.example.com": "Sign in with GitHub at ghe.example.com<"} {
		a, err := NewGitHub(GitHubConfig{App: &gitHub{}, Web: web, ClientID: "Iv23li", ClientSecret: "s3cret",
			RedirectURL: "https://abom.example/auth/callback", RoleMap: map[string]string{"acme": authz.RoleViewer}})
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

// gitHubSignInKept is newGitHubSignIn with its sessions kept, so a test can restart the server.
func gitHubSignInKept(t *testing.T, g *gitHub, s *site, sessions SessionStore, now *time.Time) *Authenticator {
	t.Helper()
	a, err := NewGitHub(GitHubConfig{App: g, Web: s.srv.URL, ClientID: "Iv23li", ClientSecret: "s3cret",
		RedirectURL: "https://abom.example/auth/callback", RoleMap: map[string]string{"acme": authz.RoleOperator},
		Refresh: 5 * time.Minute, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return *now }
	return a
}

// A request that read the session before its role was taken away must not write the role back when
// it records that the session was used.
func TestARequestThatReadTheSessionEarlierNeverRestoresARoleTakenAway(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{"acme": authz.RoleOperator})
	c := signedIn(t, a, site)
	*now = now.Add(10 * time.Minute)
	delete(g.roles, "acme|octocat")

	base := a.now
	hook, reached, release := pause()
	a.now = func() time.Time { hook(); return base() }
	done := make(chan struct{})
	go func() { defer close(done); a.User(as(c, http.MethodGet)) }()
	<-reached
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != "" {
		t.Fatalf("a change after the membership ended ran as %q", u.Role)
	}
	release()
	<-done

	if u, _ := a.User(as(c, http.MethodGet)); u.Role != "" {
		t.Errorf("a request that read the session earlier restored the role %q", u.Role)
	}
}

// Two changes read the role at once: the one asked first, answered last, is older than the other's.
func TestAnOlderReadOfARoleNeverReplacesANewerOne(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme|octocat": "member"}}
	a, site, now := newGitHubSignIn(t, g, map[string]string{"acme": authz.RoleOperator})
	c := signedIn(t, a, site)
	*now = now.Add(10 * time.Minute)

	var reached chan struct{}
	var release func()
	g.answered, reached, release = pause()
	done := make(chan struct{})
	go func() { defer close(done); a.User(as(c, http.MethodPost)) }()
	<-reached
	delete(g.roles, "acme|octocat")
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != "" {
		t.Fatalf("a change after the membership ended ran as %q", u.Role)
	}
	release()
	<-done

	if u, _ := a.User(as(c, http.MethodPost)); u.Role != "" {
		t.Errorf("an older read of the role replaced the newer one: %q", u.Role)
	}
}

// Changes kept out of the order they were made in still leave the newest kept, for the next server.
func TestTheNewestChangeToASessionIsTheOneKept(t *testing.T) {
	g := &gitHub{person: octocat, roles: map[string]string{"acme|octocat": "member"}}
	s := newGitHubSite(t)
	sessions := newKept()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	a := gitHubSignInKept(t, g, s, sessions, &now)
	c := signedIn(t, a, s)
	now = now.Add(10 * time.Minute)
	delete(g.roles, "acme|octocat")

	var reached chan struct{}
	var release func()
	sessions.rewriting, reached, release = pause()
	done := make(chan struct{})
	go func() { defer close(done); a.User(as(c, http.MethodGet)) }()
	<-reached
	if u, _ := a.User(as(c, http.MethodPost)); u.Role != "" {
		t.Fatalf("a change after the membership ended ran as %q", u.Role)
	}
	release()
	<-done

	if u, ok := gitHubSignInKept(t, g, s, sessions, &now).User(as(c, http.MethodGet)); !ok || u.Role != "" {
		t.Errorf("after a restart the session reads %q, %v; want signed in with the role taken away", u.Role, ok)
	}
}
