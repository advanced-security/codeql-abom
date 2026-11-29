package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/advanced-security/codeql-abom/internal/authz"
	"github.com/advanced-security/codeql-abom/internal/declare"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// repeated collects a flag given more than once, so `--org a --org b` is two accounts rather than
// the last one winning.
type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, ",") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

// runOwned declares which accounts the operator owns, which is what bounds discovery.
//
// Separate from `accounts`, which reports what GitHub says you belong to. That is evidence about
// access; this is a statement of responsibility, and conflating them is how a crawl comes to
// treat every organization you are a member of as yours to remediate.
func runOwned(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("own", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := databaseFlag(fs)
	var orgs, users, includes repeated
	fs.Var(&orgs, "org", "organization you own (repeatable)")
	fs.Var(&users, "user", "your own user account (repeatable; opt-in, never assumed)")
	fs.Var(&includes, "include", "owner/repo to restrict an account to (repeatable)")
	var properties repeated
	fs.Var(&properties, "property",
		`a property scope as JSON, {"org": "...", "match": [{"name": "...", "value": "..."}]} (repeatable; terms in one all hold)`)
	clear := fs.Bool("clear", false, "discard the declaration, which stops discovery")
	authzDir := fs.String("authz-dir", "",
		"directory holding the key declarations are signed with (default: authz beside --db)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dbPath == "" {
		fs.Usage()
		return errors.New("own: --db is required")
	}

	s, err := openMigrated(*dbPath, *authzDir)
	if err != nil {
		return err
	}
	defer s.Close()

	if *clear || len(orgs) > 0 || len(users) > 0 {
		command, err := decideCommand(ctx, s, "own", args)
		if err != nil {
			return err
		}
		ctx = authz.WithRequester(ctx, authz.Requester{Principal: command.Principal(), Route: command.Digest()})
	}
	switch {
	case *clear:
		err = s.DeclareOwnedScope(ctx, nil, store.DeclaredByCLI)
	case len(orgs) > 0 || len(users) > 0:
		err = declareOwned(ctx, s, *dbPath, stderr, orgs, users, includes, properties)
	case len(includes) > 0 || len(properties) > 0:
		return errors.New("own: --include and --property need the account they belong to, given with --org or --user")
	}
	if err != nil {
		return fmt.Errorf("own: %w", err)
	}

	declared, err := s.OwnedScope()
	if err != nil {
		return fmt.Errorf("own: %w", err)
	}
	writeDeclaredScope(stdout, declared)
	verified, err := s.Accounts()
	if err != nil {
		return fmt.Errorf("own: %w", err)
	}
	noteWhatDiscoveryCannotReach(stderr, declared, verified)
	return nil
}

// openMigrated opens the store at dbPath with its schema current.
func openMigrated(dbPath, authzDir string) (store.Backend, error) {
	s, err := store.OpenBackend(dbPath, store.Options{AuthzDir: authzDir})
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", store.DatabaseLabel(dbPath), err)
	}
	if err := s.Migrate(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrating %s: %w", store.DatabaseLabel(dbPath), err)
	}
	return s, nil
}

// declareOwned declares the accounts the flags name, as a judged declaration.
func declareOwned(ctx context.Context, s store.Backend, dbPath string, stderr io.Writer,
	orgs, users, includes, properties []string) error {
	scopes := make([]declare.PropertyScope, 0, len(properties))
	for _, body := range properties {
		p, err := declare.ParsePropertyScope(body)
		if err != nil {
			return err
		}
		scopes = append(scopes, p)
	}
	accounts, err := declare.Accounts(orgs, users, includes, scopes)
	if err != nil {
		return err
	}
	if err := judgeDeclarer(ctx, s, dbPath, accounts, stderr); err != nil {
		return err
	}
	return s.DeclareOwnedScope(ctx, accounts, store.DeclaredByCLI)
}

// noteWhatDiscoveryCannotReach names each enabled declaration the last verification leaves
// discovery unable to act on. On stderr, because scripts read the table on stdout.
func noteWhatDiscoveryCannotReach(w io.Writer, declared []store.DeclaredAccount, v store.Verification) {
	for _, a := range declared {
		if !a.Enabled {
			continue
		}
		switch state := store.DeclarationState(a, v); {
		case state == store.DeclarationContradicted:
			fmt.Fprintf(w, "own: discovery roots nothing in %s: the organizations GitHub lists for %s do not include it\n",
				a.Owner, v.Login)
		case v.ByApp() && state != store.DeclarationConfirmed:
			fmt.Fprintf(w, "own: discovery cannot list %s: %s, the App beside the database, is not installed on it\n",
				a.Owner, v.Login)
		}
	}
}

// judgeDeclarer establishes who is declaring, as the page does when it opens, and reads their role on
// each repository a member newly includes, so the store judges this declaration on whoever makes it
// rather than on whoever was verified last. GitHub out of reach is said, and the record judges it.
func judgeDeclarer(ctx context.Context, s store.Backend, dbPath string, accounts []store.DeclaredAccount,
	stderr io.Writer) error {
	verify, read, err := declarer(dbPath)
	if err != nil {
		return err
	}
	if err := verifyIdentity(ctx, s, verify); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(stderr, "own: who is declaring could not be verified, so the accounts last verified judge it: %v\n", err)
	}
	return declare.ReadClaimedRoles(ctx, s, accounts, read)
}

// restrictedScope says what a restricted account covers: its named repositories, or the ones
// carrying each property scope's terms, and why a held scope counts nothing.
func restrictedScope(a store.DeclaredAccount) string {
	var parts []string
	if len(a.Includes) > 0 {
		parts = append(parts, "only "+strings.Join(a.Includes, ", "))
	}
	for _, c := range a.Properties {
		terms := make([]string, 0, len(c.Terms))
		for _, t := range c.Terms {
			terms = append(terms, t.Name+" = "+t.Value)
		}
		part := "carrying " + strings.Join(terms, " and ")
		if c.Held {
			part += " (held: " + c.HeldReason + ")"
		}
		if len(c.Defaults) > 0 {
			part += " (the default of " + strings.Join(c.Defaults, ", ") +
				": every repository that never chose a value is covered, and every new one)"
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "nothing (no repositories or property scopes named)"
	}
	return strings.Join(parts, "; or ")
}

func writeDeclaredScope(w io.Writer, accounts []store.DeclaredAccount) {
	if len(accounts) == 0 {
		fmt.Fprintln(w, "nothing is declared, so discovery will not start")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ACCOUNT\tKIND\tSTATE\tSCOPE")
	for _, a := range accounts {
		state := "enabled"
		if !a.Enabled {
			state = "off"
		}
		scope := "every repository"
		if a.IncludesOnly {
			scope = restrictedScope(a)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.Owner, a.Kind, state, scope)
	}
	_ = tw.Flush()
}

// undecidedRemedy is how a declaration no decision holds for is decided.
const undecidedRemedy = "save it again in Settings, or run codeql-abom own, to decide it"

// ownedRepositories are the repositories the declared scope reaches, refused while no decision holds
// for the declaration: that is not knowing what is owned, which is not owning nothing.
func ownedRepositories(s store.Backend) ([]string, error) {
	verdict, err := s.ScopeVerdict()
	if err != nil {
		return nil, err
	}
	if verdict.Undecided() {
		return nil, fmt.Errorf("the declared scope is not confirmed, so what is owned is not known: %s; %s",
			verdict.Reason, undecidedRemedy)
	}
	return s.OwnedRepositories()
}
