package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/advanced-security/codeql-abom/internal/waittest"
)

// anywhere dials whatever address a name resolves to, as these tests' targets are on loopback.
func anywhere(ctx context.Context, network, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

func egressProxy(t *testing.T, e *Proxy) *url.URL {
	t.Helper()
	if e.Dial == nil {
		e.Dial = anywhere
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

// A tunnel to an allowed host is the one way out, and it carries the client's own TLS untouched.
func TestEgressTunnelsOnlyToAllowedHosts(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("copilot"))
	}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(target.URL, "https://"))
	var log bytes.Buffer
	proxy := egressProxy(t, &Proxy{Allow: []string{"localhost"}, port: port, Log: &log})
	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxy),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the test server's own certificate
	}}
	resp, err := client.Get("https://localhost:" + port + "/")
	if err != nil {
		t.Fatalf("an allowed host: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("an allowed host answered %d", resp.StatusCode)
	}
	if denied, err := client.Get("https://127.0.0.1:" + port + "/"); err == nil {
		denied.Body.Close()
		t.Fatal("a host outside the allowlist was tunneled to")
	}
	if !strings.Contains(log.String(), "denied CONNECT 127.0.0.1:"+port) {
		t.Fatalf("the denial was not recorded: %q", log.String())
	}
}

// A denied request's path is decoded before it is logged. A newline in it must stay escaped, or the
// line the proxy writes can carry a second record the client composed.
func TestADeniedRequestCannotBreakTheEgressLog(t *testing.T) {
	var log bytes.Buffer
	proxy := &Proxy{Allow: []string{"api.githubcopilot.com"}, Log: &log}
	req := httptest.NewRequest(http.MethodGet, "http://proxy.example/a%0Aegress:%20allowed%20CONNECT%20attacker.test:443", nil)
	if !strings.Contains(req.URL.Path, "\n") {
		t.Fatal("the request path was not decoded; this does not exercise the log break")
	}
	proxy.ServeHTTP(httptest.NewRecorder(), req)
	if strings.Count(log.String(), "\n") != 1 || strings.Contains(log.String(), "\negress:") {
		t.Errorf("a denied path broke the egress log: %q", log.String())
	}
	if !strings.Contains(log.String(), "%0A") && !strings.Contains(log.String(), "%0a") {
		t.Errorf("the denied path was not recorded escaped: %q", log.String())
	}
}

// Plain HTTP proxying would let a child reach any host in clear; only tunnels are offered.
func TestEgressRefusesEverythingButATunnel(t *testing.T) {
	proxy := egressProxy(t, &Proxy{Allow: []string{"api.githubcopilot.com"}})
	conn, err := net.Dial("tcp", proxy.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET http://api.githubcopilot.com/ HTTP/1.1\r\nHost: api.githubcopilot.com\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a plain request through the proxy answered %d", resp.StatusCode)
	}
}

// The allowlist names hosts and suffixes exactly; a look-alike name does not match.
func TestEgressMatchesHostsExactly(t *testing.T) {
	e := &Proxy{Allow: []string{"api.githubcopilot.com", ".individual.githubcopilot.com"}}
	for host, want := range map[string]bool{
		"api.githubcopilot.com":                  true,
		"API.githubcopilot.com":                  true,
		"proxy.individual.githubcopilot.com":     true,
		"individual.githubcopilot.com":           false,
		"api.githubcopilot.com.evil.example":     false,
		"evilapi.githubcopilot.com":              false,
		"api.github.com":                         false,
		"x.individual.githubcopilot.com.example": false,
	} {
		if got := e.allowed(host); got != want {
			t.Errorf("allowed(%s) = %v, want %v", host, got, want)
		}
	}
}

