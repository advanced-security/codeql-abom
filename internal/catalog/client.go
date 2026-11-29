// Package catalog fetches CodeQL databases from the GitHub code scanning API.
//
// The job queue and database catalog themselves live in mrva-system/mrvahepc; this package
// covers the gap they leave, which is the initial collection of databases for repositories
// where code scanning has produced one.
package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/work"
)

// ErrNoDatabase reports a repository with no CodeQL database for the language: the common case, not a failure.
var ErrNoDatabase = errors.New("no codeql database available")

// Database is the metadata GitHub reports for one stored CodeQL database.
type Database struct {
	Repository string
	Language   string
	// CommitOID is the revision the ingest ledger keys on to decide whether ingested results still hold.
	CommitOID string
	Size      int64
	CreatedAt time.Time
	UpdatedAt time.Time
	URL       string
}

// Client talks to the GitHub code scanning CodeQL database endpoints.
type Client struct {
	baseURL string
	http    *http.Client

	// MaxRetries bounds retries after rate limiting.
	MaxRetries int
	// MaxBackoff caps one retry's wait so a far-future reset cannot stall a worker.
	MaxBackoff time.Duration
	// Cache lets an unchanged answer be recognized for a round trip and no primary quota.
	Cache ResponseCache
	// Pace follows the budget GitHub reports; nil asks as fast as the caller can.
	Pace *work.Limiter
	// REST and GraphQL are the pools requests draw on, in the unit each charges; nil asks without limit.
	REST    *work.TokenPool
	GraphQL *work.TokenPool
	// Tokens chooses each request's credential by the account it reads; New's token is Static.
	Tokens ghapp.TokenSource
	// SourcePolicy gates every read of repository content, code-scanning results and commit
	// comparisons (whose answer carries patches). Metadata and eligibility probes skip it.
	SourcePolicy func(context.Context, string) error
	// Route pins RouteGraphQL or RouteREST; empty prefers GraphQL and falls back. A pinned route is never second-guessed.
	Route string

	requests    atomic.Int64
	notModified atomic.Int64
	// points is what GraphQL charged, which is not a request count.
	points atomic.Int64

	budgetMu sync.Mutex
	budget   RateLimit
	// graphqlBudget is its own field: one answer overwriting the other's allowance misreports a crawl.
	graphqlBudget RateLimit

	sleep func(time.Duration)
}

// RateLimit is what GitHub last said was left of the primary budget.
type RateLimit struct {
	// Known separates a budget nobody reported from a budget of nothing, which would stop a crawl entitled to run.
	Known     bool
	Remaining int
	Limit     int
	ResetAt   time.Time
}

// Stats is what a client has spent.
type Stats struct {
	// Requests counts answers received, unchanged ones included: a conditional request is still a round trip.
	Requests int
	// NotModified counts the answers GitHub said were unchanged.
	NotModified int
	// RateLimit is the REST budget the most recent answer reported.
	RateLimit RateLimit
	// GraphQL is reported apart from REST's: they are separate allowances.
	GraphQL RateLimit
	// Points is what GraphQL charged; it is not in the unit of Requests.
	Points int
	// Waits counts requests the pace held back, and Waited how long: a crawl that waited has the rate wrong.
	Waits  int
	Waited time.Duration
}

// Stats reports what this client has spent so far.
func (c *Client) Stats() Stats {
	c.budgetMu.Lock()
	budget := c.budget
	graphql := c.graphqlBudget
	c.budgetMu.Unlock()
	waits, waited := c.Pace.Waited()
	return Stats{
		Requests:    int(c.requests.Load()),
		NotModified: int(c.notModified.Load()),
		RateLimit:   budget,
		GraphQL:     graphql,
		Points:      int(c.points.Load()),
		Waits:       waits,
		Waited:      waited,
	}
}

