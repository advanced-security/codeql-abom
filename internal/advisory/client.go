package advisory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// DefaultBatchSize is how many packages one query names.
//
// The API accepts far more, but the whole batch travels in the query string, so batches are
// kept small enough that a long list of owner/repo names cannot overrun a URL length limit.
const DefaultBatchSize = 50

// DefaultBaseURL is the public API.
const DefaultBaseURL = "https://api.github.com"

// Client queries advisories for a set of packages.
type Client struct {
	HTTP    *http.Client
	BaseURL string
	// Tokens reads with the App's designated installation, or Static with your own token. Without one
	// the API allows 60 requests an hour, too few for an organization-sized package list.
	Tokens    ghapp.TokenSource
	BatchSize int
	// Pace is the pool advisory reads draw on. Nil asks without limit and records nothing.
	Pace *work.TokenPool
	// OnBatch reports progress; batches is the total, done the number completed.
	OnBatch func(done, batches, advisories int)
}

func (c *Client) baseURL() string {
	if c.BaseURL == "" {
		return DefaultBaseURL
	}
	return strings.TrimSuffix(c.BaseURL, "/")
}

func (c *Client) batchSize() int {
	if c.BatchSize <= 0 {
		return DefaultBatchSize
	}
	return c.BatchSize
}

// Fetch returns every advisory affecting the given packages.
//
// Packages must be repository-scoped names such as "actions/checkout"; the API does not know
// about subpath actions.
func (c *Client) Fetch(ctx context.Context, packages []string) ([]Advisory, error) {
	batches := Batch(packages, c.batchSize())

	seen := map[string]bool{}
	var out []Advisory
	for i, batch := range batches {
		next := c.baseURL() + "/advisories?" + url.Values{
			"ecosystem": {"actions"},
			"per_page":  {"100"},
			"affects":   {strings.Join(batch, ",")},
		}.Encode()

		// A batch can span pages.
		for next != "" {
			if err := c.Pace.Wait(ctx); err != nil {
				return out, err
			}
			page, following, err := c.get(ctx, next)
			if err != nil {
				return out, err
			}
			for _, a := range page {
				if seen[a.GHSAID] {
					continue
				}
				seen[a.GHSAID] = true
				out = append(out, a)
			}
			next = following
		}

		if c.OnBatch != nil {
			c.OnBatch(i+1, len(batches), len(out))
		}
	}
	return out, nil
}

// get reads one page, once more with a new token where GitHub rejected the App's: one it revoked
// early would otherwise fail every read until it expired.
func (c *Client) get(ctx context.Context, endpoint string) ([]Advisory, string, error) {
	tokens := c.Tokens
	if tokens == nil {
		tokens = ghapp.Static("")
	}
	for rejected := false; ; rejected = true {
		// Advisories belong to no account, so the designated installation reads them.
		token, _, err := tokens.Token(ctx, "")
		if err != nil {
			return nil, "", fmt.Errorf("choosing a credential for advisories: %w", err)
		}
		req, err := ghapp.NewRequest(ctx, http.MethodGet, endpoint, token, nil)
		if err != nil {
			return nil, "", err
		}
		body, header, err := ghapp.Do(c.HTTP, req)
		var refused *ghapp.StatusError
		if header != nil {
			code := http.StatusOK
			if errors.As(err, &refused) {
				code = refused.Code
			}
			c.account(code, header)
		}
		switch {
		case errors.As(err, &refused) && header.Get("X-RateLimit-Remaining") == "0":
			return nil, "", fmt.Errorf("advisory rate limit exhausted (resets at %s); set GITHUB_TOKEN to raise it",
				header.Get("X-RateLimit-Reset"))
		case errors.As(err, &refused) && refused.Code == http.StatusUnauthorized && !rejected && tokens.Reject(token):
			continue
		case err != nil:
			return nil, "", fmt.Errorf("querying advisories: %w", err)
		}
		page, err := Parse(bytes.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		next, err := ghapp.Next(header, c.baseURL())
		return page, next, err
	}
}

// account records what GitHub charged the answer and what it reported left. A refusal for want of
// budget charged nothing; nothing here reads conditionally, so every other answer cost one.
func (c *Client) account(code int, header http.Header) {
	refused := code == http.StatusTooManyRequests ||
		(code == http.StatusForbidden && header.Get("X-RateLimit-Remaining") == "0")
	charged := 1
	if refused {
		charged = 0
	}
	c.Pace.Spend(1, charged)
	if resource := header.Get("X-RateLimit-Resource"); resource != "" && !strings.EqualFold(resource, work.ResourceCore) {
		return
	}
	remaining, err := strconv.Atoi(header.Get("X-RateLimit-Remaining"))
	if err != nil {
		return
	}
	seen := work.Reading{Known: true, Remaining: remaining}
	seen.Limit, _ = strconv.Atoi(header.Get("X-RateLimit-Limit"))
	if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		seen.ResetAt = time.Unix(reset, 0)
	}
	c.Pace.Observe(seen)
}

// Batch splits packages into query-sized groups.
func Batch(packages []string, size int) [][]string {
	if size <= 0 {
		size = DefaultBatchSize
	}
	var out [][]string
	for start := 0; start < len(packages); start += size {
		end := start + size
		if end > len(packages) {
			end = len(packages)
		}
		out = append(out, packages[start:end])
	}
	return out
}
