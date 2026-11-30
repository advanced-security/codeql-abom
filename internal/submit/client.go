package submit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// Client writes snapshots to GitHub and reads back what GitHub made of them.
//
// A submission cannot be withdrawn and there is no delete endpoint, so the allow-list is a code
// guard rather than a convention.
type Client struct {
	Token   string
	Allowed map[string]bool
	BaseURL string
	HTTP    *http.Client
}

func NewClient(token string, allowed []string) *Client {
	set := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		set[strings.ToLower(strings.TrimSpace(a))] = true
	}
	return &Client{
		Token:   token,
		Allowed: set,
		BaseURL: "https://api.github.com",
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

type Result struct {
	ID      int64  `json:"id"`
	Result  string `json:"result"`
	Message string `json:"message"`
}

// ErrNotApproved reports a target outside the configured allow-list.
type ErrNotApproved struct{ Repository string }

func (e *ErrNotApproved) Error() string {
	return fmt.Sprintf("%s is not an approved submission target", e.Repository)
}

// NotApproved marks this as a refusal rather than a failure, so the transport can answer 403
// without importing this package.
func (e *ErrNotApproved) NotApproved() {}

// Submit writes a snapshot, refusing anything that is not an approved target or that would claim
// a path GitHub analyzes for itself.
func (c *Client) Submit(ctx context.Context, m Metadata, snap Snapshot) (Result, error) {
	if !c.Allowed[strings.ToLower(m.Repository)] {
		return Result{}, &ErrNotApproved{Repository: m.Repository}
	}
	for name, mf := range snap.Manifests {
		if strings.HasPrefix(mf.File.SourceLocation, ".github/workflows/") {
			return Result{}, fmt.Errorf(
				"manifest %q claims %s, which GitHub analyzes: submitting it would replace "+
					"GitHub's own findings for that file", name, mf.File.SourceLocation)
		}
	}

	url := fmt.Sprintf("%s/repos/%s/dependency-graph/snapshots", c.BaseURL, m.Repository)
	req, err := ghapp.NewRequest(ctx, http.MethodPost, url, c.Token, snap)
	if err != nil {
		return Result{}, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return Result{}, fmt.Errorf("snapshot rejected: %w", ghapp.Refusal(req, resp.StatusCode, b))
	}
	var out Result
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Result{}, err
	}
	return out, nil
}
