package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/loopback"
	"github.com/advanced-security/codeql-abom/internal/publish"
	"github.com/advanced-security/codeql-abom/internal/store"
)

const projectURL = "https://github.com/advanced-security/codeql-abom"

// runApp creates, checks and rotates the read-only GitHub App, and records its installations. With
// --home it acts on the home App instead, installed on the home repository: it opens pull requests of
// query exports there, and signs people in by the home org's teams.
func runApp(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	actions := map[string]func(context.Context, []string, io.Writer, io.Writer) error{
		"create": runAppCreate, "status": runAppStatus, "installations": runAppInstallations,
		"rotate-key": runAppRotateKey,
	}
	if len(args) > 0 {
		if action, ok := actions[args[0]]; ok {
			return action(ctx, args[1:], stdout, stderr)
		}
	}
	fmt.Fprintln(stderr, "Usage: codeql-abom app <create|status|installations|rotate-key> [flags]")
	if len(args) == 0 {
		return errors.New("app: missing action")
	}
	return fmt.Errorf("app: unknown action %q", args[0])
}

// appDir resolves the App directory: named outright or by the environment, as in a pod, or beside the
// database it serves, and whether the App is the home App. The environment names the reading App, so
// the home App takes a directory only when --dir names it.
func appDir(fs *flag.FlagSet) (func() (string, error), *bool) {
	dir := fs.String("dir", os.Getenv(appDirEnv), "directory holding the App's identity and key "+
		"(default: $"+appDirEnv+", else github-app beside --db; github-app-home beside --db with --home)")
	db := databaseFlag(fs)
	home := fs.Bool("home", false, "act on the home App, which opens pull requests of query exports in the home "+
		"repository and signs people in by the home org's teams")
	return func() (string, error) {
		named := false
		fs.Visit(func(f *flag.Flag) { named = named || f.Name == "dir" })
		switch {
		case *dir != "" && (named || !*home):
			return *dir, nil
		case store.IsPostgresTarget(*db):
			return "", errors.New("a PostgreSQL database has no local App directory; name one with --dir")
		case *db != "" && *home:
			return ghapp.DefaultHomeDir(*db), nil
		case *db != "":
			return ghapp.DefaultDir(*db), nil
		}
		return "", errors.New("name the App directory with --dir, or the database it sits beside with --db")
	}, home
}

