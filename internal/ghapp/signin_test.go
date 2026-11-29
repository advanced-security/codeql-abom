package ghapp

import (
	"context"
	"slices"
	"testing"
)

func signInApp(t *testing.T) (*fakeGitHub, *App) {
	t.Helper()
	key, _ := testKeys(t)
	c := newClock()
	f := newFakeGitHub(t, key, c.Now, fakeInstallation{ID: 1, Login: "acme", Type: "Organization", Selection: "all"})
	a := f.app(c.Now)
	a.Credentials.ClientSecret = testClientSecret
	return f, a
}

// Signing in reads who the person is with a user token used once, then revoked: ABOM keeps no token
// that acts as a person, and its own App reads everything else.
func TestSigningInReadsWhoThePersonIsAndKeepsNoUserToken(t *testing.T) {
	f, a := signInApp(t)
	f.people["ghu_signed-in"] = fakePerson{ID: 583231, Login: "octocat", Name: "The Octocat"}

	who, err := a.WhoIs(context.Background(), "ghu_signed-in")

	if err != nil || who != (SignInUser{ID: 583231, Login: "octocat", Name: "The Octocat"}) {
		t.Fatalf("WhoIs = %+v, %v", who, err)
	}
	if !slices.Contains(f.revoked, "ghu_signed-in") {
		t.Errorf("the user token was not revoked after use; revoked %v", f.revoked)
	}
	if _, err := a.WhoIs(context.Background(), "ghu_signed-in"); err == nil {
		t.Error("a revoked user token still said who it was")
	}
}

// Who belongs where is read for an account, by its ID, with the installation's token carrying
// members: read and nothing else: an owner, a member and a team member, and nobody for anyone else.
func TestRolesAreReadWithAMembersOnlyInstallationToken(t *testing.T) {
	f, a := signInApp(t)
	f.people["ghu_1"] = fakePerson{ID: 1, Login: "octocat"}
	f.people["ghu_2"] = fakePerson{ID: 2, Login: "hubot"}
	f.people["ghu_3"] = fakePerson{ID: 3, Login: "stranger"}
	f.members["acme"] = map[string]string{"octocat": "admin", "hubot": "member"}
	f.members["acme/abom-operators"] = map[string]string{"hubot": "member"}

	for _, c := range []struct {
		org, team string
		account   int64
		want      string
	}{
		{"acme", "", 1, "admin"},
		{"acme", "", 2, "member"},
		{"acme", "abom-operators", 2, "member"},
		{"acme", "abom-operators", 1, ""},
		{"acme", "", 3, ""},
		{"acme", "", 4, ""},
	} {
		got, err := a.Role(context.Background(), c.org, c.team, c.account)
		if err != nil || got != c.want {
			t.Errorf("Role(%s, %q, %d) = %q, %v; want %q", c.org, c.team, c.account, got, err, c.want)
		}
	}
	for token, perms := range f.carries {
		if perms["members"] != "" && len(perms) != 1 {
			t.Errorf("token %s carries %v; a membership read needs members: read alone", token, perms)
		}
	}
}

// An installation that has not approved everything the App asks for names what it lacks, so its
// owners know what to approve before people can sign in.
func TestAnInstallationNamesThePermissionsItHasNotApproved(t *testing.T) {
	granted := map[string]string{}
	for _, g := range Permissions {
		granted[g.Permission] = g.Access
	}
	if got := Unapproved(granted); len(got) != 0 {
		t.Errorf("an installation that approved everything lacks %v", got)
	}
	delete(granted, "members")
	if got := Unapproved(granted); !slices.Equal(got, []string{"members: read"}) {
		t.Errorf("Unapproved = %v; want members: read", got)
	}
}