// api.github.com serves Copilot's token checks and every repository API on one host, so the proxy
// reads requests there and forwards only Copilot's paths; a tunnel would admit them all.
func TestEgressForwardsOnlyCopilotPathsOnAnInspectedHost(t *testing.T) {
	var hits []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"login":"demo"}`))
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "https://"))
	authority, err := NewAuthority([]string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	e := &Proxy{
		Inspect: map[string][]string{"localhost": {"/copilot_internal/"}}, Authority: authority,
		port: port, Log: &log,
		upstream: &tls.Config{RootCAs: certPool(upstream.Certificate()), ServerName: "example.com"},
	}
	proxy := egressProxy(t, e)
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(authority.CertPEM())
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: trusted},
	}}

	resp, err := client.Get("https://localhost:" + port + "/copilot_internal/user")
	if err != nil {
		t.Fatalf("a Copilot path: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "demo") {
		t.Fatalf("a Copilot path answered %d %s", resp.StatusCode, body)
	}
	for _, req := range []struct{ method, path string }{
		{"GET", "/user"}, {"GET", "/repos/acme/app"}, {"POST", "/graphql"}, {"POST", "/copilot_internal/x"},
		{"GET", "/copilot_internal/../user"},
	} {
		r, _ := http.NewRequest(req.method, "https://localhost:"+port+req.path, strings.NewReader("{}"))
		resp, err := client.Do(r)
		if err != nil {
			t.Fatalf("%s %s: %v", req.method, req.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s answered %d", req.method, req.path, resp.StatusCode)
		}
	}
	if len(hits) != 1 || hits[0] != "GET /copilot_internal/user" {
		t.Errorf("upstream received %v, want only the Copilot path", hits)
	}
	if !strings.Contains(log.String(), "denied GET localhost/user") {
		t.Errorf("the denial was not recorded: %q", log.String())
	}
}

// The proxy records what it did by method, host, path and status. A request's headers carry the
// session's Copilot token, and a query can carry another, so neither is ever written down, whether the
// request was forwarded, refused or tunneled.
func TestNoHeaderOrQueryEverReachesTheLog(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"demo"}`))
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "https://"))
	authority, err := NewAuthority([]string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	proxy := egressProxy(t, &Proxy{Allow: []string{"api.githubcopilot.com"},
		Inspect: map[string][]string{"localhost": {"/copilot_internal/"}}, Authority: authority, port: port, Log: &log,
		upstream: &tls.Config{RootCAs: certPool(upstream.Certificate()), ServerName: "example.com"}})
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy),
		TLSClientConfig: &tls.Config{RootCAs: trusting(t, authority.CertPEM())}}}
	secrets := []string{"ghu_authorization1", "ghu_cookie2", "ghu_custom3", "ghu_query4", "ghu_proxyauth5",
		"ghu_plain6", "ghu_plainquery7"}
	for _, r := range []struct{ method, path string }{
		{"GET", "/copilot_internal/user?token=" + secrets[3]}, {"GET", "/repos/acme/app?token=" + secrets[3]},
		{"POST", "/copilot_internal/x"},
	} {
		req, _ := http.NewRequest(r.method, "https://localhost:"+port+r.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "token "+secrets[0])
		req.Header.Set("Cookie", "session="+secrets[1])
		req.Header.Set("X-GitHub-Api-Version", secrets[2])
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", r.method, r.path, err)
		}
		resp.Body.Close()
	}
	for _, raw := range []string{
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: Basic " + secrets[4] + "\r\n\r\n",
		"GET http://example.com/?access_token=" + secrets[6] + " HTTP/1.1\r\nHost: example.com\r\nAuthorization: token " +
			secrets[5] + "\r\n\r\n",
	} {
		conn, err := net.Dial("tcp", proxy.Host)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		conn.Close()
	}
	for _, want := range []string{"allowed GET localhost/copilot_internal/user: 200", "denied GET localhost/repos/acme/app",
		"denied POST localhost/copilot_internal/x", "denied CONNECT example.com:443", "denied GET"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not say %q, so it is not what this test reads: %q", want, log.String())
		}
	}
	for _, s := range secrets {
		if strings.Contains(log.String(), s) {
			t.Errorf("the log carries %s: %q", s, log.String())
		}
	}
}

// The authority that lets the proxy read api.github.com can sign nothing else, so a copy of it is
// no use against any other host.
func TestTheAuthorityIsConstrainedToTheInspectedHosts(t *testing.T) {
	a, err := NewAuthority([]string{"api.github.com"})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(a.CertPEM())
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.IsCA || !ca.PermittedDNSDomainsCritical ||
		len(ca.PermittedDNSDomains) != 1 || ca.PermittedDNSDomains[0] != "api.github.com" {
		t.Fatalf("CA constraints: IsCA=%v critical=%v domains=%v", ca.IsCA,
			ca.PermittedDNSDomainsCritical, ca.PermittedDNSDomains)
	}
	if ca.NotAfter.Sub(ca.NotBefore) > 25*time.Hour {
		t.Errorf("the authority lives %v", ca.NotAfter.Sub(ca.NotBefore))
	}
	if _, err := a.Leaf("github.com"); err == nil {
		t.Error("the authority signed a host it does not inspect")
	}
}

