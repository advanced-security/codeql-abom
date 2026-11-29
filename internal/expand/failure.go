package expand

import (
	"regexp"
	"strings"
)

// failureClass is why a read of a repository failed, and so whether reading again could change the
// answer. Git exits 128 for a resolver outage and for a deleted repository alike, so it is read from
// what the remote said.
type failureClass string

const (
	// failTransient is anything a later read could answer: the network, the host, a limit, a
	// deadline, and everything not recognized below.
	failTransient failureClass = "transient"
	// failAccess is the remote refusing this credential, or not showing it the repository. Only a
	// change of access fixes it.
	failAccess failureClass = "access"
	// failAbsent is the remote answering and the reference not being among its refs.
	failAbsent failureClass = "absent"
)

// terminal reports whether the answer would repeat until something outside ABOM changes.
func (c failureClass) terminal() bool { return c == failAccess || c == failAbsent }

var httpStatus = regexp.MustCompile(`returned error: (\d{3})`)

// Lower-cased phrases. A remote that names a branch says it was not found; a fetch by commit says
// the commit is not one of its refs.
var (
	absentPhrases = []string{"not found in upstream origin", "not our ref", "couldn't find remote ref",
		"reference missing"}
	accessPhrases = []string{"could not read username", "could not read password", "authentication failed",
		"invalid username or password", "repository not found", "does not exist", "permission denied",
		"app is not installed", "does not appear to be a git repository"}
)

// rejectedPhrases are the words for a remote refusing a credential presented to it: Git's, and the
// REST answer's as catalog words it. Git asking for a username is none presented, which no token
// ABOM mints could change where it reads without an App.
var rejectedPhrases = []string{"authentication failed", "invalid username or password", "returned 401"}

// credentialRefused reports the remote refusing the credential itself. Access is still the class:
// only a new credential changes the answer, and a token GitHub revoked early is one a new one replaces.
func credentialRefused(text string) bool {
	return containsAny(strings.ToLower(text), rejectedPhrases)
}

// classifyFailure reads Git's or GitHub's own words. A failure that fits no rule is transient: a
// wrong retry costs a clone, and a wrong terminal answer costs coverage nobody notices losing.
func classifyFailure(text string) failureClass {
	lower := strings.ToLower(text)
	if m := httpStatus.FindStringSubmatch(lower); m != nil {
		switch m[1] {
		case "401", "403", "404":
			return failAccess
		default:
			return failTransient
		}
	}
	switch {
	case containsAny(lower, absentPhrases):
		return failAbsent
	case containsAny(lower, accessPhrases):
		return failAccess
	}
	return failTransient
}

func containsAny(s string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}
