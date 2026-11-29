package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/advanced-security/codeql-abom/internal/ghapp"
)

// worldIdentityPath is where a simulated GitHub says which world it serves, outside every path a
// GitHub answers.
const worldIdentityPath = "/_sim/identity"

// readsWorld refuses to serve a simulated world from anywhere but the simulator serving it, or with
// any credential but the App it issued: a world's database read from another simulator, or from
// GitHub itself, would mix two worlds under one set of names, and any other credential would be
// looked up from wherever this runs.
func readsWorld(ctx context.Context, cfg serveConfig) error {
	if cfg.world == "" {
		return nil
	}
	u, err := url.Parse(cfg.apiURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("serve: simulated world %s is read from a simulated GitHub named with --api-url, not %q",
			cfg.world, redactURL(cfg.apiURL))
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Scheme+"://"+u.Host+worldIdentityPath, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("serve: asking %s which simulated world it serves: %w", u.Host, err)
	}
	defer resp.Body.Close()
	var got struct {
		World string `json:"world"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err == nil && resp.StatusCode == http.StatusOK {
		err = json.Unmarshal(body, &got)
	}
	if err != nil || resp.StatusCode != http.StatusOK || got.World == "" {
		return fmt.Errorf("serve: %s serves no simulated world (it answered %s), so it cannot be read as world %s",
			u.Host, resp.Status, cfg.world)
	}
	if got.World != cfg.world {
		return fmt.Errorf("serve: %s serves simulated world %s, not %s", u.Host, got.World, cfg.world)
	}
	if !ghapp.Configured(cfg.appDir) {
		return fmt.Errorf("serve: simulated world %s is read through the App its simulator issued, and there is "+
			"none in %s; name it with --app-dir", cfg.world, cfg.appDir)
	}
	return nil
}
