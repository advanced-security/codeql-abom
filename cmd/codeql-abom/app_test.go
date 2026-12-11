package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// An App created with nowhere to deliver would receive nothing, which is the reason to create it.
func TestAppCreateRefusesWithoutADeliveryAddress(t *testing.T) {
	var stdout, stderr strings.Builder
	err := run(context.Background(), []string{"app", "create", "--owner", "has-ghas",
		"--dir", filepath.Join(t.TempDir(), "github-app")}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--events-relay") {
		t.Errorf("create without a delivery address = %v, want a refusal naming --events-relay", err)
	}
	err = run(context.Background(), []string{"app", "create", "--events-relay", "https://smee.io/abc",
		"--dir", filepath.Join(t.TempDir(), "github-app")}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--owner") {
		t.Errorf("create without an owner = %v, want a refusal naming --owner", err)
	}
}

// Letting other accounts install the App is a decision made in GitHub's settings for it, never a flag here.
func TestAppCreateOffersNoWayToLetOtherAccountsInstall(t *testing.T) {
	var stdout, stderr strings.Builder
	err := run(context.Background(), []string{"app", "create", "--public", "--events-relay", "https://smee.io/abc",
		"--dir", filepath.Join(t.TempDir(), "github-app")}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "not defined: -public") {
		t.Errorf("create --public = %v, want it refused as an option that does not exist", err)
	}
}

