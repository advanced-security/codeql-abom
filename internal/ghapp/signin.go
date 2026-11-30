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
	"time"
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

// WhoIs reads whose a user token is, then revokes it: ABOM keeps no token that acts as a person, and
// the App's installation reads everything else.
func (a *App) WhoIs(ctx context.Context, token string) (SignInUser, error) {
	defer a.revoke(token)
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

// revoke ends a user token as soon as it has said whose it is. Best effort: it expires anyway, and
// nothing ABOM holds can use it.
func (a *App) revoke(token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"access_token": token})
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		a.base()+"/applications/"+url.PathEscape(a.Credentials.ClientID)+"/token", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.SetBasicAuth(a.Credentials.ClientID, a.Credentials.ClientSecret)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	client := a.HTTP
	if client == nil {
		client = defaultHTTP
	}
	if resp, err := client.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

// notFound reports whether GitHub answered that what was asked for does not exist.
func notFound(err error) bool {
	var refused *statusError
	return errors.As(err, &refused) && refused.Status == http.StatusNotFound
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
	case notFound(err):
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
	case notFound(err):
		return "", nil
	case err != nil:
		return "", err
	case membership.State != "active":
		return "", nil
	}
	return membership.Role, nil
}
