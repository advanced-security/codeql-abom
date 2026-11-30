package ghapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A next page is asked for with the same token, so only a link on the configured API is followed.
func TestANextPageIsFollowedOnlyOnTheConfiguredAPI(t *testing.T) {
	for _, c := range []struct {
		base, link, want string
		refused          bool
	}{
		{"https://api.github.com", `<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=9>; rel="last"`,
			"https://api.github.com/x?page=2", false},
		{"https://api.github.com/", `<https://api.github.com/x?page=1>; rel="prev"`, "", false},
		{"https://api.github.com", "", "", false},
		{"https://api.github.com", `<https://elsewhere.example/x?page=2>; rel="next"`, "", true},
		{"https://api.github.com", `<https://api.github.com.elsewhere.example/x?page=2>; rel="next"`, "", true},
		{"https://ghe.example/api/v3", `<https://ghe.example/api/v3/orgs/o/repos?page=2>; rel="next"`,
			"https://ghe.example/api/v3/orgs/o/repos?page=2", false},
		{"https://ghe.example/api/v3", `<https://ghe.example/login?page=2>; rel="next"`, "", true},
	} {
		got, err := Next(http.Header{"Link": {c.link}}, c.base)
		if got != c.want || (err != nil) != c.refused {
			t.Errorf("Next(%q on %s) = %q, %v; want %q, refused %v", c.link, c.base, got, err, c.want, c.refused)
		}
	}
}

// A refusal is scrubbed whole and only then shortened: shortened first, a credential straddling the
// cut would survive in part, where no scrub could recognize it.
func TestARefusalIsScrubbedBeforeItIsShortened(t *testing.T) {
	const token = "ghs_0123456789abcdefghijklmnopqrstuvwxyz"
	req := httptest.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r/contents/x?ref=main", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	body := `{"message":"you sent ` + token + `","padding":"` + strings.Repeat("x", maxRefusal-60) + token + `"}`

	refused := Refusal(req, http.StatusForbidden, []byte(body))
	said := refused.Error() + refused.Message
	for _, part := range []string{token, token[:12], token[len(token)-12:]} {
		if strings.Contains(said, part) {
			t.Errorf("%q survives in %q", part, said)
		}
	}
	if want := "https://api.github.com/repos/o/r/contents/x?<redacted> returned 403: "; !strings.HasPrefix(refused.Error(), want) {
		t.Errorf("Error() = %q; want it to start %q", refused.Error(), want)
	}
	if refused.Message != "you sent [redacted]" || len(refused.Body) > maxRefusal {
		t.Errorf("message %q, body of %d bytes", refused.Message, len(refused.Body))
	}
}
