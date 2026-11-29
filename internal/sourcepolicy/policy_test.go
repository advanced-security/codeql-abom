package sourcepolicy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/advanced-security/codeql-abom/internal/catalog"
	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

type reader struct {
	meta        catalog.SourceAccess
	metaErr     error
	setup       catalog.DefaultSetup
	setupErr    error
	scanningErr error
	reads       int
	probes      int
}

func (r *reader) SourceAccess(context.Context, string) (catalog.SourceAccess, error) {
	r.reads++
	return r.meta, r.metaErr
}
func (r *reader) DefaultSetup(context.Context, string) (catalog.DefaultSetup, error) {
	return r.setup, r.setupErr
}
func (r *reader) CheckScanningAccess(context.Context, string) error {
	r.probes++
	return r.scanningErr
}

// Eligibility GitHub cannot confirm is refused rather than assumed: a private repository is cloned
// only on evidence that scanning is licensed there. A read that failed for a reason a retry could
// change is neither: it is retried, so one transient failure never becomes a refusal.
func TestRemoteSourcingRefusesEligibilityItCannotConfirm(t *testing.T) {
	for _, tt := range []struct {
		name, visibility, codeSecurity, advanced, setup, recorded string
		owned, denied, retry                                      bool
		metaErr, setupErr, scanningErr                            error
	}{
		{name: "public unowned", visibility: "public"},
		{name: "private unowned", visibility: "private", denied: true},
		{name: "internal unowned", visibility: "internal", denied: true},
		{name: "enabled before first alert", visibility: "private", owned: true, codeSecurity: "enabled"},
		{name: "legacy GHAS", visibility: "private", owned: true, advanced: "enabled"},
		{name: "configured other language", visibility: "private", owned: true, setup: "configured"},
		{name: "recorded configuration", visibility: "private", owned: true, recorded: "default setup is configured"},
		{name: "existing alerts or empty successful list", visibility: "private", owned: true},
		{name: "default setup off advanced works", visibility: "private", owned: true, setup: "not-configured"},
		{name: "explicit disabled", visibility: "private", owned: true, codeSecurity: "disabled", denied: true},
		{name: "disable supersedes recorded setup", visibility: "private", owned: true, codeSecurity: "disabled",
			recorded: "default setup is configured", denied: true},
		{name: "scanning disabled response", visibility: "private", owned: true, denied: true,
			scanningErr: &ghapp.StatusError{Code: 403, Message: "Code scanning is not enabled for this repository"}},
		{name: "setup reports license disabled", visibility: "private", owned: true, denied: true,
			setupErr: &ghapp.StatusError{Code: 403, Message: "Advanced Security must be enabled for this repository"}},
		{name: "permission unknown", visibility: "private", owned: true, denied: true,
			scanningErr: &ghapp.StatusError{Code: 403, Message: "Resource not accessible by integration"}},
		{name: "ambiguous missing", visibility: "private", owned: true, denied: true,
			scanningErr: &ghapp.StatusError{Code: 404}},
		{name: "scanning unreachable", visibility: "private", owned: true, retry: true,
			scanningErr: &ghapp.StatusError{Code: 502, Message: "Bad Gateway"}},
		{name: "visibility unreported", owned: true, denied: true},
		{name: "metadata refused owned", owned: true, denied: true,
			metaErr: &ghapp.StatusError{Code: 403, Message: "Resource not accessible by integration"}},
		{name: "metadata unreachable owned", owned: true, retry: true, metaErr: errors.New("dial tcp: i/o timeout")},
		{name: "metadata unknown unowned", denied: true, metaErr: errors.New("rate limited")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &reader{meta: catalog.SourceAccess{Repository: "acme/repo", Visibility: tt.visibility,
				CodeSecurity: tt.codeSecurity, AdvancedSecurity: tt.advanced},
				metaErr: tt.metaErr, setup: catalog.DefaultSetup{State: tt.setup, Languages: []string{"go"}},
				setupErr: tt.setupErr, scanningErr: tt.scanningErr}
			p := &Policy{Read: r, Owned: func(string) (bool, error) { return tt.owned, nil },
				Evidence: func(string) (string, error) { return tt.recorded, nil }}
			for range 3 {
				err := p.Check(context.Background(), "acme/repo")
				if IsDenied(err) != tt.denied || (err != nil) != (tt.denied || tt.retry) {
					t.Fatalf("Check = %v, want denied=%v retry=%v", err, tt.denied, tt.retry)
				}
				if tt.denied && tt.owned && tt.codeSecurity == "" && tt.scanningErr != nil && !scanningDisabled(tt.scanningErr) &&
					!strings.Contains(err.Error(), "eligibility not confirmed") {
					t.Errorf("refusal %q does not say eligibility was not confirmed", err)
				}
			}
			if r.reads != 1 || r.probes > 1 {
				t.Errorf("reads=%d probes=%d", r.reads, r.probes)
			}
			if (!tt.owned || tt.visibility == "public") && r.probes != 0 {
				t.Error("asked scanning about a public or unowned repository")
			}
		})
	}
}

