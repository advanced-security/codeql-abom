package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/advanced-security/codeql-abom/internal/simgithub"
	"github.com/advanced-security/codeql-abom/internal/synthetic"
)

// served is what serve was told: the simulator, and where and how it is served.
type served struct {
	sim               *simgithub.Server
	addr, controlAddr string
	tlsDir, limits    string
	otherWorld        bool
}

// parseServe reads serve's flags into the simulator they describe, without serving it.
func parseServe(args []string, stderr io.Writer) (*served, error) {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wf := addWorldFlags(fs)
	sv := &served{}
	fs.StringVar(&sv.addr, "addr", "127.0.0.1:8443", "address to serve the simulated GitHub on")
	fs.StringVar(&sv.controlAddr, "control-addr", "127.0.0.1:8444", "address to serve the simulation's controls on: its "+
		"clock, metrics, freshness readings and relay, kept apart from the GitHub surface every egress listener reaches")
	data := fs.String("data", ".abom/sim", "directory holding the App's key and the repositories materialized for cloning")
	fs.StringVar(&sv.tlsDir, "tls", "", "directory holding tls.crt and tls.key from `abom-sim tls`; empty serves plain HTTP")
	fs.StringVar(&sv.limits, "limits", "enterprise", "rate limits: enterprise, as an enterprise organization's installation "+
		"has them, or off")
	latency := fs.Duration("latency", 0, "added before every answer, as a distant GitHub would")
	relay := fs.String("relay-channel", "", "publish a push, signed with the App's webhook secret, for each commit as the clock "+
		"reaches it, at /relay/<channel> as smee.io publishes a channel; empty publishes none")
	lost := fs.Float64("deliveries-lost", 0, "share of deliveries never sent, as GitHub sometimes does, from 0 to 1; "+
		"which ones is drawn from each delivery's id")
	delayed := fs.Duration("deliveries-delayed-up-to", 0, "longest a delivery waits to be sent; how long each waits is "+
		"drawn from its id")
	start := fs.String("start-at", "", "world@time an earlier run's clock stood at, as abom-sim clock --save keeps it; the "+
		"clock starts there for that world, and at the anchor for any other or when empty")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if sv.controlAddr == sv.addr {
		return nil, fmt.Errorf("serve: --control-addr must be another address than --addr %s, which every egress listener "+
			"reaches", sv.addr)
	}
	if *lost < 0 || *lost > 1 || *delayed < 0 {
		return nil, fmt.Errorf("serve: --deliveries-lost is a share from 0 to 1 and --deliveries-delayed-up-to a duration "+
			"from 0, not %v and %s", *lost, *delayed)
	}
	if (*lost > 0 || *delayed > 0) && *relay == "" {
		return nil, fmt.Errorf("serve: --deliveries-lost and --deliveries-delayed-up-to apply to deliveries on " +
			"--relay-channel, and none is named")
	}
	w, err := wf.world()
	if err != nil {
		return nil, err
	}
	key, err := simgithub.AppKey(*data)
	if err != nil {
		return nil, err
	}
	sv.sim = &simgithub.Server{World: w, Started: time.Now(), Cache: filepath.Join(*data, "git", w.ID), Key: key,
		Limits: simgithub.EnterpriseLimits, Latency: *latency}
	if *start != "" {
		if sv.sim.StartAt, err = startAt(*start, w); err != nil {
			return nil, err
		}
		sv.otherWorld = sv.sim.StartAt.IsZero()
	}
	switch sv.limits {
	case "enterprise":
	case "off":
		sv.sim.Limits.Off = true
	default:
		return nil, fmt.Errorf("serve: --limits is enterprise or off, not %q", sv.limits)
	}
	if *relay != "" {
		secret, err := os.ReadFile(filepath.Join(*data, "webhook-secret"))
		if err != nil {
			return nil, fmt.Errorf("serve: --relay-channel signs each delivery with the App's webhook-secret, which abom-sim "+
				"app writes to --data: %w", err)
		}
		sv.sim.Relay, sv.sim.WebhookSecret = *relay, secret
		sv.sim.Deliveries = simgithub.Deliveries{Lost: *lost, DelayedUpTo: *delayed}
	}
	return sv, nil
}