// Status names the App, the key's fingerprint and its files, and none of the secrets in them: nor a
// relay channel's address, which reads every delivery, only the host it is on.
func TestAppStatusNamesTheKeyByFingerprintAndPrintsNoSecret(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 4242})
	}))
	t.Cleanup(github.Close)
	secret := "whsec-status-0123456789"
	c := ghapp.Conversion{ID: 4242, Slug: "abom-has-ghas", ClientID: "Iv23liSTATUS", PEM: pemText,
		WebhookSecret: &secret, HTMLURL: "https://github.com/apps/abom-has-ghas"}
	c.Owner.Login, c.Owner.Type = "has-ghas", "Organization"
	dir := filepath.Join(t.TempDir(), "github-app")
	if _, err := ghapp.Save(dir, c, "https://smee.io/qZMqBW9relayChannel", github.URL); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	if err := run(context.Background(), []string{"app", "status", "--dir", dir, "--api-url", github.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("app status: %v\n%s", err, stderr.String())
	}
	out := stdout.String() + stderr.String()
	for _, want := range []string{"abom-has-ghas", "4242", ghapp.Fingerprint(&key.PublicKey), ghapp.KeyFile(dir)} {
		if !strings.Contains(out, want) {
			t.Errorf("status does not name %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(pemText, "\n") {
		if len(line) >= 40 && strings.Contains(out, line) {
			t.Fatalf("status prints the private key:\n%s", out)
		}
	}
	if strings.Contains(out, secret) {
		t.Errorf("status prints the webhook secret:\n%s", out)
	}
	if strings.Contains(out, "relayChannel") || !strings.Contains(out, "a relay channel on smee.io") {
		t.Errorf("status prints the relay channel, or not where it is:\n%s", out)
	}
}

// The home App is told of membership changes, so it needs a delivery address, and it lives beside
// the reader rather than in its place.
func TestAppCreateHomeNeedsADeliveryAddressAndSitsBesideTheReader(t *testing.T) {
	db := filepath.Join(t.TempDir(), "abom.db")
	homeDir := filepath.Join(filepath.Dir(db), "github-app-home")
	readerDir := filepath.Join(filepath.Dir(db), "github-app")
	for _, dir := range []string{homeDir, readerDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The environment names the reading App, as in a pod; the home App never takes its place.
	t.Setenv(appDirEnv, readerDir)
	var stdout, stderr strings.Builder
	err := run(context.Background(), []string{"app", "create", "--home", "--owner", "acme", "--db", db}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "where GitHub delivers events") {
		t.Errorf("create --home with no delivery address = %v; want it to ask for one", err)
	}
	err = run(context.Background(), []string{"app", "create", "--home", "--owner", "acme", "--db", db,
		"--public-url", "https://abom.example"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "already configured in "+homeDir) {
		t.Errorf("create --home = %v; want it to reach the home App's own directory", err)
	}
}

// An interface reached privately is no address GitHub can deliver to: the App delivers to the entry
// GitHub reaches, and the interface stays its homepage, where people return after signing in.
func TestAppCreateDeliversWhereGitHubReachesAndKeepsTheInterfaceAsHome(t *testing.T) {
	webhook, homepage, err := deliveryAddress("", "https://abom.internal.example/", "https://events.example/")
	if err != nil || webhook != "https://events.example/api/events/github" || homepage != "https://abom.internal.example" {
		t.Errorf("deliveryAddress = %q, %q, %v; want deliveries at the events URL and the interface as home", webhook, homepage, err)
	}
	var stdout, stderr strings.Builder
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--events-relay", "https://smee.io/abc", "--events-url", "https://events.example"}, "--events-relay or --events-url"},
		{[]string{"--events-url", "events.example"}, "--events-url \"events.example\" is not an absolute"},
	} {
		args := append([]string{"app", "create", "--owner", "acme", "--dir", filepath.Join(t.TempDir(), "github-app")}, c.args...)
		if err := run(context.Background(), args, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("app create %v = %v; want a refusal saying %q", c.args, err, c.want)
		}
	}
}

// hookServer answers GitHub's webhook configuration with url, or fails where url is empty.
func hookServer(t *testing.T, url string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if url == "" || r.URL.Path != "/app/hook/config" {
			http.Error(w, `{"message":"Server Error"}`, http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"url": url})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// serve reads every relay channel its Apps deliver to, as GitHub says now or, where GitHub cannot be
// read, as each was created to, and any --events-relay names, each once. An App whose events go
// somewhere else is named, so a delivery that cannot arrive is said rather than lost in silence; a
// channel is named by its host alone, since its address reads every delivery.
func TestServeReadsEveryChannelItsAppsDeliverTo(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := func(id int64, slug, created, hook string) *ghapp.App {
		return &ghapp.App{Credentials: ghapp.Credentials{AppID: id, Slug: slug, Key: key, WebhookURL: created},
			API: hookServer(t, hook)}
	}
	apps := []*ghapp.App{
		app(1, "abom-reader", "https://smee.io/oldReaderChannel", "https://smee.io/readerChannel"),
		app(2, "abom-home", "https://smee.io/homeChannel", ""),
		app(3, "abom-public", "https://abom.example/api/events/github", ""),
		app(4, "abom-unsaid", "", ""),
		// What an App's settings say is not trusted to choose where serve connects.
		app(5, "abom-inside", "", "http://169.254.169.254/latest/metaChannel"),
		app(6, "abom-crooked", "", "https://smee.io/a/../crookedChannel?to=elsewhere"),
	}
	var log strings.Builder

	got, err := relayChannels(context.Background(), "https://smee.io/namedChannel, https://smee.io/readerChannel", apps, &log)

	want := []string{"https://smee.io/readerChannel", "https://smee.io/homeChannel", "https://smee.io/namedChannel"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("channels = %v, %v; want %v", got, err, want)
	}
	said := log.String()
	for _, want := range []string{
		"abom-reader delivers through a relay channel on smee.io",
		"abom-home delivers through a relay channel on smee.io, as it was created to",
		"abom-public delivers to https://abom.example/api/events/github",
		"abom-unsaid delivers nowhere recorded",
		"abom-inside delivers through a relay channel on 169.254.169.254, which this server does not read by itself",
		"abom-crooked delivers through a relay channel on smee.io, which this server does not read by itself",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("the log does not say %q:\n%s", want, said)
		}
	}
	if strings.Contains(said, "Channel") {
		t.Errorf("the log names a channel's address:\n%s", said)
	}
}

// A channel named in --events-relay that is no address is refused when serve starts, rather than
// retried for ever while serve says it is relaying.
func TestARelayChannelThatIsNoAddressIsRefused(t *testing.T) {
	for _, named := range []string{"smee.io/channel", "https://smee.io/a, not a url"} {
		if _, err := relayChannels(context.Background(), named, nil, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "--events-relay") {
			t.Errorf("relayChannels(%q) = %v; want it refused, naming --events-relay", named, err)
		}
	}
}

// What app create says to do next must not leave an App's events unread. serve reads a smee.io
// channel an App delivers to by itself; any other it reads only where --events-relay names it, so
// that is said, for either App, and the channel's address is never printed.
func TestAppCreateSaysHowItsRelayIsRead(t *testing.T) {
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := ghapp.Credentials{AppID: 7, Slug: "abom-x", Owner: "acme", HTMLURL: "https://github.com/apps/abom-x", Key: key}
	for _, relay := range []struct{ address, want string }{
		{"https://smee.io/selfReadChannel", "reads the smee.io channel it delivers to by itself"},
		{"https://relay.example/otherChannel", "name it in --events-relay or $" + eventsRelayEnv},
	} {
		c.WebhookURL = relay.address
		var reader, home strings.Builder
		printCreated(&reader, c, dir)
		printHomeCreated(&home, c, dir, "")
		for name, said := range map[string]string{"reader": reader.String(), "home": home.String()} {
			if !strings.Contains(said, relay.want) || strings.Contains(said, "Channel") {
				t.Errorf("the %s App created delivering to %s says:\n%s\nwant %q, and no channel address", name, relay.address, said, relay.want)
			}
		}
	}
}

// app create names the App and the account it creates it for as it starts, and its install step names
// that account and which repositories to choose: GitHub's install page starts at all of them.
func TestAppCreateNamesTheAccountAndWhichRepositoriesToInstallOn(t *testing.T) {
	namesTheAccount := func(s string) bool { return strings.Contains(strings.ReplaceAll(s, "abom-has-ghas", ""), "has-ghas") }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr strings.Builder
	_ = run(ctx, []string{"app", "create", "--owner", "has-ghas", "--events-relay", "https://smee.io/abc",
		"--dir", filepath.Join(t.TempDir(), "github-app")}, &stdout, &stderr)
	if first, _, _ := strings.Cut(stdout.String(), "\n"); !strings.Contains(first, "abom-has-ghas") || !namesTheAccount(first) {
		t.Errorf("app create starts with %q, which does not name both the App and its account", first)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	creds := ghapp.Credentials{AppID: 7, Slug: "abom-has-ghas", Owner: "has-ghas", OwnerKind: "organization",
		HTMLURL: "https://github.com/apps/abom-has-ghas", Key: key}
	for home, choose := range map[bool]string{false: "only the repositories ABOM should read", true: "the home repository alone"} {
		var out strings.Builder
		if home {
			printHomeCreated(&out, creds, t.TempDir(), "https://abom.example/auth/callback")
		} else {
			printCreated(&out, creds, t.TempDir())
		}
		var install string
		for _, line := range strings.Split(out.String(), "\n") {
			if strings.Contains(line, "/installations/new") {
				install = line
			}
		}
		if !namesTheAccount(install) || !strings.Contains(install, "Only select repositories") || !strings.Contains(install, choose) {
			t.Errorf("home=%t: the install step %q does not name has-ghas, Only select repositories and %q", home, install, choose)
		}
	}
}
