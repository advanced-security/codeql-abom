package ghapp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	apiVersion = "2022-11-28"
	maxAnswer  = 4 << 20
	// maxRefusal is how much of a refusal an error repeats, so an unexpected page cannot flood a log.
	maxRefusal = 512
)

var defaultHTTP = &http.Client{Timeout: 30 * time.Second}

// ErrNotFound is GitHub answering 404: nothing is there, or nothing this credential may see.
var ErrNotFound = errors.New("not found")

// StatusError is GitHub refusing a request, in its own words, with the credentials the request
// carried scrubbed from them.
type StatusError struct {
	// URL is what was asked, its query redacted: a signed download carries its credential there.
	URL  string
	Code int
	// Body is GitHub's answer, scrubbed before it is shortened, or a credential cut in half survives.
	Body string
	// Message is GitHub's own `message`, empty where the body carried none.
	Message string
	// Uninstalled names an owner read with a lent token, which cannot see its private repositories.
	Uninstalled string
	// Absent is what a 404 means where it was asked, said in place of ErrNotFound.
	Absent error
}

func (e *StatusError) Error() string {
	text := fmt.Sprintf("%s returned %d: %s", e.URL, e.Code, e.Body)
	if e.Code == http.StatusNotFound {
		text = fmt.Sprintf("%s: %s", e.URL, cmp.Or(e.Absent, ErrNotFound))
	}
	if e.Uninstalled != "" {
		text += fmt.Sprintf("; %s: %s, so a private repository there cannot be read", ErrNotInstalled, e.Uninstalled)
	}
	return text
}

func (e *StatusError) Unwrap() []error {
	var causes []error
	if e.Code == http.StatusNotFound {
		causes = append(causes, ErrNotFound)
		if e.Absent != nil {
			causes = append(causes, e.Absent)
		}
	}
	if e.Uninstalled != "" {
		causes = append(causes, ErrNotInstalled)
	}
	return causes
}

// Refusal is GitHub answering req with code rather than what was asked, scrubbed of req's bearer and
// of every secret in hide.
func Refusal(req *http.Request, code int, body []byte, hide ...string) *StatusError {
	secrets := append(slices.Clone(hide), bearerOf(req))
	text := scrub(string(body), secrets...)
	var m struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal([]byte(text), &m)
	return &StatusError{URL: scrub(Redact(req.URL.String()), secrets...), Code: code,
		Body: strings.TrimSpace(clip(text)), Message: strings.TrimSpace(clip(m.Message))}
}

func clip(s string) string {
	if len(s) > maxRefusal {
		return s[:maxRefusal]
	}
	return s
}

func bearerOf(req *http.Request) string {
	token, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	return token
}

// NewRequest is a request of GitHub's REST API, as bearer where one is given, sending body as JSON
// where it is not nil.
func NewRequest(ctx context.Context, method, url, bearer string, body any) (*http.Request, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encoding a request to GitHub: %w", err)
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return nil, fmt.Errorf("building a request to GitHub: %w", withoutURL(err))
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req, nil
}

// Do sends req with client, nil for a default, and answers GitHub's body, bounded, and its headers,
// which are nil only where GitHub never answered; any answer but a 2xx is a *StatusError.
func Do(client *http.Client, req *http.Request, hide ...string) ([]byte, http.Header, error) {
	if client == nil {
		client = defaultHTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, withoutURL(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, resp.Header, fmt.Errorf("reading GitHub's answer: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, resp.Header, Refusal(req, resp.StatusCode, body, hide...)
	}
	return body, resp.Header, nil
}

// Next is the URL of the page after this one, empty on the last. A link to anywhere but base is
// refused: the token would follow it.
func Next(header http.Header, base string) (string, error) {
	for _, part := range strings.Split(header.Get("Link"), ",") {
		segments := strings.Split(strings.TrimSpace(part), ";")
		target := strings.TrimSpace(segments[0])
		if len(segments) < 2 || !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}
		for _, attr := range segments[1:] {
			if strings.TrimSpace(attr) != `rel="next"` {
				continue
			}
			next := target[1 : len(target)-1]
			if !strings.HasPrefix(next, strings.TrimSuffix(base, "/")+"/") {
				return "", fmt.Errorf("GitHub's next page is not on %s", Redact(base))
			}
			return next, nil
		}
	}
	return "", nil
}

// Redact strips a URL's query, which is where a signed download carries its credential.
func Redact(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i] + "?<redacted>"
	}
	return u
}

// scrub removes each secret from text. Secrets shorter than eight bytes are not credentials.
func scrub(text string, secrets ...string) string {
	for _, s := range secrets {
		if len(s) >= 8 {
			text = strings.ReplaceAll(text, s, "[redacted]")
		}
	}
	return text
}

// withoutURL drops the URL net/http puts in a transport error: the manifest code travels in one.
func withoutURL(err error) error {
	if ue := new(url.Error); errors.As(err, &ue) {
		return fmt.Errorf("%s request to GitHub failed: %w", ue.Op, ue.Err)
	}
	return err
}
