package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/publish"
	"github.com/advanced-security/codeql-abom/internal/serve"
)

// homeApp is the App installed on the home repository: it opens query exports there, signs people
// in by the home org's teams, and is told when their memberships change.
type homeApp struct {
	app *ghapp.App
	// target is the home repository, and its owner the home org; zero where the installation could not be read.
	target publish.Target
	// secret verifies the App's own deliveries.
	secret []byte
	// dir holds the App's files, among them the client secret it was created with, where one is kept.
	dir string
}

// homeFor is the home App, nil where none is configured. One installed beyond a single repository,
// or holding more than it may, stops serve: ABOM would hold a write it must not. A listing that cannot
// be read is asked again at each export.
func homeFor(ctx context.Context, dir, apiURL string, log io.Writer) (*homeApp, error) {
	if !ghapp.Configured(dir) {
		return nil, nil
	}
	creds, err := ghapp.Load(dir)
	if err != nil {
		return nil, fmt.Errorf("serve: loading the home App in %s: %w", dir, err)
	}
	secret, err := ghapp.WebhookSecret(dir)
	if err != nil {
		return nil, fmt.Errorf("serve: the home App in %s is told of membership changes, so it needs its webhook secret: %w",
			dir, err)
	}
	h := &homeApp{app: &ghapp.App{Credentials: creds, API: apiURL}, secret: secret, dir: dir}
	h.target, err = h.publisher().Target(ctx)
	var misinstalled *publish.Misinstalled
	switch {
	case errors.As(err, &misinstalled):
		return nil, fmt.Errorf("serve: the home App in %s: %w", dir, err)
	case err != nil:
		fmt.Fprintf(log, "serve: the home App's installation could not be read (%v); each export asks again\n", err)
	default:
		fmt.Fprintf(log, "serve: the home repository is %s, where %s opens query exports\n", h.target, creds.Slug)
	}
	return h, nil
}

func (h *homeApp) publisher() *publish.Publisher { return &publish.Publisher{App: h.app} }

// exports is what query exports open pull requests with, nil without a home App.
func (h *homeApp) exports() serve.Publisher {
	if h == nil {
		return nil
	}
	return h.publisher()
}

// secrets are the home App's webhook secret by its App ID, as its deliveries name it.
func (h *homeApp) secrets() map[string][]byte {
	if h == nil {
		return nil
	}
	return map[string][]byte{strconv.FormatInt(h.app.Credentials.AppID, 10): h.secret}
}
