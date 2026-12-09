package access

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// GitHubUser is a person GitHub vouched for: their account ID, which a renamed login keeps, the
// login and their display name.
type GitHubUser struct {
	ID    int64
	Login string
	Name  string
}

// GitHub is the home App, whose installation on the home org reads people's memberships.
type GitHub interface {
	// WhoIs reads whose a user token is.
	WhoIs(ctx context.Context, token string) (GitHubUser, error)
	// Role is the account's role in org, "admin" for an owner, or in org's team when team is named;
	// empty when it is not an active member.
	Role(ctx context.Context, org, team string, account int64) (string, error)
	// TeamExists reports whether org has the team.
	TeamExists(ctx context.Context, org, team string) (bool, error)
	// RevokeUserToken ends a user token, which sign-in does only to one that never expires.
	RevokeUserToken(ctx context.Context, token string) error
}

// RolesChanged says when GitHub last reported a change of membership, after which no role read
// earlier stands; false when it never has.
type RolesChanged interface {
	SessionRolesStaleSince() (time.Time, bool, error)
}

// GitHubConfig signs people in through the home App.
type GitHubConfig struct {
	App GitHub
	// HomeOrg is the organization the home App is installed on, the only one whose teams grant a role.
	HomeOrg string
	// Web is where people sign in, such as https://github.com; it qualifies every account ID, as an
	// issuer does a subject.
	Web string
	// ClientID and ClientSecret are the App's: GitHub exchanges a sign-in for nothing else.
	ClientID, ClientSecret string
	RedirectURL            string
	// RoleMap grants ABOM roles by membership in the home org: "org/team" for a team's members, and
	// "org:owners" for its owners.
	RoleMap map[string]string
	// Refresh is how old a role may be before a request reads it again.
	Refresh time.Duration
	// Idle is how long a session nobody uses lasts; zero is 15 minutes.
	Idle time.Duration
	// Sessions keeps who is signed in across restarts; nil holds them in memory alone.
	Sessions SessionStore
	// RolesChanged has every role read before the change it reports read again; nil reports none.
	RolesChanged RolesChanged
	Log          io.Writer
}

// membershipGrant is one role map entry: whose membership grants role.
type membershipGrant struct {
	org, team string
	owners    bool
	key, role string
}

type gitHubProvider struct {
	app    GitHub
	web    string
	oauth  oauth2.Config
	grants []membershipGrant
}

// NewGitHub readies sign-in through GitHub. A role map entry naming no ABOM role, an organization other
// than the home org, every member of it, or a team it does not have, is refused here rather than read as
// granting nothing.
func NewGitHub(ctx context.Context, cfg GitHubConfig) (*Authenticator, error) {
	if cfg.App == nil || cfg.Web == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("access: an App, its client ID, its web address and a redirect URL are required")
	}
	if cfg.ClientSecret == "" {
		return nil, errors.New("access: GitHub exchanges a sign-in only for the App's client secret, generated in " +
			"its settings on GitHub")
	}
	if cfg.HomeOrg == "" {
		return nil, errors.New("access: GitHub sign-in needs the home org, whose teams alone grant a role")
	}
	if len(cfg.RoleMap) == 0 {
		return nil, errors.New("access: a GitHub role map is required, or nobody who signs in holds a role")
	}
	if cfg.Refresh <= 0 {
		return nil, fmt.Errorf("access: --github-role-refresh of %s never reads a role again, so it would outlive "+
			"a membership GitHub ended for the whole of the session; name a positive interval, such as 5m", cfg.Refresh)
	}
	if err := roles(cfg.RoleMap); err != nil {
		return nil, err
	}
	grants, err := homeGrants(cfg.HomeOrg, cfg.RoleMap)
	if err != nil {
		return nil, err
	}
	if err := teamsExist(ctx, cfg.App, grants); err != nil {
		return nil, err
	}
	web := strings.TrimSuffix(cfg.Web, "/")
	p := &gitHubProvider{app: cfg.App, web: web, grants: grants, oauth: oauth2.Config{ClientID: cfg.ClientID,
		ClientSecret: cfg.ClientSecret, RedirectURL: cfg.RedirectURL, Endpoint: oauth2.Endpoint{
			AuthURL: web + "/login/oauth/authorize", TokenURL: web + "/login/oauth/access_token",
			AuthStyle: oauth2.AuthStyleInParams}}}
	a, err := authenticate(p, cfg.RedirectURL, githubSessionTTL, cfg.Refresh, cfg.Idle, cfg.Sessions, cfg.Log)
	if err != nil {
		return nil, err
	}
	a.changed = cfg.RolesChanged
	a.noGrant = "No team in " + cfg.HomeOrg + " grants you a role, so you were not signed in. Ask an owner of " +
		cfg.HomeOrg + " to add you to a team that grants one."
	return a, nil
}