func runAppCreate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("app create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	resolve, home := appDir(fs)
	owner := fs.String("owner", "", "account to create the App under (required)")
	user := fs.Bool("user", false, "create it under your personal account rather than an organization")
	relay := fs.String("events-relay", "", "relay channel GitHub delivers to, such as https://smee.io/<channel>")
	public := fs.String("public-url", "", "address GitHub reaches this ABOM at; deliveries go to its /api/events/github")
	events := fs.String("events-url", "", "address GitHub delivers to where it cannot reach --public-url; deliveries go to its /api/events/github")
	name := fs.String("name", "", "the App's name on GitHub (default: abom-<owner>, or abom-home-<owner>)")
	webURL := fs.String("web-url", "https://github.com", "GitHub web address")
	apiURL := fs.String("api-url", defaultAPIURL(), "GitHub API base URL")
	addr := fs.String("addr", "127.0.0.1:0", "loopback address to serve the setup page on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := resolve()
	if err != nil {
		return fmt.Errorf("app create: %w", err)
	}
	webhook, homepage, err := deliveryAddress(*relay, *public, *events)
	if err != nil {
		return fmt.Errorf("app create: %w", err)
	}
	// Registered only where this ABOM has an address of its own; GitHub returns nobody to a relay.
	var signIn string
	if *home && *public != "" {
		signIn = homepage + "/auth/callback"
	}
	if *owner == "" {
		return errors.New("app create: name the account to create the App under with --owner")
	}
	if ghapp.Configured(dir) {
		return fmt.Errorf("app create: an App is already configured in %s; move it aside to create another", dir)
	}
	if host, _, err := net.SplitHostPort(*addr); err != nil || !loopback.Is(host) {
		return fmt.Errorf("app create: --addr %s is not a loopback address; the setup page is served on loopback only", *addr)
	}
	kind := "organization"
	if *user {
		kind = "user"
	}
	appName := *name
	if appName == "" && *home {
		appName = "abom-home-" + *owner
	} else if appName == "" {
		appName = "abom-" + *owner
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("app create: %w", err)
	}
	base := "http://" + ln.Addr().String()
	setup := &ghapp.Setup{
		Owner: *owner, OwnerKind: kind, Name: appName, Homepage: homepage, WebhookURL: webhook,
		WebURL: *webURL, APIURL: *apiURL, Dir: dir, Home: *home, SignInURL: signIn,
		RedirectURL: base + "/callback", Created: make(chan ghapp.Credentials, 1),
	}
	srv := &http.Server{Handler: setup.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	fmt.Fprintf(stdout, "Open %s/ in your browser to create %s for %s. It lists every permission the App requests and why.\n",
		base, appName, *owner)
	fmt.Fprintln(stdout, "Nothing is created until you click Create GitHub App on GitHub's page. Waiting up to an hour.")
	select {
	case creds := <-setup.Created:
		if *home {
			printHomeCreated(stdout, creds, dir, signIn)
		} else {
			printCreated(stdout, creds, dir)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Hour):
		return errors.New("app create: no App was created within the hour GitHub allows for the flow")
	}
}

// deliveryAddress is the relay when one is named, otherwise this ABOM's receiver at the events URL, or
// at its public one.
func deliveryAddress(relay, public, events string) (webhook, homepage string, err error) {
	homepage = projectURL
	if public != "" {
		if err := absoluteURL("--public-url", public); err != nil {
			return "", "", err
		}
		homepage = strings.TrimSuffix(public, "/")
	}
	switch {
	case relay != "" && events != "":
		return "", "", errors.New("name one place GitHub delivers events: --events-relay or --events-url")
	case relay != "":
		if err := absoluteURL("--events-relay", relay); err != nil {
			return "", "", err
		}
		return relay, homepage, nil
	case events != "":
		if err := absoluteURL("--events-url", events); err != nil {
			return "", "", err
		}
		return strings.TrimSuffix(events, "/") + receiverPath, homepage, nil
	case public != "":
		return homepage + receiverPath, homepage, nil
	}
	return "", "", errors.New("name where GitHub delivers events: --events-relay for a relay channel, " +
		"or --public-url or --events-url for an address GitHub can reach")
}

// receiverPath is where an ABOM receives GitHub's deliveries; an App delivering anywhere else delivers
// to a relay channel.
const receiverPath = "/api/events/github"

// relayChannel reports whether an App's delivery address is a relay channel rather than an ABOM.
func relayChannel(webhook string) bool {
	u, err := url.Parse(webhook)
	return err == nil && u.Host != "" && !strings.HasSuffix(u.Path, receiverPath)
}

// relayAdvice says how serve comes to read the relay channel an App delivers to, naming no address;
// nothing where the App delivers to an ABOM.
func relayAdvice(webhook string) string {
	if !relayChannel(webhook) {
		return ""
	}
	if _, followed := smeeChannel(webhook); followed {
		return "serve reads the smee.io channel it delivers to by itself; there is nothing to set."
	}
	return "serve reads only a smee.io channel by itself, and this App delivers through " + deliveredTo(webhook) +
		": name it in --events-relay or $" + eventsRelayEnv + ", or its events do not arrive."
}

// deliveredTo says where an App's deliveries go. A relay channel is named by its host alone: its
// address reads every delivery. An ABOM's receiver is named in full, since anyone may know it.
func deliveredTo(webhook string) string {
	u, err := url.Parse(webhook)
	switch {
	case webhook == "":
		return "nowhere recorded"
	case err != nil || u.Host == "":
		return "an address that is not a URL"
	case relayChannel(webhook):
		return "a relay channel on " + u.Host
	}
	return webhook
}

func absoluteURL(flagName, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s %q is not an absolute http(s) URL", flagName, redactURL(raw))
	}
	return nil
}

func printCreated(w io.Writer, c ghapp.Credentials, dir string) {
	fmt.Fprintf(w, "\nCreated %s (App %d) under %s, saved in %s:\n", c.Slug, c.AppID, c.Owner, dir)
	fmt.Fprintf(w, "  private key     %s (0600, %s)\n", ghapp.KeyFile(dir), ghapp.Fingerprint(&c.Key.PublicKey))
	fmt.Fprintf(w, "  webhook secret  %s (0600)\n", ghapp.WebhookSecretFile(dir))
	fmt.Fprintln(w, "Next:")
	fmt.Fprintf(w, "  1. Install it on %s, choosing Only select repositories, then only the repositories ABOM should read: %s/installations/new\n",
		c.Owner, strings.TrimSuffix(c.HTMLURL, "/"))
	fmt.Fprintln(w, "  2. Serve as the App: serve finds it beside --db, uses its webhook secret, and records its installations.")
	if advice := relayAdvice(c.WebhookURL); advice != "" {
		fmt.Fprintln(w, "     "+advice)
	}
}

func printHomeCreated(w io.Writer, c ghapp.Credentials, dir, signIn string) {
	fmt.Fprintf(w, "\nCreated %s (App %d) under %s, saved in %s:\n", c.Slug, c.AppID, c.Owner, dir)
	fmt.Fprintf(w, "  private key     %s (0600, %s)\n", ghapp.KeyFile(dir), ghapp.Fingerprint(&c.Key.PublicKey))
	fmt.Fprintf(w, "  webhook secret  %s (0600)\n", ghapp.WebhookSecretFile(dir))
	kept, _ := ghapp.ClientSecret(dir)
	if kept != "" {
		fmt.Fprintf(w, "  client secret   %s (0600), which --auth=github signs people in with\n", ghapp.ClientSecretFile(dir))
	}
	steps := []string{fmt.Sprintf("Install it on %s, choosing Only select repositories, then the home repository alone, "+
		"where queries are built and released: %s/installations/new", c.Owner, strings.TrimSuffix(c.HTMLURL, "/"))}
	if kept == "" {
		steps = append(steps, "For --auth=github, generate a client secret in its settings on GitHub, and give it to serve "+
			"in --github-client-secret-file or $"+githubSecretEnv+".")
	}
	if signIn == "" {
		steps = append(steps, "Add this ABOM's /auth/callback as a callback URL in its settings on GitHub: it had no address to register.")
	}
	serveStep := "Serve with it: serve finds it beside --db, or name it with --home-app-dir.\n" +
		"     Check the installation first with: codeql-abom app status --home --db <abom.db>"
	if advice := relayAdvice(c.WebhookURL); advice != "" {
		serveStep += "\n     " + advice
	}
	steps = append(steps, serveStep)
	fmt.Fprintln(w, "Next:")
	for i, step := range steps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, step)
	}
}

func runAppStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("app status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	resolve, home := appDir(fs)
	apiURL := fs.String("api-url", defaultAPIURL(), "GitHub API base URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := resolve()
	if err != nil {
		return fmt.Errorf("app status: %w", err)
	}
	creds, err := ghapp.Load(dir)
	if err != nil {
		return fmt.Errorf("app status: %w", err)
	}
	fmt.Fprintf(stdout, "App             %s (%d), owned by %s\n", creds.Slug, creds.AppID, creds.Owner)
	fmt.Fprintf(stdout, "Settings        %s\n", creds.HTMLURL)
	fmt.Fprintf(stdout, "Deliveries to   %s\n", deliveredTo(creds.WebhookURL))
	fmt.Fprintf(stdout, "Private key     %s %s\n", ghapp.KeyFile(dir), ghapp.Fingerprint(&creds.Key.PublicKey))
	if _, err := ghapp.WebhookSecret(dir); err != nil {
		fmt.Fprintf(stdout, "Webhook secret  unusable: %v\n", err)
	} else {
		fmt.Fprintf(stdout, "Webhook secret  %s\n", ghapp.WebhookSecretFile(dir))
	}
	app := &ghapp.App{Credentials: creds, API: *apiURL}
	if err := app.Verify(ctx); err != nil {
		fmt.Fprintf(stdout, "GitHub          does not accept this key: %v\n", err)
		return fmt.Errorf("app status: %w", err)
	}
	fmt.Fprintln(stdout, "GitHub          accepts this key")
	if *home {
		target, err := (&publish.Publisher{App: app}).Target(ctx)
		if err != nil {
			fmt.Fprintf(stdout, "Home repository refused: %v\n", err)
			return fmt.Errorf("app status: %w", err)
		}
		fmt.Fprintf(stdout, "Home repository %s; its teams grant sign-in, and query exports open there\n", target)
	}
	return nil
}

func runAppInstallations(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("app installations", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dirFlag := fs.String("dir", "", "directory holding the App's identity and key (default: github-app beside --db)")
	dbPath := databaseFlag(fs)
	apiURL := fs.String("api-url", defaultAPIURL(), "GitHub API base URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dbPath == "" {
		return errors.New("app installations: name the database to record them in with --db")
	}
	dir := cmp.Or(*dirFlag, readerAppDir(*dbPath))
	creds, err := ghapp.Load(dir)
	if err != nil {
		return fmt.Errorf("app installations: %w", err)
	}
	s, err := store.OpenBackend(*dbPath, store.Options{})
	if err != nil {
		return fmt.Errorf("app installations: %w", err)
	}
	defer s.Close()
	if err := s.Migrate(); err != nil {
		return fmt.Errorf("app installations: %w", err)
	}

	sync := (&ghapp.App{Credentials: creds, API: *apiURL}).ReadInstallations(ctx)
	if err := s.RecordInstallationSync(sync); err != nil {
		return fmt.Errorf("app installations: %w", err)
	}
	if sync.Unread != "" {
		fmt.Fprintf(stdout, "The App's installations could not be read, so every account stays unknown: %s\n", sync.Unread)
	}
	for _, inst := range sync.Installations {
		fmt.Fprintf(stdout, "%s (%s), installation %d: %s", inst.Owner, inst.Kind, inst.InstallationID, selection(inst))
		if lacks := ghapp.Unapproved(inst.Permissions); len(lacks) > 0 {
			fmt.Fprintf(stdout, "; an owner of %s has yet to approve %s", inst.Owner, strings.Join(lacks, ", "))
		}
		if extra := ghapp.Unrequested(inst.Permissions); len(extra) > 0 {
			fmt.Fprintf(stdout, "; it holds %s, which ABOM does not ask for: remove it in the App's settings",
				strings.Join(extra, ", "))
		}
		fmt.Fprintln(stdout)
	}
	declared, err := s.OwnedScope()
	if err != nil {
		return fmt.Errorf("app installations: %w", err)
	}
	owners := make([]string, 0, len(declared))
	for _, a := range declared {
		owners = append(owners, a.Owner)
	}
	evidence, err := s.InstallationEvidence(owners)
	if err != nil {
		return fmt.Errorf("app installations: %w", err)
	}
	fmt.Fprintln(stdout, "\nBeside each declared account (an installation is evidence, and changes no declaration):")
	for _, owner := range owners {
		e := evidence[strings.ToLower(owner)]
		if e == nil {
			continue
		}
		reason := ""
		if e.Reason != "" {
			reason = " (" + e.Reason + ")"
		}
		fmt.Fprintf(stdout, "  %s: %s%s\n", owner, e.State, reason)
	}
	if sync.Unread != "" {
		return errors.New("app installations: the App's installations could not be read")
	}
	return nil
}

func selection(inst store.AppInstallation) string {
	switch {
	case inst.Suspended:
		return "suspended"
	case inst.RepositorySelection == "all":
		return "every repository"
	case inst.RepositoriesUnread != "":
		return "selected repositories, unread: " + inst.RepositoriesUnread
	}
	return "selected: " + strings.Join(inst.Repositories, ", ")
}

func runAppRotateKey(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("app rotate-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	resolve, _ := appDir(fs)
	apiURL := fs.String("api-url", defaultAPIURL(), "GitHub API base URL")
	keyPath := fs.String("key", "", "the new private key, as downloaded from the App's settings (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := resolve()
	if err != nil {
		return fmt.Errorf("app rotate-key: %w", err)
	}
	if *keyPath == "" {
		return errors.New("app rotate-key: name the new key with --key")
	}
	pemBytes, err := os.ReadFile(*keyPath)
	if err != nil {
		return fmt.Errorf("app rotate-key: %w", err)
	}
	rotated, err := ghapp.RotateKey(ctx, dir, pemBytes, func(ctx context.Context, c ghapp.Credentials) error {
		return (&ghapp.App{Credentials: c, API: *apiURL}).Verify(ctx)
	})
	if err != nil {
		return fmt.Errorf("app rotate-key: %w", err)
	}
	creds, err := ghapp.Load(dir)
	if err != nil {
		return fmt.Errorf("app rotate-key: %w", err)
	}
	settings := "https://github.com/settings/apps/" + creds.Slug
	if creds.OwnerKind != "user" {
		settings = "https://github.com/organizations/" + creds.Owner + "/settings/apps/" + creds.Slug
	}
	fmt.Fprintf(stdout, "Installed %s in %s.\n", rotated.Installed, ghapp.KeyFile(dir))
	fmt.Fprintf(stdout, "Next: restart serve to load it, then delete %s under Private keys at %s,\n", rotated.Previous, settings)
	fmt.Fprintf(stdout, "and delete the downloaded copy: %s\n", *keyPath)
	return nil
}
