// Package ghapp is a read-only GitHub App identity: its key, its JWT, and a token per installation.
package ghapp

import (
	"context"
	"errors"
)

// TokenSource chooses the credential for a read by the account it concerns.
type TokenSource interface {
	// Token reads owner's repositories; borrowed means owner has no installation, so only public ones are readable.
	Token(ctx context.Context, owner string) (token string, borrowed bool, err error)
	// AccountToken reads owner as an account, which only its own installation sees whole.
	AccountToken(ctx context.Context, owner string) (string, error)
	// Reject is told GitHub refused token, so it is never handed out again, and reports whether
	// another can be had in its place.
	Reject(token string) bool
}

// Static lends token for every account, as your own credential reads; empty lends none.
func Static(token string) TokenSource { return static(token) }

type static string

func (s static) Token(context.Context, string) (string, bool, error)  { return string(s), false, nil }
func (s static) AccountToken(context.Context, string) (string, error) { return string(s), nil }
func (static) Reject(string) bool                                     { return false }

// ErrNotInstalled reports an owner the App cannot read; substituting another credential would hide that.
var ErrNotInstalled = errors.New("the GitHub App is not installed on this account")

// ErrNoInstallation reports an App installed nowhere, which has nothing to read with at all.
var ErrNoInstallation = errors.New("the GitHub App has no installation to read with")

// errNotSelected reports a repository the owner's installation does not cover, or that does not exist.
var errNotSelected = errors.New("the App's installation does not cover the repository")