// homeGrants reads the role map as grants by the home org's teams and owners, in a stable order so
// what granted a role reads the same at every sign-in.
func homeGrants(home string, roleMap map[string]string) ([]membershipGrant, error) {
	grants := make([]membershipGrant, 0, len(roleMap))
	for key, role := range roleMap {
		g := membershipGrant{key: key, role: role}
		group, suffix, owners := strings.Cut(key, ":")
		g.org, g.team, _ = strings.Cut(group, "/")
		if g.org == "" || (owners && (suffix != "owners" || g.team != "")) || strings.Contains(g.team, "/") {
			return nil, fmt.Errorf("access: %q is not org/team or org:owners", key)
		}
		if !strings.EqualFold(g.org, home) {
			return nil, fmt.Errorf("access: %s names %s, but only the home org, %s, grants a role", key, g.org, home)
		}
		if !owners && g.team == "" {
			return nil, fmt.Errorf("access: %s would grant every member of %s a role; name a team, %s/<team>, or %s:owners",
				key, g.org, g.org, g.org)
		}
		g.owners = owners
		grants = append(grants, g)
	}
	slices.SortFunc(grants, func(a, b membershipGrant) int { return strings.Compare(a.key, b.key) })
	return grants, nil
}

// teamsExist refuses a grant by a team its organization does not have, which would grant nobody.
func teamsExist(ctx context.Context, app GitHub, grants []membershipGrant) error {
	for _, g := range grants {
		if g.team == "" {
			continue
		}
		exists, err := app.TeamExists(ctx, g.org, g.team)
		if err != nil {
			return fmt.Errorf("access: whether %s exists could not be read: %w", g.key, err)
		}
		if !exists {
			return fmt.Errorf("access: %s names a team %s does not have", g.key, g.org)
		}
	}
	return nil
}

// errNeverExpires is a sign-in token GitHub issued with no expiry, which ABOM will not let go of
// unrevoked.
var errNeverExpires = errors.New("GitHub issued a sign-in token that never expires; turn on " +
	"Expire user authorization tokens in the home App's settings")

// noGrant is a sign-in by someone none of the grants names, who is therefore not signed in.
type noGrant struct {
	who     string
	checked []string
}

func (e noGrant) Error() string {
	return fmt.Sprintf("%s holds none of the grants checked: %s", e.who, strings.Join(e.checked, ", "))
}

func (g *gitHubProvider) authorizeURL(l login) string {
	return g.oauth.AuthCodeURL(l.State, oauth2.S256ChallengeOption(l.Verifier))
}

// identify exchanges the code with this attempt's verifier, and reads whose the token is.
func (g *gitHubProvider) identify(ctx context.Context, code string, l login) (User, error) {
	token, err := g.oauth.Exchange(ctx, code, oauth2.VerifierOption(l.Verifier))
	if err != nil {
		return User{}, fmt.Errorf("the code could not be exchanged: %w", err)
	}
	// The token is dropped unrevoked, since revoking it ends the person's authorization of the App,
	// so it is only let go of while GitHub expires it. One that never expires is refused, and revoked:
	// left alone it would stay valid for ever.
	if token.Expiry.IsZero() {
		if err := g.app.RevokeUserToken(ctx, token.AccessToken); err != nil {
			return User{}, fmt.Errorf("%w, and it could not be revoked: %v", errNeverExpires, err)
		}
		return User{}, errNeverExpires
	}
	who, err := g.app.WhoIs(ctx, token.AccessToken)
	if err != nil {
		return User{}, fmt.Errorf("GitHub did not say who signed in: %w", err)
	}
	u := User{ID: g.web + "#" + strconv.FormatInt(who.ID, 10), Name: who.Name, Username: who.Login}
	if u.Role, u.Grants, err = g.roleOf(ctx, who.ID); err != nil {
		return User{}, fmt.Errorf("%s's memberships could not be read: %w", who.Login, err)
	}
	if u.Role == "" {
		checked := make([]string, 0, len(g.grants))
		for _, gr := range g.grants {
			checked = append(checked, gr.key)
		}
		return User{}, noGrant{who: who.Login, checked: checked}
	}
	u.Claimed = make([]string, 0, len(u.Grants))
	for _, gr := range u.Grants {
		u.Claimed = append(u.Claimed, gr.By)
	}
	return u, nil
}

// name is GitHub, saying which server when it is not github.com.
func (g *gitHubProvider) name() string {
	if host := strings.TrimPrefix(strings.TrimPrefix(g.web, "https://"), "http://"); host != "github.com" {
		return "GitHub at " + host
	}
	return "GitHub"
}

// reread reads the role of the account the session names, by its ID, so a login renamed and taken by
// somebody else is never read as theirs.
func (g *gitHubProvider) reread(ctx context.Context, u User) (string, bool, error) {
	_, id, _ := strings.Cut(u.ID, "#")
	account, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return "", true, fmt.Errorf("%q names no GitHub account", u.ID)
	}
	role, _, err := g.roleOf(ctx, account)
	return role, true, err
}

// roleOf is the highest role any membership grants, and the entries that granted one.
func (g *gitHubProvider) roleOf(ctx context.Context, account int64) (string, []Grant, error) {
	read := map[string]string{}
	membership := func(org, team string) (string, error) {
		key := org + "/" + team
		if role, ok := read[key]; ok {
			return role, nil
		}
		role, err := g.app.Role(ctx, org, team, account)
		read[key] = role
		return role, err
	}
	granted := []Grant{}
	for _, gr := range g.grants {
		role, err := membership(gr.org, gr.team)
		if err != nil {
			return "", nil, err
		}
		if role == "" || (gr.owners && role != "admin") {
			continue
		}
		granted = append(granted, Grant{By: gr.key, Role: gr.role})
	}
	return highest(granted), granted, nil
}
