package declare

import (
	"context"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghauth"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// RoleReader reads a login's role on one repository.
type RoleReader func(ctx context.Context, owner, repo, login string) (string, error)

// Verification is what an established identity records, so the store never depends on gh or the App.
func Verification(id ghauth.Identity) store.Verification {
	v := store.Verification{Login: id.Login, Host: id.Host, VerifiedAt: id.VerifiedAt, Scopes: id.Scopes}
	for _, a := range id.Accounts {
		v.Accounts = append(v.Accounts, store.Account{Owner: a.Owner, Kind: a.Kind, Role: a.Role,
			SecurityManager: a.SecurityManager, SecurityManagerReason: a.SecurityManagerReason})
	}
	return v
}

// ReadDeclaredRoles records the verified login's role on each declared include, a failed read as unread.
func ReadDeclaredRoles(ctx context.Context, s store.Backend, read RoleReader) error {
	verified, err := s.Accounts()
	if err != nil || verified.Login == "" {
		return err
	}
	declared, err := s.OwnedScope()
	if err != nil {
		return err
	}
	return s.RecordRepositoryRoles(verified.Login, time.Now(), includeRoles(ctx, verified, declared, nil, read), true)
}

// ReadClaimedRoles adds the verified login's role on each include a declaration newly claims, before it is judged.
func ReadClaimedRoles(ctx context.Context, s store.Backend, accounts []store.DeclaredAccount, read RoleReader) error {
	verified, err := s.Accounts()
	if err != nil || verified.Login == "" {
		return err
	}
	declared, err := s.OwnedScope()
	if err != nil {
		return err
	}
	already := map[string]bool{}
	for _, a := range declared {
		for _, repo := range a.Includes {
			already[strings.ToLower(a.Owner+"/"+repo)] = true
		}
	}
	roles := includeRoles(ctx, verified, accounts, already, read)
	if len(roles) == 0 {
		return nil
	}
	return s.RecordRepositoryRoles(verified.Login, time.Now(), roles, false)
}

// includeRoles reads the role on each include of an account verified may only include from, but those in skip.
func includeRoles(ctx context.Context, verified store.Verification, accounts []store.DeclaredAccount,
	skip map[string]bool, read RoleReader) []store.RepositoryRole {
	includable := map[string]bool{}
	for _, a := range verified.Accounts {
		includable[strings.ToLower(a.Owner)] = a.CanInclude()
	}
	roles := []store.RepositoryRole{}
	for _, a := range accounts {
		if !a.IncludesOnly || !includable[strings.ToLower(a.Owner)] {
			continue
		}
		for _, repo := range a.Includes {
			if skip[strings.ToLower(a.Owner+"/"+repo)] {
				continue
			}
			role, err := read(ctx, a.Owner, repo, verified.Login)
			r := store.RepositoryRole{Owner: a.Owner, Repo: repo, Role: role}
			if err != nil {
				r.Role, r.Unread = "", err.Error()
			}
			roles = append(roles, r)
		}
	}
	return roles
}
