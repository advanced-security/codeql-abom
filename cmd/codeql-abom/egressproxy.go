package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/egress"
	"github.com/advanced-security/codeql-abom/internal/execution"
	"github.com/advanced-security/codeql-abom/internal/telemetry"
)

// egressListener is what egress-proxy was told: where it listens, the proxy it serves there, where it
// serves what it did, and where its identity is mounted.
type egressListener struct {
	addr, metrics string
	proxy         *egress.Proxy
	// identity is the directory csi-driver-spiffe mounts the listener's SPIFFE identity in, which signs
	// the authorities it publishes for the hosts it reads.
	identity string
}

// runEgressProxy forwards each pool's tunnels to the hosts that pool names and refuses, and records,
// everything else. Which pods reach it is the NetworkPolicy's to say, and it reaches an allowed name
// only at public addresses. A host it reads, it reads with authorities it makes for itself and
// publishes signed by its identity.
func runEgressProxy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	l, err := parseEgressProxy(args, stderr)
	if err != nil {
		return err
	}
	var publish http.Handler
	if len(l.proxy.Inspect) > 0 {
		if publish, err = l.authorities(nil); err != nil {
			return fmt.Errorf("egress-proxy: making the authorities it reads with: %w", err)
		}
	}
	l.proxy.Log = stdout
	fmt.Fprintln(stdout, l.said())
	if l.metrics != "" {
		go func() {
			listener, err := net.Listen("tcp", l.metrics)
			if err == nil {
				err = serveEgressMetrics(ctx, listener, publish, metricsIdle)
			}
			if err != nil {
				fmt.Fprintf(stderr, "egress-proxy: metrics on %s: %v\n", l.metrics, err)
			}
		}()
	}
	return egress.Listen(ctx, l.addr, l.proxy)
}

func parseEgressProxy(args []string, stderr io.Writer) (egressListener, error) {
	fs := flag.NewFlagSet("egress-proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", ":3128", "address to listen on")
	allow := fs.String("allow", strings.Join(egress.CopilotHosts, ","),
		"comma-separated hosts tunnels may reach; a leading dot allows a suffix")
	private := fs.String("private", "",
		"comma-separated host:port destinations reached at a private address: a simulated GitHub, never a real one")
	metrics := fs.String("metrics-addr", "",
		"address for a second listener serving only /healthz and /metrics, for a scraper rather than a tunnel's client, "+
			"and /authority where hosts are read")
	reads := inspected{}
	fs.Var(reads, "inspect",
		"host=/path[,/path]: a host whose requests are read rather than tunneled, forwarding only GET and HEAD under "+
			"the paths named; given once for each host")
	identity := fs.String("identity-dir", "",
		"directory holding this listener's SPIFFE identity, which signs the authorities it reads with")
	if err := fs.Parse(args); err != nil {
		return egressListener{}, err
	}
	if fs.NArg() > 0 {
		return egressListener{}, errors.New("egress-proxy: takes no arguments")
	}
	hosts := splitList(*allow)
	if len(hosts) == 0 {
		return egressListener{}, errors.New("egress-proxy: name at least one host tunnels may reach")
	}
	destinations := splitList(*private)
	for _, d := range destinations {
		if host, port, err := net.SplitHostPort(d); err != nil || host == "" || !numeric(port) {
			return egressListener{}, fmt.Errorf("egress-proxy: --private takes host:port destinations, and %q is not one", d)
		}
	}
	proxy := &egress.Proxy{Allow: hosts, Private: destinations}
	if len(reads) > 0 {
		if err := reads.check(proxy, *identity, *metrics); err != nil {
			return egressListener{}, fmt.Errorf("egress-proxy: %w", err)
		}
		proxy.Inspect = reads
	}
	return egressListener{addr: *addr, metrics: *metrics, proxy: proxy, identity: *identity}, nil
}

// inspected is --inspect: each host the listener reads, and the paths it forwards there.
type inspected map[string][]string

// hostName is a host's name, without a port or a leading dot: an authority is constrained to it exactly.
var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func (i inspected) String() string {
	var out []string
	for _, host := range slices.Sorted(maps.Keys(i)) {
		out = append(out, host+"="+strings.Join(i[host], ","))
	}
	return strings.Join(out, " ")
}