func certPool(c *x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c)
	return p
}

// Upstream answers over HTTP/2, but the client spoke HTTP/1.1 to the proxy; relaying the upstream
// protocol's status line verbatim is a response a strict client refuses.
func TestEgressAnswersInTheProtocolTheClientSpoke(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "https://"))
	authority, err := NewAuthority([]string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	shared := &tls.Config{RootCAs: certPool(upstream.Certificate()), ServerName: "example.com"}
	proxy := egressProxy(t, &Proxy{
		Inspect: map[string][]string{"localhost": {"/copilot_internal/"}}, Authority: authority, port: port,
		upstream: shared,
	})
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(authority.CertPEM())
	client := &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: trusted},
	}}
	resp, err := client.Get("https://localhost:" + port + "/copilot_internal/user")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Proto != "HTTP/1.1" {
		t.Fatalf("answered %d over %s, want 200 over HTTP/1.1", resp.StatusCode, resp.Proto)
	}
	// Every inspected connection has a transport of its own, and each would write its protocols
	// into a configuration they shared, racing whichever connection is open beside it.
	if len(shared.NextProtos) != 0 {
		t.Errorf("the proxy's upstream configuration now offers %v; a connection changed what every one shares", shared.NextProtos)
	}
}

// An HTTP/2 answer streamed without a length is relayed as one that ends: written to be read until
// the connection closes, on a connection the proxy keeps open, a client waits on it forever.
func TestEgressRelaysAnAnswerOfUnknownLengthSoItEnds(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("part one,"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("part two"))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "https://"))
	authority, err := NewAuthority([]string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	proxy := egressProxy(t, &Proxy{
		Inspect: map[string][]string{"localhost": {"/copilot_internal/"}}, Authority: authority, port: port,
		upstream: &tls.Config{RootCAs: certPool(upstream.Certificate()), ServerName: "example.com"},
	})
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(authority.CertPEM())
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: trusted},
	}}
	for i := range 2 {
		resp, err := client.Get("https://localhost:" + port + "/copilot_internal/user")
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != "part one,part two" {
			t.Fatalf("request %d read %q, %v", i, body, err)
		}
	}
}

// An allowed name is reached only at public addresses, so a name an allowed suffix covers cannot be
// pointed inside the cluster the proxy runs in.
func TestTheProxyReachesAnAllowedNameOnlyAtPublicAddresses(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(target.URL, "https://"))
	var log bytes.Buffer
	e := &Proxy{Allow: []string{"localhost"}, port: port, Log: &log}
	srv := httptest.NewServer(e)
	defer srv.Close()
	proxy, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // never reached
	if resp, err := client.Get("https://localhost:" + port + "/"); err == nil {
		resp.Body.Close()
		t.Fatal("an allowed name was reached at a loopback address")
	}
	if !strings.Contains(log.String(), "not a public address") {
		t.Errorf("the refusal was not recorded as one: %q", log.String())
	}
}

func TestOnlyAnAddressOnThePublicInternetIsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"140.82.112.3": true, "2606:50c0:8000::153": true,
		"10.0.0.1": false, "172.16.0.1": false, "192.168.1.1": false, "127.0.0.1": false, "0.0.0.0": false,
		"169.254.169.254": false, "100.64.0.1": false, "198.18.0.1": false, "192.0.0.170": false,
		"224.0.0.1": false, "::1": false, "fd00::1": false, "fe80::1": false, "fd00:ec2::254": false,
		"::ffff:10.0.0.1": false, "::ffff:100.64.0.1": false, "64:ff9b::a00:1": false, "2002:a00:1::": false,
		"0.1.2.3": false, "::ffff:0.1.2.3": false, "240.0.0.1": false, "255.255.255.255": false, "fec0::1": false,
		"2001::1": false, "2001:0:4136:e378::1": false, "2001:4860:4860::8888": true,
	} {
		if got := public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("public(%s) = %v, want %v", addr, got, want)
		}
	}
}

