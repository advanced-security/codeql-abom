package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// requestLimit is how long one request may take, so a stalled simulator, ABOM or Prometheus fails the
// command rather than holding the run that called it.
const requestLimit = 5 * time.Minute

// worldFlags are what every command naming a world takes: everything a world follows from.
type worldFlags struct {
	seed    uint64
	repos   int
	profile string
	pool    string
}

func addWorldFlags(fs *flag.FlagSet) *worldFlags {
	w := &worldFlags{}
	fs.Uint64Var(&w.seed, "seed", 1, "the world's seed")
	fs.IntVar(&w.repos, "repos", 200, "repositories under study, across the profile's organizations")
	fs.StringVar(&w.profile, "profile", "", "JSON profile the world is drawn from (default: the built-in, unmeasured one)")
	fs.StringVar(&w.pool, "pool", "testdata/corpus",
		"comma-separated directories of templates, each laid out owner/repo/path")
	return w
}

func (f *worldFlags) world() (*synthetic.World, error) {
	p := synthetic.DefaultProfile()
	if f.profile != "" {
		var err error
		if p, err = synthetic.ReadProfile(f.profile); err != nil {
			return nil, err
		}
	}
	var roots []string
	for _, r := range strings.Split(f.pool, ",") {
		if r = strings.TrimSpace(r); r != "" {
			roots = append(roots, r)
		}
	}
	pool, err := synthetic.LoadPool(roots...)
	if err != nil {
		return nil, err
	}
	return synthetic.New(f.seed, f.repos, p, pool)
}

// simFlags name the simulator's controls, and the authority its certificate chains to where they are
// served over TLS.
type simFlags struct {
	url, ca string
}

func addSimFlags(fs *flag.FlagSet) *simFlags {
	s := &simFlags{}
	fs.StringVar(&s.url, "sim", "", "the simulator's controls, such as https://127.0.0.1:9443 (required)")
	fs.StringVar(&s.ca, "ca", "", "the CA certificate abom-sim tls wrote, which the controls' certificate chains to")
	return s
}

// client is what reaches the controls: trusting the simulator's own CA alone where one is named.
func (s *simFlags) client() (*http.Client, string, error) {
	if s.url == "" {
		return nil, "", errors.New("name the simulator's controls with --sim")
	}
	c := &http.Client{Timeout: requestLimit}
	if s.ca != "" {
		pem, err := os.ReadFile(s.ca)
		if err != nil {
			return nil, "", err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, "", fmt.Errorf("%s holds no certificate", s.ca)
		}
		c.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	}
	return c, strings.TrimSuffix(s.url, "/"), nil
}

// call sends body, as JSON where there is one, and decodes a 200 answer into into where it is not nil.
func call(ctx context.Context, c *http.Client, method, url string, body, into any) error {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s answered %s: %s", url, resp.Status, strings.TrimSpace(string(msg)))
	}
	if into == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(into)
}
