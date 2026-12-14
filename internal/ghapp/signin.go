package ghapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// MembersPermissions reads which organization and team a person belongs to, for signing them in.
var MembersPermissions = PermissionSet{"members": "read"}

// SignInUser is a person GitHub vouched for through the App's user authorization.
type SignInUser struct {
	ID    int64
	Login string
	Name  string
}

// Web is where people sign in: the host the API serves, which on GitHub.com drops its api. prefix.
func (a *App) Web() string {
	scheme := "https"
	if u, err := url.Parse(a.base()); err == nil && u.Scheme != "" {
		scheme = u.Scheme
	}
	return scheme + "://" + a.Host()
}

// WhoIs reads whose a user token is. ABOM keeps no token that acts as a person: this one is read once
// and dropped, and the App's installation reads everything else. It is not revoked, because revoking
// a GitHub App's user token ends the person's authorization of the App, and GitHub would ask them to
// authorize it again at every sign-in.
func (a *App) WhoIs(ctx context.Context, token string) (SignInUser, error) {
	var who struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := a.call(ctx, http.MethodGet, "/user", token, &who, a.Credentials.ClientSecret); err != nil {
		return SignInUser{}, fmt.Errorf("reading who signed in: %w", err)
	}
	if who.ID == 0 || who.Login == "" {
		return SignInUser{}, errors.New("GitHub did not say who signed in")
	}
	return SignInUser{ID: who.ID, Login: who.Login, Name: who.Name}, nil
}

// RevokeUserToken ends a user token. Sign-in revokes only one GitHub issued with no expiry, which it
// refuses: revoking ends the person's authorization of the App, and an unrevoked one would stay valid.
func (a *App) RevokeUserToken(ctx context.Context, token string) error {
	body, err := json.Marshal(map[string]string{"access_token": token})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		a.base()+"/applications/"+url.PathEscape(a.Credentials.ClientID)+"/token", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(a.Credentials.ClientID, a.Credentials.ClientSecret)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if _, _, err := Do(a.HTTP, req, token, a.Credentials.ClientSecret); err != nil {
		return fmt.Errorf("revoking a user token: %w", err)
	}
	return nil
}

// Role is the account's role in org, "admin" or "member", or in org's team when team is named,
// "maintainer" or "member"; empty when it is not an active member. It is asked by account ID, so a
// login renamed and taken by somebody else is never read as theirs, with a members-only token.
func (a *App) Role(ctx context.Context, org, team string, account int64) (string, error) {
	token, _, err := a.TokenWith(ctx, org, MembersPermissions, false)
	if err != nil {
		return "", err
	}
	var who struct {
		Login string `json:"login"`
	}
	err = a.call(ctx, http.MethodGet, "/user/"+strconv.FormatInt(account, 10), token, &who)
	switch {
	case errors.Is(err, ErrNotFound):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("reading account %d: %w", account, err)
	}
	path := "/orgs/" + url.PathEscape(org) + "/memberships/" + url.PathEscape(who.Login)
	if team != "" {
		path = "/orgs/" + url.PathEscape(org) + "/teams/" + url.PathEscape(team) + "/memberships/" + url.PathEscape(who.Login)
	}
	var membership struct {
		State string `json:"state"`
		Role  string `json:"role"`
	}
	err = a.call(ctx, http.MethodGet, path, token, &membership)
	switch {
	case errors.Is(err, ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case membership.State != "active":
		return "", nil
	}
	return membership.Role, nil
}

// TeamExists reports whether org has the team, read with a members-only token: a grant naming a team
// the organization does not have grants nobody, which is worth refusing before anyone signs in.
func (a *App) TeamExists(ctx context.Context, org, team string) (bool, error) {
	token, _, err := a.TokenWith(ctx, org, MembersPermissions, false)
	if err != nil {
		return false, err
	}
	err = a.call(ctx, http.MethodGet, "/orgs/"+url.PathEscape(org)+"/teams/"+url.PathEscape(team), token, nil)
	switch {
	case errors.Is(err, ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading team %s/%s: %w", org, team, err)
	}
	return true, nil
}
