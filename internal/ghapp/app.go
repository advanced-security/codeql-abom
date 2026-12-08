package ghapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghauth"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// DefaultAPIURL is GitHub.com's REST API.
const DefaultAPIURL = "https://api.github.com"

const (
	// refreshBefore replaces a token while a request made with it still has time to finish.
	refreshBefore = 5 * time.Minute
	// relistAfter bounds how often an owner nobody installed on can cost a listing.
	relistAfter = time.Minute
	perPage     = 100
)

// App acts as the GitHub App, and as each installation through a cached, hour-long token.
type App struct {
	Credentials Credentials
	HTTP        *http.Client
	Now         func() time.Time
	// PublicReads names the account whose installation reads for owners without one; empty takes the earliest.
	PublicReads string
	// API is the REST base requests go to, from the operator's configuration and never from a file
	// read back; empty is GitHub.com.
	API string

	mu       sync.Mutex
	byOwner  map[string]int64
	listed   []installation
	listedAt time.Time
	tokens   map[tokenKey]minted
}

// tokenKey caches a token per installation and permission set: one per installation would hand
// whichever call minted first's permissions to every other.
type tokenKey struct {
	id    int64
	perms string
	// repo narrows the token to one repository; empty is every one the installation covers.
	repo string
}

type minted struct {
	token   string
	expires time.Time
}