func (i inspected) Set(value string) error {
	host, paths, ok := strings.Cut(value, "=")
	host = strings.ToLower(strings.TrimSpace(host))
	prefixes := splitList(paths)
	switch {
	case !ok || len(prefixes) == 0:
		return fmt.Errorf("%q is not host=/path[,/path]", value)
	case !hostName.MatchString(host):
		return fmt.Errorf("%q is not a host's name: an authority signs a name exactly, with no port or leading dot", host)
	case i[host] != nil:
		return fmt.Errorf("%s is named twice", host)
	}
	for _, p := range prefixes {
		switch {
		case !strings.HasPrefix(p, "/") || strings.TrimSuffix(path.Clean(p), "/") != strings.TrimSuffix(p, "/"):
			return fmt.Errorf("%s: %q is not a clean path that begins with /", host, p)
		case p == "/":
			return fmt.Errorf("%s: forwarding / forwards the whole host, which is a tunnel: name it in --allow instead", host)
		}
	}
	i[host] = prefixes
	return nil
}

// check refuses reading a host the proxy also tunnels to, and reading any without an identity to sign
// the authorities with or a listener to publish them on.
func (i inspected) check(proxy *egress.Proxy, identity, metrics string) error {
	for host := range i {
		if proxy.Tunnels(host) {
			return fmt.Errorf("%s would be both tunneled to and read; name it in --allow or --inspect, not both", host)
		}
	}
	switch {
	case identity == "":
		return errors.New("a listener that reads a host signs the authorities it reads with as its own identity: " +
			"name where it is mounted with --identity-dir")
	case metrics == "":
		return errors.New("a listener that reads a host publishes its authorities beside its metrics: name where with --metrics-addr")
	}
	return nil
}

// authorities makes the authorities the listener reads with and presents, and answers what publishes
// them signed by its identity, read from its directory for each request since it is renewed. now is
// their clock; nil is the wall clock.
func (l egressListener) authorities(now func() time.Time) (http.Handler, error) {
	a, err := egress.NewAuthorities(slices.Sorted(maps.Keys(l.proxy.Inspect)), egress.RotationPeriod, now)
	if err != nil {
		return nil, err
	}
	l.proxy.Authority = a
	dir := l.identity
	return a.Publish(func() (egress.Identity, error) {
		id, err := execution.LoadSVID(dir)
		if err != nil {
			return nil, err
		}
		return id, nil
	}), nil
}

// said is how the listener says what it reaches as it starts.
func (l egressListener) said() string {
	reach := ""
	if len(l.proxy.Private) > 0 {
		reach = fmt.Sprintf(", and %s at a private address", strings.Join(l.proxy.Private, ", "))
	}
	said := fmt.Sprintf("egress-proxy: tunnels from %s reach only %s, on port 443, at public addresses%s", l.addr,
		strings.Join(l.proxy.Allow, ", "), reach)
	if len(l.proxy.Inspect) == 0 {
		return said
	}
	var reads []string
	for _, host := range slices.Sorted(maps.Keys(l.proxy.Inspect)) {
		paths := l.proxy.Inspect[host]
		reads = append(reads, fmt.Sprintf("%s, forwarding only GET and HEAD under %s", host,
			strings.Join(paths, " and ")))
	}
	return fmt.Sprintf("%s; it reads %s, and publishes the authorities it signs them with on %s, signed as the "+
		"identity in %s", said, strings.Join(reads, ", and "), l.metrics, l.identity)
}

// metricsIdle is how long the metrics port keeps a connection nobody is using: long enough for a
// scraper to come back on it.
const metricsIdle = 90 * time.Second

// serveEgressMetrics serves what the listener did on a port of its own, for a scraper rather than a
// tunnel's client, and the authorities it reads with where publish is given, until ctx ends. A
// connection left idle for idle is closed.
func serveEgressMetrics(ctx context.Context, l net.Listener, publish http.Handler, idle time.Duration) error {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", telemetry.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	if publish != nil {
		mux.Handle("GET /authority", publish)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: idle}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// numeric reports whether s is a port number.
func numeric(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n < 65536
}