// runServe serves a world until ctx ends.
func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	sv, err := parseServe(args, stderr)
	if err != nil {
		return err
	}
	sim, w := sv.sim, sv.sim.World
	sim.Log = stdout
	if sv.otherWorld {
		fmt.Fprintf(stdout, "abom-sim: --start-at names another world than %s, whose clock starts at its anchor\n", w.ID)
	}
	sim.Deliver(ctx)
	srv := &http.Server{Addr: sv.addr, Handler: sim.Handler(), ReadHeaderTimeout: 30 * time.Second}
	// A relay stream lasts as long as its reader, so it ends with the run rather than holding it open.
	control := &http.Server{Addr: sv.controlAddr, Handler: sim.ControlHandler(), ReadHeaderTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		_ = control.Shutdown(shutdown)
	}()
	scheme := "http"
	if sv.tlsDir != "" {
		scheme = "https"
	}
	fmt.Fprintf(stdout, "abom-sim: serving world %s (%d repositories of %s, seed %d, pool %s) at %s://%s, its controls at "+
		"%s://%s, limits %s\n", w.ID, w.Size, strings.Join(w.Orgs(), ", "), w.Seed, w.Pool.Digest, scheme, sv.addr, scheme,
		sv.controlAddr, sv.limits)
	result := make(chan error, 2)
	for _, s := range []*http.Server{srv, control} {
		go func() { result <- listen(s, sv.tlsDir) }()
	}
	// Either failing stops both: a simulator without its controls cannot be run, nor one without GitHub.
	err = <-result
	_ = srv.Close()
	_ = control.Close()
	if second := <-result; err == nil || errors.Is(err, http.ErrServerClosed) {
		err = second
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// listen serves s, over TLS where tlsDir holds a certificate.
func listen(s *http.Server, tlsDir string) error {
	if tlsDir != "" {
		return s.ListenAndServeTLS(filepath.Join(tlsDir, "tls.crt"), filepath.Join(tlsDir, "tls.key"))
	}
	return s.ListenAndServe()
}

// runApp writes the App directory ABOM reads the world as, holding the simulator's own App key.
func runApp(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("app", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := fs.String("data", ".abom/sim", "directory holding the App's key, as serve reads it")
	out := fs.String("out", "", "directory to write the App into, which must not hold one (required)")
	api := fs.String("api-url", "", "the simulator's REST API, such as https://abom-sim.abom-sim.svc/api/v3 (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || *api == "" {
		return errors.New("app: name --out and --api-url")
	}
	key, err := simgithub.AppKey(*data)
	if err != nil {
		return err
	}
	secret, err := os.ReadFile(filepath.Join(*data, "webhook-secret"))
	if errors.Is(err, os.ErrNotExist) {
		raw := make([]byte, 24)
		_, _ = rand.Read(raw)
		secret = []byte(fmt.Sprintf("%x", raw))
		err = os.WriteFile(filepath.Join(*data, "webhook-secret"), secret, 0o600)
	}
	if err != nil {
		return err
	}
	if err := simgithub.SaveApp(*out, *api, key, string(secret)); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "app: wrote App %d (%s) reading %s to %s\n", simgithub.AppID, simgithub.AppSlug, *api, *out)
	return nil
}

// runTLS issues a CA, and a certificate it signs for the names the simulator is reached by.
func runTLS(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "directory to write ca.crt, tls.crt and tls.key into (required)")
	hosts := fs.String("hosts", "localhost,127.0.0.1", "comma-separated names and addresses the certificate is for")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("tls: name a directory with --out")
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ABOM simulation CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(0, 3, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, MaxPathLenZero: true}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return err
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "abom-sim"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(0, 3, 0), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, h := range strings.Split(*hosts, ",") {
		if h = strings.TrimSpace(h); h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			leaf.IPAddresses = append(leaf.IPAddresses, ip)
		} else {
			leaf.DNSNames = append(leaf.DNSNames, h)
		}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		return err
	}
	for name, block := range map[string]*pem.Block{
		"ca.crt":  {Type: "CERTIFICATE", Bytes: caDER},
		"tls.crt": {Type: "CERTIFICATE", Bytes: leafDER},
		"tls.key": {Type: "EC PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(*out, name), pem.EncodeToMemory(block), 0o600); err != nil {
			return err
		}
	}
	if _, err := tls.LoadX509KeyPair(filepath.Join(*out, "tls.crt"), filepath.Join(*out, "tls.key")); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "tls: a CA and a certificate for %s in %s; trust ca.crt alone to reach nothing else\n", *hosts, *out)
	return nil
}

// startAt is where the clock starts for a spec naming a world and a time: that time for this world,
// and zero, its anchor, for any other, since a store kept from another world is emptied before it is
// read again.
func startAt(spec string, w *synthetic.World) (time.Time, error) {
	world, t, err := parseStart(spec)
	if err != nil {
		return time.Time{}, fmt.Errorf("serve: --start-at %w", err)
	}
	if world != w.ID {
		return time.Time{}, nil
	}
	if t.Before(w.Profile.Anchor) {
		return time.Time{}, fmt.Errorf("serve: --start-at %s is before world %s's anchor %s; what was made before it is "+
			"the world's history, not commits a run delivers", t.Format(time.RFC3339), w.ID, w.Profile.Anchor.Format(time.RFC3339))
	}
	return t, nil
}

// worldID is the shape of a world's name, which a spec carried into a manifest must keep to.
var worldID = regexp.MustCompile(`^w-[0-9a-f]{12}$`)

// parseStart reads world@time, as clock --save writes it.
func parseStart(spec string) (string, time.Time, error) {
	world, at, ok := strings.Cut(spec, "@")
	if !ok || !worldID.MatchString(world) {
		return "", time.Time{}, fmt.Errorf("%q is not world@time", spec)
	}
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%q is not an RFC 3339 time: %w", at, err)
	}
	return world, t, nil
}