type installation struct {
	ID      int64 `json:"id"`
	Account struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"account"`
	RepositorySelection string            `json:"repository_selection"`
	SuspendedAt         *string           `json:"suspended_at"`
	Permissions         map[string]string `json:"permissions"`
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *App) issuer() string {
	if a.Credentials.ClientID != "" {
		return a.Credentials.ClientID
	}
	return strconv.FormatInt(a.Credentials.AppID, 10)
}

// Token is owner's installation token or, lent when owner has none, the designated one's; it fails only with none to lend.
func (a *App) Token(ctx context.Context, owner string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if owner != "" {
		id, err := a.installationFor(ctx, owner)
		if err == nil {
			token, err := a.tokenFor(ctx, id, owner)
			if !errors.Is(err, ErrNotInstalled) {
				return token, false, err
			}
		} else if !errors.Is(err, ErrNotInstalled) {
			return "", false, err
		}
	}
	id, account, err := a.designated(ctx)
	if err != nil {
		return "", false, err
	}
	token, err := a.tokenFor(ctx, id, account)
	return token, true, err
}

// designated is the named account's installation, or else the earliest one not suspended.
func (a *App) designated(ctx context.Context) (int64, string, error) {
	if a.listedAt.IsZero() {
		list, err := a.listInstallations(ctx)
		if err != nil {
			return 0, "", err
		}
		a.remember(list)
	}
	if a.PublicReads != "" {
		if id, ok := a.byOwner[strings.ToLower(a.PublicReads)]; ok {
			return id, a.PublicReads, nil
		}
		return 0, "", fmt.Errorf("%w: %s, the account named to read public repositories", ErrNotInstalled, a.PublicReads)
	}
	var chosen *installation
	for i, inst := range a.listed {
		if inst.SuspendedAt == nil && (chosen == nil || inst.ID < chosen.ID) {
			chosen = &a.listed[i]
		}
	}
	if chosen == nil {
		return 0, "", ErrNoInstallation
	}
	return chosen.ID, chosen.Account.Login, nil
}

// AccountToken returns owner's installation token, or ErrNotInstalled and no credential at all.
func (a *App) AccountToken(ctx context.Context, owner string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, err := a.installationFor(ctx, owner)
	if err != nil {
		return "", err
	}
	return a.tokenFor(ctx, id, owner)
}

func (a *App) installationFor(ctx context.Context, owner string) (int64, error) {
	key := strings.ToLower(owner)
	if id, ok := a.byOwner[key]; ok {
		return id, nil
	}
	if !a.now().Before(a.listedAt.Add(relistAfter)) {
		list, err := a.listInstallations(ctx)
		if err != nil {
			return 0, err
		}
		a.remember(list)
		if id, ok := a.byOwner[key]; ok {
			return id, nil
		}
	}
	return 0, fmt.Errorf("%w: %s", ErrNotInstalled, owner)
}

func (a *App) remember(list []installation) {
	a.listed = list
	a.byOwner = make(map[string]int64, len(list))
	listed := map[int64]bool{}
	for _, inst := range list {
		a.byOwner[strings.ToLower(inst.Account.Login)] = inst.ID
		listed[inst.ID] = true
	}
	for key := range a.tokens {
		if !listed[key.id] {
			delete(a.tokens, key)
		}
	}
	a.listedAt = a.now()
}

// tokenFor is installation id's crawl token: every read it granted, and nothing else.
func (a *App) tokenFor(ctx context.Context, id int64, owner string) (string, error) {
	t, err := a.mint(ctx, id, owner, a.crawlSet(id), "", false)
	return t.token, err
}

// mint reuses id's cached token carrying exactly perms until near expiry, unless fresh.
func (a *App) mint(ctx context.Context, id int64, owner string, perms PermissionSet, repo string, fresh bool) (minted, error) {
	key := tokenKey{id: id, perms: perms.key(), repo: repo}
	if t, ok := a.tokens[key]; ok && !fresh && a.now().Before(t.expires.Add(-refreshBefore)) {
		return t, nil
	}
	jwt, err := signJWT(a.Credentials.Key, a.issuer(), a.now())
	if err != nil {
		return minted{}, err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	body := map[string]any{"permissions": perms}
	if repo != "" {
		body["repositories"] = []string{repo}
	}
	err = a.Do(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", id), jwt, body, &out)
	if refused := new(StatusError); errors.As(err, &refused) {
		switch refused.Code {
		case http.StatusNotFound:
			a.forget(id, owner)
			return minted{}, fmt.Errorf("%w: %s (installation %d is gone)", ErrNotInstalled, owner, id)
		case http.StatusUnprocessableEntity:
			// The one repository named is outside the installation only where GitHub says so: a listing
			// older than a withdrawn approval would otherwise read every refusal as the repository's.
			if repo != "" && namesTheRepository(refused) {
				return minted{}, fmt.Errorf("%w: %s/%s", errNotSelected, owner, repo)
			}
			// The listing reported an approval GitHub no longer holds, so the next request reads it again.
			// GitHub does not say which permission it refused, so none is named.
			a.forget(id, owner)
			return minted{}, &NotGrantedError{Owner: owner}
		}
	}
	if err != nil {
		return minted{}, fmt.Errorf("minting a token for %s: %w", owner, err)
	}
	if out.Token == "" || out.ExpiresAt.IsZero() {
		return minted{}, fmt.Errorf("minting a token for %s: GitHub answered without a token or its expiry", owner)
	}
	if a.tokens == nil {
		a.tokens = map[tokenKey]minted{}
	}
	t := minted{token: out.Token, expires: out.ExpiresAt}
	a.tokens[key] = t
	return t, nil
}

// namesTheRepository reports whether GitHub refused a token because a repository it names is outside
// the installation ("There is at least one repository that does not exist or is not accessible to the
// parent installation."), rather than for a permission the installation has not approved.
func namesTheRepository(refused *StatusError) bool {
	message := strings.ToLower(refused.Message)
	return strings.Contains(message, "repositor") && !strings.Contains(message, "permission")
}

// Reject drops token from the cache, since GitHub answered 401 to it: it was revoked before it
// expired, and the next call mints another.
func (a *App) Reject(token string) bool {
	a.evict(token)
	return true
}

// evict drops token from the cache, so it is never handed out again.
func (a *App) evict(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	maps.DeleteFunc(a.tokens, func(_ tokenKey, t minted) bool { return t.token == token })
}

// forget drops what is cached about id, and marks the listing stale so the next lookup reads a fresh one.
func (a *App) forget(id int64, owner string) {
	delete(a.byOwner, strings.ToLower(owner))
	for key := range a.tokens {
		if key.id == id {
			delete(a.tokens, key)
		}
	}
	a.listedAt = time.Time{}
}

func (a *App) listInstallations(ctx context.Context) ([]installation, error) {
	jwt, err := signJWT(a.Credentials.Key, a.issuer(), a.now())
	if err != nil {
		return nil, err
	}
	var all []installation
	err = a.paged(ctx, fmt.Sprintf("/app/installations?per_page=%d", perPage), jwt, func(answer []byte) error {
		var batch []installation
		err := json.Unmarshal(answer, &batch)
		all = append(all, batch...)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("listing the App's installations: %w", err)
	}
	return all, nil
}

// paged reads path and each page GitHub links after it, as bearer, handing page every answer.
func (a *App) paged(ctx context.Context, path, bearer string, page func([]byte) error) error {
	for path != "" {
		answer, header, err := a.exchange(ctx, http.MethodGet, path, bearer, nil)
		if err == nil {
			err = page(answer)
		}
		if err != nil {
			return err
		}
		if path, err = a.next(header); err != nil {
			return err
		}
	}
	return nil
}

// Verify asks GitHub whether these credentials authenticate as this App.
func (a *App) Verify(ctx context.Context) error {
	jwt, err := signJWT(a.Credentials.Key, a.issuer(), a.now())
	if err != nil {
		return err
	}
	var got struct {
		ID int64 `json:"id"`
	}
	if err := a.call(ctx, http.MethodGet, "/app", jwt, &got); err != nil {
		return fmt.Errorf("asking GitHub which App this key signs for: %w", err)
	}
	if got.ID != a.Credentials.AppID {
		return fmt.Errorf("the key signs for App %d, not App %d", got.ID, a.Credentials.AppID)
	}
	return nil
}

// DeliveryURL is where GitHub delivers the App's events, as its webhook configuration says now: the
// address it was created with may since have been changed in its settings.
func (a *App) DeliveryURL(ctx context.Context) (string, error) {
	jwt, err := signJWT(a.Credentials.Key, a.issuer(), a.now())
	if err != nil {
		return "", err
	}
	var hook struct {
		URL string `json:"url"`
	}
	if err := a.call(ctx, http.MethodGet, "/app/hook/config", jwt, &hook); err != nil {
		return "", fmt.Errorf("reading where GitHub delivers the App's events: %w", err)
	}
	return hook.URL, nil
}

// ReadInstallations lists the installations and their repositories; a failure is unread, never empty.
func (a *App) ReadInstallations(ctx context.Context) store.InstallationSync {
	a.mu.Lock()
	defer a.mu.Unlock()
	sync := store.InstallationSync{AppID: a.Credentials.AppID, At: a.now()}
	list, err := a.listInstallations(ctx)
	if err != nil {
		sync.Unread = err.Error()
		return sync
	}
	a.remember(list)
	for _, inst := range list {
		got := store.AppInstallation{
			Owner: inst.Account.Login, Kind: strings.ToLower(inst.Account.Type),
			InstallationID: inst.ID, RepositorySelection: inst.RepositorySelection,
			Suspended: inst.SuspendedAt != nil, Permissions: inst.Permissions,
		}
		if got.RepositorySelection == "selected" && !got.Suspended {
			token, err := a.tokenFor(ctx, inst.ID, got.Owner)
			var listed []listedRepository
			if err == nil {
				listed, err = a.repositoriesOf(ctx, token)
			}
			if err != nil {
				got.RepositoriesUnread = fmt.Sprintf("listing the repositories installed on %s: %v", got.Owner, err)
			} else {
				got.Repositories = []string{}
			}
			for _, r := range listed {
				got.Repositories = append(got.Repositories, r.Name)
			}
		}
		sync.Installations = append(sync.Installations, got)
	}
	return sync
}

// listedRepository is one repository an installation includes, and whose it is.
type listedRepository struct {
	ghauth.Repository
	Owner struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// repositoriesOf lists every repository the installation token reads includes.
func (a *App) repositoriesOf(ctx context.Context, token string) ([]listedRepository, error) {
	out := []listedRepository{}
	err := a.paged(ctx, fmt.Sprintf("/installation/repositories?per_page=%d", perPage), token, func(answer []byte) error {
		var page struct {
			Repositories []listedRepository `json:"repositories"`
		}
		err := json.Unmarshal(answer, &page)
		out = append(out, page.Repositories...)
		return err
	})
	return out, err
}

// call makes one request whose errors carry neither the bearer, anything in hide, nor the URL's query.
func (a *App) call(ctx context.Context, method, path, bearer string, into any, hide ...string) error {
	return a.Do(ctx, method, path, bearer, nil, into, hide...)
}

// Do makes one request of the App's API as bearer, sending body and decoding GitHub's answer into into
// where each is not nil; its errors carry neither the bearer nor anything in hide.
func (a *App) Do(ctx context.Context, method, path, bearer string, body, into any, hide ...string) error {
	answer, _, err := a.exchange(ctx, method, path, bearer, body, hide...)
	if err != nil || into == nil {
		return err
	}
	if err := json.Unmarshal(answer, into); err != nil {
		return fmt.Errorf("decoding GitHub's answer: %w", err)
	}
	return nil
}

// base is the configured REST API, GitHub.com's when none is.
func (a *App) base() string {
	if base := strings.TrimSuffix(a.API, "/"); base != "" {
		return base
	}
	return DefaultAPIURL
}

// exchange makes one request and returns GitHub's answer and headers, a refusal as a StatusError.
func (a *App) exchange(ctx context.Context, method, path, bearer string, body any, hide ...string) ([]byte, http.Header, error) {
	req, err := NewRequest(ctx, method, a.base()+path, bearer, body)
	if err != nil {
		return nil, nil, err
	}
	answer, header, err := Do(a.HTTP, req, hide...)
	if err != nil {
		return nil, nil, err
	}
	return answer, header, nil
}
