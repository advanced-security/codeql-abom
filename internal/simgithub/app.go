package simgithub

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// AppID is the simulated App's id; the slug and client id below name it as GitHub does.
const (
	AppID       = 7
	AppSlug     = "abom-sim"
	AppClientID = "Iv-abom-sim"
	// tokenLifetime is an installation token's, as GitHub's.
	tokenLifetime = time.Hour
)

// AppKey is the simulated App's private key, made once in dir and read back after.
func AppKey(dir string) (*rsa.PrivateKey, error) {
	path := filepath.Join(dir, "app-key.pem")
	if body, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(body)
		if block == nil {
			return nil, fmt.Errorf("%s holds no key", path)
		}
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	body := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// SaveApp writes the App directory ABOM reads the world as, through api, signing with key and verifying
// deliveries with webhookSecret.
func SaveApp(dir, api string, key *rsa.PrivateKey, webhookSecret string) error {
	c := ghapp.Conversion{ID: AppID, Slug: AppSlug, ClientID: AppClientID, WebhookSecret: &webhookSecret,
		PEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
	c.Owner.Login, c.Owner.Type = synthetic.DefaultProfile().Orgs[0].Name, "Organization"
	_, err := ghapp.Save(dir, c, "", api)
	return err
}

// verifyJWT reads a JWT the App signed, refusing one another key signed, one for another App, and
// one outside its life.
func verifyJWT(public *rsa.PublicKey, token string, now time.Time) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(public, crypto.SHA256, sum[:], sig); err != nil {
		return errors.New("signed by another key")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	if err := json.Unmarshal(body, &claims); err != nil {
		return err
	}
	if claims.Iss != AppClientID && claims.Iss != strconv.Itoa(AppID) {
		return fmt.Errorf("issued for %q", claims.Iss)
	}
	// GitHub allows a JWT ten minutes, and a minute of drift either way.
	if now.Unix() < claims.Iat-60 || now.Unix() > claims.Exp || claims.Exp-claims.Iat > 11*60 {
		return errors.New("outside its life")
	}
	return nil
}

// grant is one installation token: the installation it reads as, the repositories it is confined to,
// none for all of them, and when it ends.
type grant struct {
	installation int64
	repos        map[string]bool
	expires      time.Time
}

// tokens are the installation tokens the simulator minted.
type tokens struct {
	mu   sync.Mutex
	held map[string]grant
	n    int
}

func (t *tokens) mint(installation int64, repos []string, now time.Time) (string, grant) {
	raw := make([]byte, 20)
	_, _ = rand.Read(raw)
	token := "ghs_" + strings.TrimRight(base64.RawURLEncoding.EncodeToString(raw), "=")
	g := grant{installation: installation, expires: now.Add(tokenLifetime)}
	if len(repos) > 0 {
		g.repos = map[string]bool{}
		for _, r := range repos {
			g.repos[strings.ToLower(r)] = true
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held == nil {
		t.held = map[string]grant{}
	}
	t.held[token] = g
	t.n++
	// Expired tokens go as new ones come, so a crawl of every repository holds a bounded set.
	if t.n%1024 == 0 {
		for k, v := range t.held {
			if now.After(v.expires) {
				delete(t.held, k)
			}
		}
	}
	return token, g
}

func (t *tokens) lookup(token string, now time.Time) (grant, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	g, ok := t.held[token]
	if !ok || now.After(g.expires) {
		return grant{}, false
	}
	return g, true
}

func (t *tokens) revoke(token string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.held, token)
}
