package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/publish"
	"github.com/advanced-security/codeql-abom/internal/serve"
	"github.com/advanced-security/codeql-abom/internal/store"
)

// homeApp is the App installed on the home repository: it opens query exports there, signs people
// in by the home org's teams, and is told when their memberships change.
type homeApp struct {
	app *ghapp.App
	// target is the home repository, and its owner the home org; zero where the installation could not be read.
	target publish.Target
	// followed is the home repository as the export reading last read it, since exports open wherever
	// the installation is now; nil until it has read one.
	followed atomic.Pointer[publish.Target]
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

// settleEvery is how often what became of unsettled exports is read when no delivery says it changed.
const settleEvery = 15 * time.Minute

// settleExports reads what became of each unsettled export: at once, whenever a delivery says one may
// have changed, and every settleEvery for a delivery that was lost.
func settleExports(ctx context.Context, h *homeApp, s store.ExportStore, every time.Duration, wake <-chan struct{},
	log io.Writer) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		h.settle(ctx, s, log)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

// settle reads each unsettled export of the home repository once, and keeps what it reads. An export
// of another repository is not the home App's to read. Where the home App is installed is read each
// time, as an export reads it.
func (h *homeApp) settle(ctx context.Context, s store.ExportStore, log io.Writer) {
	target, err := h.publisher().Target(ctx)
	if err != nil {
		fmt.Fprintf(log, "serve: the home repository could not be read, so no export is followed: %v\n", err)
		return
	}
	h.followed.Store(&target)
	exports, err := s.UnsettledExports()
	if err != nil {
		fmt.Fprintf(log, "serve: reading the exports to follow: %v\n", err)
		return
	}
	for _, e := range exports {
		if e.Repository != target.String() {
			continue
		}
		st, err := h.publisher().Status(ctx, target, e.Number)
		if err != nil {
			fmt.Fprintf(log, "serve: what became of %s could not be read: %v\n", e.URL, err)
			continue
		}
		if err := s.SettleExport(e.Repository, e.Number, store.ExportStatus{State: st.State, Head: st.Head,
			MergeSHA: st.MergeSHA, MergedAt: st.MergedAt, TestConclusion: st.Tests.Conclusion, TestURL: st.Tests.URL,
			ReleaseTag: st.Release.Tag, ReleaseURL: st.Release.URL, ReleasedAt: st.Release.PublishedAt,
			CheckedAt: time.Now()}); err != nil {
			fmt.Fprintf(log, "serve: keeping what became of %s: %v\n", e.URL, err)
		}
	}
}

// changed wakes the reading for a delivery about the home repository the reading last read, or the
// one read at startup before it has, and ignores every other; while neither is known, any delivery
// wakes it, since the reading names it.
func (h *homeApp) changed(wake func()) func(repository string) {
	return func(repository string) {
		home := h.target
		if followed := h.followed.Load(); followed != nil {
			home = *followed
		}
		if home.Owner == "" || repository == home.String() {
			wake()
		}
	}
}

// follow reads what became of each export until ctx ends, and returns what wakes it; nil without a home App.
func (h *homeApp) follow(ctx context.Context, s store.ExportStore, log io.Writer) func(repository string) {
	if h == nil {
		return nil
	}
	settled := make(chan struct{}, 1)
	go settleExports(ctx, h, s, settleEvery, settled, log)
	return h.changed(nudge(settled))
}
