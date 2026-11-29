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

// GitHub is the App whose installations read people's memberships.
type GitHub interface {
	// WhoIs reads whose a user token is, and revokes it.
	WhoIs(ctx context.Context, token string) (GitHubUser, error)
	// Role is the account's role in org, "admin" for an owner, or in org's team when team is named;
	// empty when it is not an active member.
	Role(ctx context.Context, org, team string, account int64) (string, error)
}

// GitHubConfig signs people in through ABOM's own App.
type GitHubConfig struct {
	App GitHub
	// Web is where people sign in, such as https://github.com; it qualifies every account ID, as an
	// issuer does a subject.
	Web string
	// ClientID and ClientSecret are the App's: GitHub exchanges a sign-in for nothing else.
	ClientID, ClientSecret string
	RedirectURL            string
	// RoleMap grants ABOM roles by membership: "org/team" for a team's members, "org" for every
	// member of the organization, and "org:owners" for its owners alone.
	RoleMap map[string]string
	// Refresh is how old a role may be before a request that changes something reads it again.
	Refresh time.Duration
	// Sessions keeps who is signed in across restarts; nil holds them in memory alone.
	Sessions SessionStore
	Log      io.Writer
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

// NewGitHub readies sign-in through GitHub. A role map entry naming no organization, or no ABOM
// role, is refused here rather than read as granting nothing.
func NewGitHub(cfg GitHubConfig) (*Authenticator, error) {
	if cfg.App == nil || cfg.Web == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("access: an App, its client ID, its web address and a redirect URL are required")
	}
	if cfg.ClientSecret == "" {
		return nil, errors.New("access: GitHub exchanges a sign-in only for the App's client secret, generated in " +
			"its settings on GitHub")
	}
	if len(cfg.RoleMap) == 0 {
		return nil, errors.New("access: a GitHub role map is required, or nobody who signs in holds a role")
	}
	if err := roles(cfg.RoleMap); err != nil {
		return nil, err
	}
	web := strings.TrimSuffix(cfg.Web, "/")
	p := &gitHubProvider{app: cfg.App, web: web, oauth: oauth2.Config{ClientID: cfg.ClientID,
		ClientSecret: cfg.ClientSecret, RedirectURL: cfg.RedirectURL, Endpoint: oauth2.Endpoint{
			AuthURL: web + "/login/oauth/authorize", TokenURL: web + "/login/oauth/access_token",
			AuthStyle: oauth2.AuthStyleInParams}}}
	for key, role := range cfg.RoleMap {
		g := membershipGrant{key: key, role: role}
		group, suffix, owners := strings.Cut(key, ":")
		g.org, g.team, _ = strings.Cut(group, "/")
		if g.org == "" || (owners && (suffix != "owners" || g.team != "")) || strings.Contains(g.team, "/") {
			return nil, fmt.Errorf("access: %q is not org, org/team or org:owners", key)
		}
		g.owners = owners
		p.grants = append(p.grants, g)
	}
	// In a stable order, so what granted a role reads the same at every sign-in.
	slices.SortFunc(p.grants, func(a, b membershipGrant) int { return strings.Compare(a.key, b.key) })
	return authenticate(p, cfg.RedirectURL, githubSessionTTL, cfg.Refresh, cfg.Sessions, cfg.Log)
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
	who, err := g.app.WhoIs(ctx, token.AccessToken)
	if err != nil {
		return User{}, fmt.Errorf("GitHub did not say who signed in: %w", err)
	}
	u := User{ID: g.web + "#" + strconv.FormatInt(who.ID, 10), Name: who.Name, Username: who.Login}
	if u.Role, u.Grants, err = g.roleOf(ctx, who.ID); err != nil {
		return User{}, fmt.Errorf("%s's memberships could not be read: %w", who.Login, err)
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
