package ghapp

import (
	"context"
	"maps"
	"slices"
	"testing"
)

func signInApp(t *testing.T) (*fakeGitHub, *App) {
	t.Helper()
	key, _ := testKeys(t)
	c := newClock()
	f := newFakeGitHub(t, key, c.Now, fakeInstallation{ID: 1, Login: "acme", Type: "Organization", Selection: "selected",
		Repos: []string{"queries"}, Granted: maps.Clone(HomePermissions)})
	a := f.app(c.Now)
	a.Credentials.ClientSecret = testClientSecret
	return f, a
}

// Signing in reads who the person is and leaves their authorization of the App in place. Revoking a
// GitHub App's user token ends that authorization, so GitHub would ask them to authorize the App
// again at every sign-in, and report each sign-in to the App as the person revoking it.
func TestSigningInReadsWhoThePersonIsAndLeavesTheirAuthorizationInPlace(t *testing.T) {
	f, a := signInApp(t)
	f.people["ghu_signed-in"] = fakePerson{ID: 583231, Login: "octocat", Name: "The Octocat"}

	who, err := a.WhoIs(context.Background(), "ghu_signed-in")

	if err != nil || who != (SignInUser{ID: 583231, Login: "octocat", Name: "The Octocat"}) {
		t.Fatalf("WhoIs = %+v, %v", who, err)
	}
	if len(f.revoked) != 0 {
		t.Errorf("signing in revoked %v, which ends the person's authorization of the App", f.revoked)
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

// An installation that has not approved everything the reader asks for names what it lacks, so its
// owners know what to approve before ABOM can read what it needs.
func TestAnInstallationNamesThePermissionsItHasNotApproved(t *testing.T) {
	granted := map[string]string{}
	for _, g := range Permissions {
		granted[g.Permission] = g.Access
	}
	if got := Unapproved(granted); len(got) != 0 {
		t.Errorf("an installation that approved everything lacks %v", got)
	}
	delete(granted, "security_events")
	if got := Unapproved(granted); !slices.Equal(got, []string{"security_events: read"}) {
		t.Errorf("Unapproved = %v; want security_events: read", got)
	}
}

// An installation holding what the reader does not ask for names it, at the access it holds, so the App's
// owners can take it away: memberships and Copilot requests are the home App's.
func TestAnInstallationNamesWhatItHoldsThatTheReaderDoesNotAskFor(t *testing.T) {
	granted := map[string]string{}
	for _, g := range Permissions {
		granted[g.Permission] = g.Access
	}
	if got := Unrequested(granted); len(got) != 0 {
		t.Errorf("an installation holding exactly what the reader asks for holds %v beyond it", got)
	}
	granted["members"], granted["organization_copilot_requests"], granted["contents"] = "read", "read", "write"
	want := []string{"contents: write", "members: read", "organization_copilot_requests: read"}
	if got := Unrequested(granted); !slices.Equal(got, want) {
		t.Errorf("Unrequested = %v; want %v", got, want)
	}
}

// A grant naming a team the organization does not have grants nobody, so it is refused before anyone
// signs in rather than read as a team with no members.
func TestATeamIsReadAsPresentOrAbsentWithAMembersToken(t *testing.T) {
	f, a := signInApp(t)
	f.members["acme/abom-operators"] = map[string]string{}

	for team, want := range map[string]bool{"abom-operators": true, "abom-operator": false} {
		got, err := a.TeamExists(context.Background(), "acme", team)
		if err != nil || got != want {
			t.Errorf("TeamExists(acme, %s) = %v, %v; want %v", team, got, err, want)
		}
	}
}

// Where GitHub delivers the App's events is its webhook configuration, read as the App: the address it
// was created with may since have been changed in its settings.
func TestAnAppSaysWhereGitHubDeliversItsEvents(t *testing.T) {
	f, a := signInApp(t)
	f.hookURL = "https://smee.io/qZMqBW9relayChannel"

	if got, err := a.DeliveryURL(context.Background()); err != nil || got != f.hookURL {
		t.Errorf("DeliveryURL = %q, %v; want %q", got, err, f.hookURL)
	}
}

// A user token sign-in refuses is revoked, with the App's client credentials.
func TestARefusedUserTokenIsRevoked(t *testing.T) {
	f, a := signInApp(t)

	if err := a.RevokeUserToken(context.Background(), "ghu_refused"); err != nil || !slices.Contains(f.revoked, "ghu_refused") {
		t.Errorf("RevokeUserToken = %v; revoked %v", err, f.revoked)
	}
	a.Credentials.ClientSecret = "not-the-secret"
	if err := a.RevokeUserToken(context.Background(), "ghu_other"); err == nil || slices.Contains(f.revoked, "ghu_other") {
		t.Errorf("a revocation with the wrong client secret = %v; revoked %v", err, f.revoked)
	}
}