// observeBudget records what an answer said was left, whatever its status code.
//
// Read here rather than only in `isRateLimited`: a crawl whose first news of its budget is that it
// has none cannot pace itself, only recover.
func (c *Client) observeBudget(resp *http.Response) {
	remaining, err := strconv.Atoi(resp.Header.Get("x-ratelimit-remaining"))
	if err != nil {
		return
	}
	seen := RateLimit{Known: true, Remaining: remaining}
	if v, err := strconv.Atoi(resp.Header.Get("x-ratelimit-limit")); err == nil {
		seen.Limit = v
	}
	if v, err := strconv.ParseInt(resp.Header.Get("x-ratelimit-reset"), 10, 64); err == nil {
		seen.ResetAt = time.Unix(v, 0)
	}
	// A low points budget is no reason to slow per-repository probes, which spend a different one,
	// so the pace follows REST and GraphQL's figure is only recorded.
	resource := resp.Header.Get("x-ratelimit-resource")
	if strings.EqualFold(resource, work.ResourceGraphQL) {
		c.budgetMu.Lock()
		c.graphqlBudget = seen
		c.budgetMu.Unlock()
		c.GraphQL.Observe(seen.reading())
		return
	}
	c.budgetMu.Lock()
	c.budget = seen
	c.budgetMu.Unlock()
	// Search and the other REST allowances are separate budgets the pools do not spend.
	if resource == "" || strings.EqualFold(resource, work.ResourceCore) {
		c.REST.Observe(seen.reading())
	}
	c.followBudget(seen)
}

func (r RateLimit) reading() work.Reading {
	return work.Reading{Known: r.Known, Remaining: r.Remaining, Limit: r.Limit, ResetAt: r.ResetAt}
}

// restCharge is what GitHub charged one REST answer: nothing for an unchanged one or a refusal for want of quota.
func restCharge(resp *http.Response) int {
	if resp.StatusCode == http.StatusNotModified || isRateLimited(resp) {
		return 0
	}
	return 1
}

// paceBelow is the share of the budget that must remain before requests are spaced out.
const paceBelow = 0.2

// followBudget spaces requests out once the budget is running low.
//
// An unknown budget is not a budget of nothing, and an exhausted one is left to the 403 path's
// sleep: zero an hour is how `SetPerHour` spells *unlimited*, so pacing there would make running
// out the fastest setting.
func (c *Client) followBudget(seen RateLimit) {
	if c.Pace == nil || !seen.Known || seen.Remaining <= 0 || seen.ResetAt.IsZero() {
		return
	}
	// A budget that recovered has to lift its own throttle.
	if seen.Limit > 0 && float64(seen.Remaining) > float64(seen.Limit)*paceBelow {
		c.Pace.SetPerHour(0)
		return
	}
	until := time.Until(seen.ResetAt)
	if until <= 0 {
		return
	}
	c.Pace.SetPerHour(int(float64(seen.Remaining) * float64(time.Hour) / float64(until)))
}

// ResponseCache remembers what a URL last answered, so GitHub can be asked whether it still stands.
// Nothing here returns an error: a cache that cannot answer must never be able to fail a read.
type ResponseCache interface {
	Lookup(url string) (etag string, body []byte, ok bool)
	Save(url, etag string, body []byte)
}

// jsonAccept is the only media type remembered: an allowlist, so a binary type added later is not cached by omission.
const jsonAccept = "application/vnd.github+json"

// maxCachedBody bounds what one entry may cost. A page of repositories is tens of kilobytes.
const maxCachedBody = 2 << 20

// maxRefusalBody is how much of a refusal is read, enough to scrub a credential GitHub echoes.
const maxRefusalBody = 64 << 10

// readCloser reattaches a closer to a reader that has been wrapped.
type readCloser struct {
	io.Reader
	io.Closer
}

type answerState struct {
	url       string
	req       *http.Request
	resp      *http.Response
	held      []byte
	cacheable bool
	attempt   int
	retries   int
	// lent names the owner a lent token read for, so a refusal can say its installation is missing.
	lent string
}

// DefaultMaxRetries and DefaultMaxBackoff bound rate-limit handling.
const (
	DefaultMaxRetries = 5
	DefaultMaxBackoff = 2 * time.Minute
)

