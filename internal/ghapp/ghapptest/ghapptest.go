// Package ghapptest stands in for a GitHub App: its keys, GitHub's App endpoints, and the token
// sources a client reads with.
package ghapptest

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

var (
	keysOnce sync.Once
	keys     [2]*rsa.PrivateKey
)

// Keys are two App keys, made once per test binary: GitHub issues 2048-bit keys, each a second to make.
func Keys(t testing.TB) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keysOnce.Do(func() {
		for i := range keys {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			keys[i] = k
		}
	})
	return keys[0], keys[1]
}

// PEM is key as GitHub hands it over.
func PEM(key *rsa.PrivateKey) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// Installation is one installation of the fake App.
type Installation struct {
	ID    int64
	Login string
	// Selection is "selected" or, when empty, "all".
	Selection string
	Repos     []string
	// Granted is what the installation approved; nil approves whatever a token asks for.
	Granted map[string]string
}

// Mint is one token GitHub handed out: its installation, the permissions asked for, and the
// repositories it reaches, nil for every one.
type Mint struct {
	Token        string
	Installation int64
	Permissions  map[string]string
	Repositories []string
}

// App is GitHub's App endpoints for one App, checking each JWT as GitHub does. Handle adds whatever
// else a test needs GitHub to answer.
type App struct {
	URL string
	ID  int64
	Key *rsa.PrivateKey

	srv           *httptest.Server
	mux           *http.ServeMux
	mu            sync.Mutex
	installations []Installation
	mints         []Mint
}

// NewApp serves an App installed as installations, closed when t ends.
func NewApp(t testing.TB, installations ...Installation) *App {
	key, _ := Keys(t)
	a := &App{ID: 4242, Key: key, mux: http.NewServeMux(), installations: installations}
	a.mux.HandleFunc("GET /app/installations", a.asApp(a.list))
	a.mux.HandleFunc("POST /app/installations/{id}/access_tokens", a.asApp(a.mint))
	a.mux.HandleFunc("GET /installation/repositories", a.repositories)
	a.srv = httptest.NewServer(a.mux)
	a.URL = a.srv.URL
	t.Cleanup(a.srv.Close)
	return a
}

// App is a client of this App with its key, as ABOM configures one.
func (a *App) App() *ghapp.App {
	return &ghapp.App{Credentials: ghapp.Credentials{AppID: a.ID, Key: a.Key}, API: a.URL, HTTP: a.srv.Client()}
}

// Handle answers pattern with h, alongside the App's own endpoints.
func (a *App) Handle(pattern string, h http.HandlerFunc) { a.mux.HandleFunc(pattern, h) }

// Mints are the tokens GitHub handed out, in order.
func (a *App) Mints() []Mint {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.mints)
}

// Bearer is the installation token r carries, and whether GitHub minted it.
func (a *App) Bearer(r *http.Request) (Mint, bool) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	a.mu.Lock()
	defer a.mu.Unlock()
	at := slices.IndexFunc(a.mints, func(m Mint) bool { return m.Token == token })
	if at < 0 {
		return Mint{}, false
	}
	return a.mints[at], true
}

// Fail answers as GitHub refuses: a status and its message.
func Fail(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) asApp(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.jwtOK(r) {
			Fail(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
			return
		}
		next(w, r)
	}
}

// jwtOK verifies the bearer as GitHub does: RS256 under the App's key, naming the App, unexpired.
func (a *App) jwtOK(r *http.Request) bool {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(bearer, ".")
	if !ok || len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&a.Key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	if err != nil || json.Unmarshal(raw, &claims) != nil {
		return false
	}
	now := time.Now().Unix()
	return claims.Iss == strconv.FormatInt(a.ID, 10) && claims.Exp > now && claims.Exp-now <= 600 && claims.Iat <= now
}

func (a *App) list(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []map[string]any{}
	for _, inst := range a.installations {
		out = append(out, map[string]any{"id": inst.ID, "repository_selection": cmp.Or(inst.Selection, "all"),
			"account": map[string]any{"login": inst.Login, "type": "Organization"}, "permissions": inst.Granted})
	}
	reply(w, http.StatusOK, out)
}

func (a *App) mint(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	at := slices.IndexFunc(a.installations, func(i Installation) bool { return i.ID == id })
	if at < 0 {
		Fail(w, http.StatusNotFound, "Not Found")
		return
	}
	inst := a.installations[at]
	var body struct {
		Permissions  map[string]string `json:"permissions"`
		Repositories []string          `json:"repositories"`
	}
	if r.ContentLength != 0 && json.NewDecoder(r.Body).Decode(&body) != nil {
		Fail(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	for _, repo := range body.Repositories {
		if inst.Selection == "selected" && !slices.Contains(inst.Repos, repo) {
			Fail(w, http.StatusUnprocessableEntity, "There is at least one repository that does not exist or is not accessible to the parent installation.")
			return
		}
	}
	level := map[string]int{"read": 1, "write": 2, "admin": 3}
	for name, access := range body.Permissions {
		if inst.Granted != nil && level[inst.Granted[name]] < level[access] {
			Fail(w, http.StatusUnprocessableEntity, "The permissions requested are not granted to this installation.")
			return
		}
	}
	token := fmt.Sprintf("ghs_test_%d_%d", id, len(a.mints)+1)
	a.mints = append(a.mints, Mint{Token: token, Installation: id, Permissions: body.Permissions,
		Repositories: body.Repositories})
	reply(w, http.StatusCreated, map[string]any{"token": token, "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
}

func (a *App) repositories(w http.ResponseWriter, r *http.Request) {
	m, ok := a.Bearer(r)
	if !ok {
		Fail(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	repos := []map[string]any{}
	for _, inst := range a.installations {
		if inst.ID == m.Installation {
			for _, name := range inst.Repos {
				repos = append(repos, map[string]any{"name": name, "full_name": inst.Login + "/" + name,
					"private": true, "owner": map[string]any{"login": inst.Login}})
			}
		}
	}
	reply(w, http.StatusOK, map[string]any{"total_count": len(repos), "repositories": repos})
}

// Rejecting hands out "stale" until told GitHub rejected it, then "fresh".
type Rejecting struct {
	mu       sync.Mutex
	rejected []string
}

func (r *Rejecting) token() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rejected) > 0 {
		return "fresh"
	}
	return "stale"
}

func (r *Rejecting) Token(context.Context, string) (string, bool, error) {
	return r.token(), false, nil
}
func (r *Rejecting) AccountToken(context.Context, string) (string, error) { return r.token(), nil }

func (r *Rejecting) Reject(token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rejected = append(r.rejected, token)
	return true
}

// Rejected is every token it was told GitHub refused, in order.
func (r *Rejecting) Rejected() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.rejected)
}

// Installed is an App installed on the owners Own names, lending Lent for every other owner's
// repositories and refusing to read any other account; Err fails every choice.
type Installed struct {
	Own  map[string]string
	Lent string
	Err  error
}

func (s Installed) Token(_ context.Context, owner string) (string, bool, error) {
	if token, ok := s.Own[strings.ToLower(owner)]; ok {
		return token, false, s.Err
	}
	return s.Lent, true, s.Err
}

func (s Installed) AccountToken(_ context.Context, owner string) (string, error) {
	if token, ok := s.Own[strings.ToLower(owner)]; ok {
		return token, s.Err
	}
	return "", ghapp.ErrNotInstalled
}

func (Installed) Reject(string) bool { return false }
