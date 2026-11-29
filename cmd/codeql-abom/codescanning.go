package main

import (
	"context"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
	"github.com/advanced-security/codeql-abom/internal/store"
	"github.com/advanced-security/codeql-abom/internal/supervisor"
)

// wireCodeScanning lets the crawl take code scanning's databases and analyses wherever they are
// ABOM's own result, unless the operator turned that off, which the crawl then says.
func wireCodeScanning(
	ctx context.Context, loop *supervisor.Supervisor, s store.Backend, cfg serveConfig, tokens ghapp.TokenSource,
) {
	if !cfg.discovery.codeScanningReuse {
		loop.Expander.CodeScanningOff = "this server was started with --code-scanning-reuse=false"
		return
	}
	client := githubReader(ctx, cfg.apiURL, s, tokens, processPools, codeScanningReads)
	if policy := loop.Expander.SourcePolicy; policy != nil {
		client.SourcePolicy = policy.Check
	}
	loop.Expander.CodeScanning = client
}