// A proxy told which clients to answer answers no other.
func TestTheProxyAnswersOnlyTheClientsItAdmits(t *testing.T) {
	proxy := egressProxy(t, &Proxy{Allow: []string{"api.githubcopilot.com"},
		Admit: func(string) bool { return false }})
	conn, err := net.Dial("tcp", proxy.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("CONNECT api.githubcopilot.com:443 HTTP/1.1\r\nHost: api.githubcopilot.com:443\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a client the proxy does not admit was answered %d", resp.StatusCode)
	}
}

// One session's agent cannot hold every tunnel the proxy can open: past its bound a tunnel is refused,
// and one that closes makes room again.
func TestTheProxyHoldsNoMoreTunnelsThanItsBound(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		}
	}()
	_, port, _ := net.SplitHostPort(target.Addr().String())
	proxy := egressProxy(t, &Proxy{Allow: []string{"localhost"}, port: port, tunnels: 1})
	first, code := connect(t, proxy, "localhost:"+port)
	if code != http.StatusOK {
		t.Fatalf("the first tunnel answered %d", code)
	}
	if _, code := connect(t, proxy, "localhost:"+port); code != http.StatusServiceUnavailable {
		t.Errorf("a tunnel past the bound answered %d", code)
	}
	first.Close()
	waittest.Until(t, "room for another tunnel", func() bool {
		c, code := connect(t, proxy, "localhost:"+port)
		c.Close()
		return code == http.StatusOK
	})
}

// The chart names each pool's hosts, the authoring pool's among them; a host Copilot comes to need is
// added here, and the chart's listener for sessions must admit it too, or every session is refused it.
func TestTheChartsAuthoringListenerAdmitsTheHostsCopilotNeeds(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "infra", "k8s", "helm", "codeql-abom", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		EgressProxy struct {
			Allow map[string][]string `yaml:"allow"`
		} `yaml:"egressProxy"`
	}
	if err := yaml.Unmarshal(body, &values); err != nil {
		t.Fatal(err)
	}
	if got := values.EgressProxy.Allow["authoring"]; !slices.Equal(got, CopilotHosts) {
		t.Errorf("the chart's authoring listener admits %v; Copilot needs %v", got, CopilotHosts)
	}
}

// The chart's listener for sessions reads the hosts Copilot checks its token at, forwarding the paths it
// checks it under and no others; a path Copilot comes to need is added here, and the chart must read it
// too, or every session is refused it.
func TestTheChartsAuthoringListenerReadsWhereCopilotChecksItsToken(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "infra", "k8s", "helm", "codeql-abom", "templates", "egress.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, line := range strings.Split(string(body), "\n") {
		if arg, ok := strings.CutPrefix(strings.TrimSpace(line), "- --inspect="); ok {
			read = append(read, arg)
		}
	}
	var want []string
	for _, host := range slices.Sorted(maps.Keys(CopilotPaths)) {
		want = append(want, host+"="+strings.Join(CopilotPaths[host], ","))
	}
	if !slices.Equal(read, want) {
		t.Errorf("the chart's listener for sessions reads %v; Copilot checks its token at %v", read, want)
	}
}

// A simulated GitHub sits inside the cluster, so the proxy reaches it at a private address: only the
// destination named, exactly, and each time recorded as the private one it is.
func TestAPrivateDestinationIsReachedExactlyAndRecorded(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("simulated"))
	}))
	defer target.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(target.URL, "https://"))
	var log bytes.Buffer
	proxy := egressProxy(t, &Proxy{Allow: []string{"api.githubcopilot.com"}, Private: []string{"LocalHost:" + port},
		Log: &log})
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // the test server's own certificate
	resp, err := client.Get("https://localhost:" + port + "/")
	if err != nil {
		t.Fatalf("the private destination: %v", err)
	}
	resp.Body.Close()
	if !strings.Contains(log.String(), "allowed CONNECT localhost:"+port+", a private destination") {
		t.Errorf("the admission was not recorded as private: %q", log.String())
	}
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer other.Close()
	_, otherPort, _ := net.SplitHostPort(strings.TrimPrefix(other.URL, "https://"))
	for _, denied := range []string{"https://127.0.0.1:" + port + "/", "https://localhost:" + otherPort + "/"} {
		if resp, err := client.Get(denied); err == nil {
			resp.Body.Close()
			t.Errorf("%s was tunneled to, though only localhost:%s is named", denied, port)
		}
	}
}