func TestAnOwnershipChangeAndAConfigurationRefreshChangeTheNextRemoteDecision(t *testing.T) {
	r := &reader{meta: catalog.SourceAccess{Repository: "acme/repo", Visibility: "private", CodeSecurity: "enabled"}}
	owned := true
	p := &Policy{Read: r, Owned: func(string) (bool, error) { return owned, nil }}
	if err := p.Check(context.Background(), "acme/repo"); err != nil {
		t.Fatal(err)
	}
	owned = false
	if err := p.Check(context.Background(), "acme/repo"); !IsDenied(err) {
		t.Fatalf("removed ownership: %v", err)
	}
	owned = true
	r.meta.CodeSecurity = "disabled"
	p.Invalidate("ACME/REPO")
	if err := p.Check(context.Background(), "acme/repo"); !IsDenied(err) {
		t.Fatalf("disabled: %v", err)
	}
	r.meta.CodeSecurity = "enabled"
	p.Invalidate("acme/repo")
	if err := p.Check(context.Background(), "acme/repo"); err != nil {
		t.Fatal(err)
	}
}

func TestATransferredPrivateRepositoryUsesItsCurrentOwnership(t *testing.T) {
	r := &reader{meta: catalog.SourceAccess{Repository: "stranger/repo", Visibility: "private", CodeSecurity: "enabled"}}
	p := &Policy{Read: r, Owned: func(name string) (bool, error) { return name == "acme/repo", nil }}
	if err := p.Check(context.Background(), "acme/repo"); !IsDenied(err) {
		t.Fatalf("transfer: %v", err)
	}
}

func TestConcurrentReferencesShareOneEligibilityRead(t *testing.T) {
	r := &reader{meta: catalog.SourceAccess{Repository: "acme/repo", Visibility: "private"}}
	p := &Policy{Read: r, Owned: func(string) (bool, error) { return true, nil }}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := p.Check(context.Background(), "acme/repo"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if r.reads != 1 || r.probes != 1 {
		t.Fatalf("reads=%d probes=%d, want one each", r.reads, r.probes)
	}
}

func TestCancelingASourceCheckDoesNotPermitOrCacheIt(t *testing.T) {
	r := &reader{metaErr: context.Canceled}
	p := &Policy{Read: r, Owned: func(string) (bool, error) { return true, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Check(ctx, "acme/repo"); !errors.Is(err, context.Canceled) {
		t.Fatal(fmt.Errorf("canceled check = %v", err))
	}
}

// Admission reads a declared repository's visibility and Code Security once a day rather than for
// every analysis, which spent an installation's budget on the same answer again; a read that failed is
// asked again within minutes, or one transient error would refuse it for a day.
func TestAnEligibilityReadIsUsedForItsWindowAndAFailedOneIsNot(t *testing.T) {
	r := &reader{meta: catalog.SourceAccess{Repository: "acme/repo", Visibility: "public"}}
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	p := &Policy{Read: r, Owned: func(string) (bool, error) { return true, nil }, Now: func() time.Time { return now }}
	for _, after := range []time.Duration{0, time.Hour, 23 * time.Hour} {
		now = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC).Add(after)
		if err := p.Check(context.Background(), "acme/repo"); err != nil {
			t.Fatal(err)
		}
	}
	if r.reads != 1 {
		t.Errorf("checked three times within a day, GitHub was read %d times, want once", r.reads)
	}
	now = now.Add(2 * time.Hour)
	_ = p.Check(context.Background(), "acme/repo")
	if r.reads != 2 {
		t.Errorf("checked a day and an hour after the read, GitHub was read %d times, want twice", r.reads)
	}

	r.metaErr = errors.New("connection reset")
	p.Invalidate("acme/repo")
	_ = p.Check(context.Background(), "acme/repo")
	r.metaErr = nil
	now = now.Add(10 * time.Minute)
	if err := p.Check(context.Background(), "acme/repo"); err != nil || r.reads != 4 {
		t.Errorf("ten minutes after a read failed, the check answered %v having read %d times; want it read again and admitted",
			err, r.reads)
	}
}

// A public repository nobody declared sends no delivery when it goes private, so its admission is read
// again within minutes rather than kept for a day.
func TestAPublicRepositoryNobodyDeclaredIsReadAgainWithinMinutes(t *testing.T) {
	r := &reader{meta: catalog.SourceAccess{Repository: "stranger/action", Visibility: "public"}}
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	p := &Policy{Read: r, Owned: func(string) (bool, error) { return false, nil }, Now: func() time.Time { return now }}
	if err := p.Check(context.Background(), "stranger/action"); err != nil {
		t.Fatal(err)
	}
	r.meta.Visibility = "private"
	now = now.Add(10 * time.Minute)

	if err := p.Check(context.Background(), "stranger/action"); !IsDenied(err) || r.reads != 2 {
		t.Errorf("ten minutes after it went private the check answered %v having read GitHub %d times; want it read again and refused",
			err, r.reads)
	}
}

// Forgetting a repository the policy never read holds nothing for it: every name a delivery carries
// is forgotten, old names of renamed and transferred repositories among them.
func TestForgettingAnUnreadRepositoryHoldsNothing(t *testing.T) {
	p := &Policy{Read: &reader{}, Owned: func(string) (bool, error) { return false, nil }}
	p.Invalidate("acme/never-read")
	held := 0
	p.entries.Range(func(any, any) bool { held++; return true })
	if held != 0 {
		t.Errorf("forgetting a repository never read holds %d entries; want none", held)
	}
}