// New returns a client for the given API base URL, for example https://api.github.com.
func New(baseURL, token string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute}
	}
	return &Client{
		baseURL:    strings.TrimSuffix(baseURL, "/"),
		Tokens:     ghapp.Static(token),
		http:       hc,
		MaxRetries: DefaultMaxRetries,
		MaxBackoff: DefaultMaxBackoff,
		sleep:      time.Sleep,
	}
}

// getJSON reads one JSON answer into out and returns its headers, which paged callers follow.
func (c *Client) getJSON(ctx context.Context, url string, out any, what string) (http.Header, error) {
	resp, err := c.do(ctx, url, jsonAccept)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", what, err)
	}
	return resp.Header, nil
}

// eachPage reads a paged list from url, following GitHub's next links until visit says to stop.
func eachPage[T any](ctx context.Context, c *Client, url, what string, visit func([]T) bool) error {
	for url != "" {
		var page []T
		header, err := c.getJSON(ctx, url, &page, what)
		if err != nil {
			return err
		}
		if visit(page) {
			return nil
		}
		if url, err = ghapp.Next(header, c.baseURL); err != nil {
			return err
		}
	}
	return nil
}

// ListDatabases returns every CodeQL database GitHub holds for the repository.
func (c *Client) ListDatabases(ctx context.Context, repository string) ([]Database, error) {
	owner, name, err := splitRepository(repository)
	if err != nil {
		return nil, err
	}

	var payload []struct {
		Language  string `json:"language"`
		CommitOID string `json:"commit_oid"`
		Size      int64  `json:"size"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
		URL       string `json:"url"`
	}
	url := fmt.Sprintf("%s/repos/%s/%s/code-scanning/codeql/databases", c.baseURL, owner, name)
	if _, err := c.getJSON(ctx, url, &payload, "database list for "+repository); err != nil {
		return nil, noDatabase(err)
	}

	dbs := make([]Database, 0, len(payload))
	for _, p := range payload {
		dbs = append(dbs, Database{
			Repository: repository,
			Language:   p.Language,
			CommitOID:  p.CommitOID,
			Size:       p.Size,
			CreatedAt:  parseTimestamp(p.CreatedAt),
			UpdatedAt:  parseTimestamp(p.UpdatedAt),
			URL:        p.URL,
		})
	}
	return dbs, nil
}

// FindDatabase returns the database for one language without downloading it, so a caller can
// consult the ingest ledger with its CommitOID first.
func (c *Client) FindDatabase(ctx context.Context, repository, language string) (Database, error) {
	dbs, err := c.ListDatabases(ctx, repository)
	if err != nil {
		return Database{}, err
	}
	for _, db := range dbs {
		if strings.EqualFold(db.Language, language) {
			return db, nil
		}
	}
	return Database{}, fmt.Errorf("%s has no %s database: %w", repository, language, ErrNoDatabase)
}

// DownloadDatabase writes the database zip for one language to destPath, renamed into place only
// on success so an interrupted run never leaves a truncated archive a later run mistakes for whole.
func (c *Client) DownloadDatabase(ctx context.Context, repository, language, destPath string) error {
	if err := c.allowSource(ctx, repository); err != nil {
		return err
	}
	owner, name, err := splitRepository(repository)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("creating download directory: %w", err)
	}

	url := fmt.Sprintf("%s/repos/%s/%s/code-scanning/codeql/databases/%s",
		c.baseURL, owner, name, language)
	resp, err := c.do(ctx, url, "application/zip")
	if err != nil {
		return noDatabase(err)
	}
	defer resp.Body.Close()
	return save(resp.Body, destPath, repository+" "+language+" database")
}

// noDatabase reads a 404 from the database endpoints as what it means there.
func noDatabase(err error) error {
	if status := new(ghapp.StatusError); errors.As(err, &status) && status.Code == http.StatusNotFound {
		status.Absent = ErrNoDatabase
	}
	return err
}

// save writes a download to destPath through a temporary file renamed only once it is complete.
func save(body io.Reader, destPath, what string) error {
	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".abom-download-*")
	if err != nil {
		return fmt.Errorf("creating temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := io.Copy(tmp, body); err != nil {
		tmp.Close()
		return fmt.Errorf("downloading %s: %w", what, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temporary file: %w", err)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return fmt.Errorf("finalizing download: %w", err)
	}
	return nil
}

// do issues a request, retrying while GitHub reports rate limiting. A JSON read is conditional on
// what the cache holds for its URL.
func (c *Client) do(ctx context.Context, url, accept string) (*http.Response, error) {
	return c.get(ctx, url, accept, c.Cache != nil && accept == jsonAccept)
}

// doUncached is do for an answer asked for once, which a cache would keep forever and never read.
func (c *Client) doUncached(ctx context.Context, url, accept string) (*http.Response, error) {
	return c.get(ctx, url, accept, false)
}

func (c *Client) get(ctx context.Context, url, accept string, cacheable bool) (*http.Response, error) {
	retries := max(c.MaxRetries, 0)
	rejected := false

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		req, held, lent, err := c.request(ctx, url, accept, cacheable)
		if err != nil {
			return nil, err
		}

		// A client that never retries has a cheaper fallback than waiting for the reset.
		if retries == 0 {
			if reset, spent := c.REST.Exhausted(); spent {
				return nil, fmt.Errorf("rate limited by %s until %s", ghapp.Redact(url), reset.UTC().Format(time.RFC3339))
			}
		}
		if err := c.REST.Wait(ctx); err != nil {
			return nil, err
		}
		if err := c.Pace.Wait(ctx); err != nil {
			return nil, err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("requesting %s: %w", ghapp.Redact(url), err)
		}
		c.requests.Add(1)
		c.observeBudget(resp)
		c.REST.Spend(1, restCharge(resp))
		answer, retry, err := c.answer(answerState{
			url: url, req: req, resp: resp, held: held, cacheable: cacheable, attempt: attempt, retries: retries, lent: lent,
		})
		if !retry && !rejected && c.reject(req, err) {
			rejected = true
			continue
		}
		if !retry {
			return answer, err
		}
	}
}

func (c *Client) request(
	ctx context.Context, url, accept string, cacheable bool,
) (*http.Request, []byte, string, error) {
	req, err := ghapp.NewRequest(ctx, http.MethodGet, url, "", nil)
	if err != nil {
		return nil, nil, "", err
	}
	req.Header.Set("Accept", accept)
	owner, account := ghapp.Subject(url)
	lent, err := c.authorize(ctx, req, owner, account)
	if err != nil {
		return nil, nil, "", err
	}

	var held []byte
	if cacheable {
		if etag, body, ok := c.Cache.Lookup(url); ok && etag != "" {
			req.Header.Set("If-None-Match", etag)
			held = body
		}
	}
	return req, held, lent, nil
}

// authorize sets a request's credential, and names the owner a lent token stood in for.
func (c *Client) authorize(ctx context.Context, req *http.Request, owner string, account bool) (string, error) {
	if c.Tokens == nil {
		return "", nil
	}
	var token string
	var lent bool
	var err error
	if account {
		token, err = c.Tokens.AccountToken(ctx, owner)
	} else {
		token, lent, err = c.Tokens.Token(ctx, owner)
	}
	if err != nil {
		return "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if lent {
		return owner, nil
	}
	return "", nil
}

// reject tells the token source GitHub refused the credential req carried, and reports whether
// another can be had in its place. A second refusal is GitHub's answer.
func (c *Client) reject(req *http.Request, err error) bool {
	var status *ghapp.StatusError
	if c.Tokens == nil || !errors.As(err, &status) || status.Code != http.StatusUnauthorized {
		return false
	}
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	return ok && token != "" && c.Tokens.Reject(token)
}

func (c *Client) answer(state answerState) (*http.Response, bool, error) {
	switch {
	case state.resp.StatusCode == http.StatusOK:
		if !state.cacheable {
			return state.resp, false, nil
		}
		remembered, err := c.remember(state.resp, state.url)
		return remembered, false, err

	case state.resp.StatusCode == http.StatusNotModified:
		c.notModified.Add(1)
		return cachedResponse(state.url, state.resp, state.held)

	case isRateLimited(state.resp):
		wait := c.backoff(state.resp)
		state.resp.Body.Close()
		if state.attempt >= state.retries {
			return nil, false, fmt.Errorf("rate limited by %s after %d retries", ghapp.Redact(state.url), state.retries)
		}
		c.sleep(wait)
		return nil, true, nil

	default:
		body, _ := io.ReadAll(io.LimitReader(state.resp.Body, maxRefusalBody))
		state.resp.Body.Close()
		status := ghapp.Refusal(state.req, state.resp.StatusCode, body)
		if secondaryLimit(state.resp, status.Message) {
			if state.attempt >= state.retries {
				return nil, false, fmt.Errorf("rate limited by %s after %d retries", ghapp.Redact(state.url), state.retries)
			}
			wait := c.backoff(state.resp)
			// Without a Retry-After GitHub asks for at least a minute.
			if state.resp.Header.Get("Retry-After") == "" {
				wait = max(wait, time.Minute)
			}
			c.sleep(wait)
			return nil, true, nil
		}
		if code := state.resp.StatusCode; code == http.StatusNotFound || code == http.StatusForbidden {
			status.Uninstalled = state.lent
		}
		return nil, false, status
	}
}

func cachedResponse(url string, resp *http.Response, held []byte) (*http.Response, bool, error) {
	resp.Body.Close()
	if held == nil {
		// Answering empty here would report an account as holding nothing.
		return nil, false, fmt.Errorf("%s answered 304 and nothing was held to answer with",
			ghapp.Redact(url))
	}
	// Presented as 200 because it is the same answer, established rather than assumed.
	resp.StatusCode = http.StatusOK
	resp.Body = io.NopCloser(bytes.NewReader(held))
	return resp, false, nil
}

// remember buffers an answer so a later 304 has something to replay.
//
// Read here, not by the caller, so an answer too large to hold still reaches the caller whole.
func (c *Client) remember(resp *http.Response, url string) (*http.Response, error) {
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return resp, nil
	}

	original := resp.Body
	head, err := io.ReadAll(io.LimitReader(original, maxCachedBody+1))
	if err != nil {
		original.Close()
		return nil, fmt.Errorf("reading %s: %w", ghapp.Redact(url), err)
	}
	if len(head) > maxCachedBody {
		resp.Body = readCloser{io.MultiReader(bytes.NewReader(head), original), original}
		return resp, nil
	}

	original.Close()
	c.Cache.Save(url, etag, head)
	resp.Body = io.NopCloser(bytes.NewReader(head))
	return resp, nil
}

// isRateLimited tells throttling from an authorization failure by the headers: a primary limit is a
// 403 with nothing remaining, a secondary one a 429 or, as secondaryLimit reads, a 403 by message.
func isRateLimited(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	return resp.Header.Get("x-ratelimit-remaining") == "0"
}

// secondaryLimit is a 403 answering a secondary limit. Read as a refusal, a burst of concurrent
// reads would record repositories as ones nothing may read.
func secondaryLimit(resp *http.Response, message string) bool {
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	return resp.Header.Get("Retry-After") != "" || strings.Contains(strings.ToLower(message), "secondary rate limit")
}

func (c *Client) backoff(resp *http.Response) time.Duration {
	limit := c.MaxBackoff
	if limit <= 0 {
		limit = DefaultMaxBackoff
	}

	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			return min(time.Duration(secs)*time.Second, limit)
		}
	}
	if v := resp.Header.Get("x-ratelimit-reset"); v != "" {
		if unix, err := strconv.ParseInt(v, 10, 64); err == nil {
			if d := time.Until(time.Unix(unix, 0)); d > 0 {
				return min(d, limit)
			}
		}
	}
	return time.Second
}

var (
	ownerName      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)
	repositoryName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// splitRepository reads owner/name, refusing anything GitHub could not have named: callers put it
// in a URL, and some read it from a webhook payload.
func splitRepository(repository string) (owner, name string, err error) {
	owner, name, ok := strings.Cut(repository, "/")
	if !ok || !ownerName.MatchString(owner) || !repositoryName.MatchString(name) || name == "." || name == ".." {
		return "", "", fmt.Errorf("repository %q is not in owner/name form", repository)
	}
	return owner, name, nil
}