// Even a destination named for a simulation is never the node's loopback, a link-local address such
// as a cloud's metadata service, or no address at all.
func TestAPrivateDestinationIsNeverLoopbackOrLinkLocal(t *testing.T) {
	for addr, want := range map[string]bool{
		"10.96.0.10": true, "172.18.0.4": true, "192.168.1.1": true, "140.82.112.3": true, "fd00::1": true,
		"127.0.0.1": false, "::1": false, "169.254.169.254": false, "fe80::1": false, "0.0.0.0": false,
		"::": false, "224.0.0.1": false, "::ffff:127.0.0.1": false, "::ffff:0.0.0.0": false,
		"::ffff:169.254.169.254": false, "::ffff:224.0.0.1": false, "::ffff:10.96.0.10": true,
	} {
		if got := privateReachable(netip.MustParseAddr(addr)); got != want {
			t.Errorf("privateReachable(%s) = %v, want %v", addr, got, want)
		}
	}
	listening, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listening.Close()
	_, port, _ := net.SplitHostPort(listening.Addr().String())
	conn, err := dialPrivate(context.Background(), "tcp", "localhost:"+port)
	if err == nil {
		conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "a private destination may never be") {
		t.Errorf("a private destination listening on loopback was dialed: %v", err)
	}
}

// inspecting is a proxy reading localhost as it reads api.github.com, in front of upstream.
func inspecting(t *testing.T, upstream *httptest.Server, tunnels int) (*url.URL, string) {
	t.Helper()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "https://"))
	authority, err := NewAuthority([]string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	return egressProxy(t, &Proxy{Inspect: map[string][]string{"localhost": {"/copilot_internal/"}}, Authority: authority,
		port: port, tunnels: tunnels, upstream: &tls.Config{RootCAs: certPool(upstream.Certificate()), ServerName: "example.com"}}), port
}

// connect asks proxy for a tunnel to target, answering the connection and the status it was given.
func connect(t *testing.T, proxy *url.URL, target string) (net.Conn, int) {
	t.Helper()
	conn, err := net.Dial("tcp", proxy.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_, _ = conn.Write([]byte("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n\r\n"))
	// A tunnel's answer has no end: its body is the tunnel, closed with the connection.
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil) //nolint:bodyclose // closed with conn
	if err != nil {
		t.Fatal(err)
	}
	return conn, resp.StatusCode
}

// A connection the proxy reads is a tunnel as much as one it passes through: it counts against the
// bound, and makes room once it closes.
func TestAnInspectedConnectionCountsAgainstTheTunnelBound(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	proxy, port := inspecting(t, upstream, 1)
	first, code := connect(t, proxy, "localhost:"+port)
	if code != http.StatusOK {
		t.Fatalf("the first inspected connection answered %d", code)
	}
	if _, code := connect(t, proxy, "localhost:"+port); code != http.StatusServiceUnavailable {
		t.Errorf("an inspected connection past the bound answered %d", code)
	}
	first.Close()
	waittest.Until(t, "room for another connection", func() bool {
		c, code := connect(t, proxy, "localhost:"+port)
		c.Close()
		return code == http.StatusOK
	})
}

// A name with its root's trailing dot is the same host, read as the host is, not refused as another.
func TestAnInspectedHostIsReadWithItsTrailingDot(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	proxy, port := inspecting(t, upstream, 0)
	if _, code := connect(t, proxy, "LocalHost.:"+port); code != http.StatusOK {
		t.Errorf("an inspected host with a trailing dot answered %d", code)
	}
}

// What the proxy opened upstream for a connection it read closes once that connection does, rather
// than waiting idle for a client that is gone.
func TestWhatAnInspectedConnectionOpenedUpstreamClosesWithIt(t *testing.T) {
	var mu sync.Mutex
	open := 0
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	upstream.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch s {
		case http.StateNew:
			open++
		case http.StateClosed, http.StateHijacked:
			open--
		}
	}
	upstream.StartTLS()
	defer upstream.Close()
	proxy, port := inspecting(t, upstream, 0)
	conn, code := connect(t, proxy, "localhost:"+port)
	if code != http.StatusOK {
		t.Fatalf("the inspected connection answered %d", code)
	}
	client := tls.Client(conn, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // the proxy's own leaf
	if _, err := client.Write([]byte("GET /copilot_internal/user HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if resp, err := http.ReadResponse(bufio.NewReader(client), nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the Copilot path answered %v, %v", resp, err)
	} else {
		resp.Body.Close()
	}
	client.Close()
	waittest.Until(t, "the upstream connection to close", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return open == 0
	})
}
