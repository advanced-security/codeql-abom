package expand

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// Git's exit status is 128 for a resolver outage and for a deleted repository alike, so the text is
// the only evidence of which one happened. These are Git's own words, from git 2.4x over HTTPS and
// a local path, as a clone, a fetch of a commit and an ls-remote print them.
func TestEachFailureIsClassedByWhatTheRemoteSaid(t *testing.T) {
	for text, want := range map[string]failureClass{
		"fatal: unable to access 'https://github.com/octo/app.git/': Could not resolve host: github.com":           failTransient,
		"fatal: unable to access 'https://github.com/octo/app.git/': Failed to connect to github.com port 443":     failTransient,
		"fatal: unable to access 'https://github.com/octo/app.git/': Connection timed out after 300000 ms":         failTransient,
		"fatal: unable to access 'https://github.com/octo/app.git/': OpenSSL SSL_read: SSL_ERROR_SYSCALL, errno 0": failTransient,
		"fatal: unable to access 'https://github.com/octo/app.git/': The requested URL returned error: 502":        failTransient,
		"fatal: unable to access 'https://github.com/octo/app.git/': The requested URL returned error: 429":        failTransient,
		"error: RPC failed; curl 92 HTTP/2 stream 5 was not closed cleanly\nfatal: early EOF":                      failTransient,
		"fatal: the remote end hung up unexpectedly":                                                               failTransient,
		"signal: killed":                       failTransient,
		"context deadline exceeded":            failTransient,
		"something no rule here has ever seen": failTransient,
		"":                                     failTransient,

		"fatal: could not read Username for 'https://github.com': terminal prompts disabled":                           failAccess,
		"remote: Invalid username or password.\nfatal: Authentication failed for 'https://github.com/o/r/'":            failAccess,
		"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403":                 failAccess,
		"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 401":                 failAccess,
		"remote: Repository not found.\nfatal: repository 'https://github.com/o/r.git/' not found":                     failAccess,
		"fatal: repository '/tmp/x/does-not-exist' does not exist":                                                     failAccess,
		"fatal: '/tmp/x/gone' does not appear to be a git repository\nfatal: Could not read from remote repository.":   failAccess,
		"the GitHub App is not installed on this account: actions, so a private repository there cannot be read":       failAccess,
		(&ghapp.StatusError{URL: "https://api.github.com/repos/actions/x", Code: 404, Uninstalled: "actions"}).Error(): failAccess,

		"Cloning into '.'...\nwarning: Could not find remote branch 0.0.3 to clone.\nfatal: Remote branch 0.0.3 not found in upstream origin": failAbsent,
		"fatal: remote error: upload-pack: not our ref 0123456789abcdef0123456789abcdef01234567":                                              failAbsent,
		"fatal: couldn't find remote ref refs/tags/v9":                                                                                        failAbsent,
		"reference missing: octo/app has no v9":                                                                                               failAbsent,
	} {
		if got := classifyFailure(text); got != want {
			t.Errorf("classifyFailure(%q) = %q, want %q", text, got, want)
		}
	}
}

// Only an answer a later read would repeat ends coverage; a retry costs a clone, and a wrong
// terminal state costs coverage nobody notices losing.
func TestOnlyAnAnswerThatWouldRepeatIsTerminal(t *testing.T) {
	for class, want := range map[failureClass]bool{failTransient: false, failAccess: true, failAbsent: true} {
		if got := class.terminal(); got != want {
			t.Errorf("%s.terminal() = %v, want %v", class, got, want)
		}
	}
}

// A credential presented and refused is told apart from a refused repository, and from none presented:
// a new token fixes the first, and nothing ABOM holds fixes the others.
func TestOnlyTheCredentialItselfBeingRefusedIsRejected(t *testing.T) {
	for text, want := range map[string]bool{
		"remote: Invalid username or password.\nfatal: Authentication failed for 'https://github.com/o/r/'":                     true,
		(&ghapp.StatusError{URL: "https://api.github.com/repos/o/r", Code: 401, Body: `{"message":"Bad credentials"}`}).Error(): true,
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled":                                    false,
		(&ghapp.StatusError{URL: "https://api.github.com/repos/o/r", Code: 404, Body: `{"message":"Not Found"}`}).Error():       false,
		(&ghapp.StatusError{URL: "https://api.github.com/repos/o/r", Code: 403, Body: `{"message":"Forbidden"}`}).Error():       false,
		"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403":                          false,
		"remote: Repository not found.\nfatal: repository 'https://github.com/o/r.git/' not found":                              false,
		"fatal: couldn't find remote ref refs/tags/v9":                                                                          false,
		"fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com":                             false,
	} {
		if got := credentialRefused(text); got != want {
			t.Errorf("credentialRefused(%q) = %v, want %v", text, got, want)
		}
	}
}

// A failure's stored reason is bounded, and keeps how the failure ended as well as what was being
// done: CodeQL names the problem last, after kilobytes of what it was doing.
func TestAStoredReasonKeepsHowTheFailureEnded(t *testing.T) {
	said := "creating the database at v1: " + strings.Repeat("Running extractor… ", 110) +
		"A fatal error occurred: Evaluator heap must be at least 384.00 MiB"
	reason := reasonOf(errors.New(said))
	if len(reason) > 300 || !utf8.ValidString(reason) {
		t.Errorf("the reason is %d bytes, valid UTF-8 %v; want at most 300 of whole characters", len(reason), utf8.ValidString(reason))
	}
	for _, want := range []string{"creating the database", "Evaluator heap must be at least 384.00 MiB"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the reason %q lost %q", reason, want)
		}
	}
}
