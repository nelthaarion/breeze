// Command tls-example serves a small Breeze application over native TLS: HTTPS,
// WSS, optional mutual TLS and certificate hot reload.
//
//	go run ./cmd/tls-example
//
// With no -cert and -key it generates a self-signed certificate and prints where it
// wrote it, so a client can be told to trust exactly that file. That is for trying
// the example only: a real deployment uses a certificate from an authority its
// clients trust (-cert and -key).
//
// The defaults bind loopback only. SIGINT and SIGTERM run app.Stop; SIGHUP re-reads
// the certificate files now (Windows never delivers it; -reload-interval still picks
// up a replaced file there).
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

type options struct {
	addr            string
	certFile        string
	keyFile         string
	genDir          string
	genOnly         bool
	clientAuth      string
	clientCA        string
	minTLS          string
	reloadInterval  time.Duration
	shutdownTimeout time.Duration
}

func main() {
	opts := parseFlags()
	if err := run(context.Background(), opts); err != nil {
		log.Fatal(err)
	}
}

func parseFlags() options {
	var opts options
	flag.StringVar(&opts.addr, "addr", "127.0.0.1:8443", "HTTPS listen address (host:port)")
	flag.StringVar(&opts.certFile, "cert", "", "PEM certificate chain, used with -key; empty generates a self-signed pair")
	flag.StringVar(&opts.keyFile, "key", "", "PEM private key for -cert")
	flag.StringVar(&opts.genDir, "gen-dir", "", "directory for the generated certificates, kept on exit (default: a temporary directory removed on exit)")
	flag.BoolVar(&opts.genOnly, "gen-only", false, "write the generated certificates to -gen-dir and exit")
	flag.StringVar(&opts.clientAuth, "client-auth", "none", "mutual TLS: none, optional or required")
	flag.StringVar(&opts.clientCA, "client-ca", "", "PEM file of the certificates client certificates must chain to (reloaded when it changes)")
	flag.StringVar(&opts.minTLS, "min-tls", "1.2", "lowest TLS version accepted: 1.2 or 1.3")
	flag.DurationVar(&opts.reloadInterval, "reload-interval", 0, "how often the certificate files are checked for changes; 0 keeps Breeze's default (1m)")
	flag.DurationVar(&opts.shutdownTimeout, "shutdown-timeout", 10*time.Second, "graceful shutdown budget")
	flag.Parse()
	return opts
}

// settings is what the flags mean once they have been checked.
type settings struct {
	host       string
	port       int
	minVersion uint16
	clientAuth breeze.TLSClientAuth
}

func (o options) parse() (settings, error) {
	var s settings

	host, portText, err := net.SplitHostPort(o.addr)
	if err != nil {
		return s, fmt.Errorf("invalid -addr %q: %w", o.addr, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return s, fmt.Errorf("invalid port in -addr %q", o.addr)
	}
	s.host, s.port = host, port

	switch o.minTLS {
	case "1.2":
		s.minVersion = tls.VersionTLS12
	case "1.3":
		s.minVersion = tls.VersionTLS13
	default:
		return s, fmt.Errorf("invalid -min-tls %q: want 1.2 or 1.3", o.minTLS)
	}

	switch o.clientAuth {
	case "none":
		s.clientAuth = breeze.TLSClientAuthNone
		if o.clientCA != "" {
			return s, errors.New("-client-ca has no effect without -client-auth optional or required")
		}
	case "optional", "required":
		if o.clientAuth == "optional" {
			s.clientAuth = breeze.TLSClientAuthOptional
		} else {
			s.clientAuth = breeze.TLSClientAuthRequired
		}
		if o.clientCA == "" {
			return s, fmt.Errorf("-client-auth %s needs -client-ca; to try it with generated certificates run "+
				"once with `-gen-only -gen-dir ./certs`, then pass -client-ca ./certs/client.pem", o.clientAuth)
		}
	default:
		return s, fmt.Errorf("invalid -client-auth %q: want none, optional or required", o.clientAuth)
	}

	if (o.certFile == "") != (o.keyFile == "") {
		return s, errors.New("-cert and -key go together")
	}
	if o.genOnly {
		if o.certFile != "" {
			return s, errors.New("-gen-only generates certificates; it cannot be combined with -cert and -key")
		}
		if o.genDir == "" {
			return s, errors.New("-gen-only needs -gen-dir")
		}
	}
	if o.genDir != "" && o.certFile != "" {
		return s, errors.New("-gen-dir applies only when the certificate is generated; drop -cert and -key")
	}
	return s, nil
}

func run(parent context.Context, opts options) error {
	cfg, err := opts.parse()
	if err != nil {
		return err
	}

	certFile, keyFile := opts.certFile, opts.keyFile
	var demo demoFiles
	generated := certFile == ""
	if generated {
		dir := opts.genDir
		if dir == "" {
			tmp, err := os.MkdirTemp("", "breeze-tls-example-")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(tmp) }()
			dir = tmp
		}
		demo, err = writeDemoCertificates(dir)
		if err != nil {
			return fmt.Errorf("generate certificates: %w", err)
		}
		if opts.genOnly {
			fmt.Printf("wrote %s, %s (server) and %s, %s (client)\n",
				demo.cert, demo.key, demo.clientCert, demo.clientKey)
			return nil
		}
		certFile, keyFile = demo.cert, demo.key
	}

	ctx, stopSignals := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	pool := breeze.NewEventLoopWorkerPool(runtime.NumCPU())
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), opts.shutdownTimeout)
		defer cancel()
		pool.Shutdown(shutdownCtx)
	}()

	router := breeze.NewRouter()
	app := breeze.New(router, pool)

	// SetTLS validates the configuration now: a missing, unparsable or expired
	// certificate, or a client CA file with no certificate in it, fails here rather
	// than at the first handshake. It must run before Run.
	if err := app.SetTLS(breeze.TLSConfig{
		CertFile:       certFile,
		KeyFile:        keyFile,
		MinVersion:     cfg.minVersion,
		ClientAuth:     cfg.clientAuth,
		ClientCAFile:   opts.clientCA,
		ReloadInterval: opts.reloadInterval,
	}); err != nil {
		return fmt.Errorf("TLS: %w", err)
	}

	router.Handle(breeze.GET, "/", func(c *breeze.Context) error {
		return c.WriteString("Breeze TLS example: GET /tls, GET /stats, GET /healthz, WSS /ws\n")
	})
	router.Handle(breeze.GET, "/healthz", func(c *breeze.Context) error {
		c.Status(200)
		return c.WriteString("ok\n")
	})
	router.Handle(breeze.GET, "/tls", connectionHandler)
	router.Handle(breeze.GET, "/stats", func(c *breeze.Context) error {
		st, ok := app.TLSStats()
		if !ok {
			c.Status(500)
			return c.WriteString("TLS counters are not available\n")
		}
		return c.JSON(newStatsInfo(st))
	})

	// A WebSocket route needs no TLS code of its own: with SetTLS in effect the same
	// route is served as wss://.
	app.WebSocket("/ws", &breeze.WSHandlerFunc{
		Connect: func(conn *breeze.WSConn) { _ = conn.SendText("echo over TLS ready") },
		Message: func(conn *breeze.WSConn, opcode byte, payload []byte) { _ = conn.Send(opcode, payload) },
	})

	// SIGHUP re-reads the certificate files now, for a renewal that should not wait
	// for the next poll. A pair that does not load is refused and the one in service
	// stays.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				if err := app.ReloadTLSCertificates(); err != nil {
					log.Printf("SIGHUP: certificate reload refused: %v", err)
				} else {
					log.Print("SIGHUP: certificates reloaded")
				}
			}
		}
	}()

	printInstructions(opts, cfg, demo, certFile)

	results := make(chan error, 1)
	go func() { results <- app.RunOn(cfg.host, cfg.port, true) }()

	var startupErr error
	select {
	case <-ctx.Done():
	case err := <-results:
		if err != nil {
			startupErr = fmt.Errorf("listener: %w", err)
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), opts.shutdownTimeout)
	defer cancelShutdown()
	stopErr := app.Stop(shutdownCtx)

	// A listener that failed first has already been read above; one that is still
	// running returns once Stop has closed it. Reading it here is only cleanup.
	select {
	case <-results:
	default:
	}
	return errors.Join(startupErr, stopErr)
}

// connectionInfo is what GET /tls reports about the connection that carried the
// request: the negotiated parameters, not anything the client sent in the request.
type connectionInfo struct {
	Version           string `json:"version"`
	CipherSuite       string `json:"cipher_suite"`
	ALPN              string `json:"alpn"`
	ServerName        string `json:"server_name"`
	Resumed           bool   `json:"resumed"`
	ClientCertSubject string `json:"client_cert_subject"`
}

// connectionHandler shows c.TLS(): the connection's *tls.ConnectionState, nil when
// the connection is not TLS. The value is shared; it is only read here.
func connectionHandler(c *breeze.Context) error {
	st := c.TLS()
	if st == nil {
		c.Status(500)
		return c.WriteString("this connection is not TLS\n")
	}
	info := connectionInfo{
		Version:     tls.VersionName(st.Version),
		CipherSuite: tls.CipherSuiteName(st.CipherSuite),
		ALPN:        st.NegotiatedProtocol,
		ServerName:  st.ServerName,
		Resumed:     st.DidResume,
	}
	// With mutual TLS in optional mode a client may present no certificate at all, so
	// check that one was verified and is present before indexing PeerCertificates.
	if len(st.VerifiedChains) > 0 && len(st.PeerCertificates) > 0 {
		info.ClientCertSubject = st.PeerCertificates[0].Subject.String()
	}
	return c.JSON(info)
}

// statsInfo is a selection of app.TLSStats(), under names that are easy to read in
// curl output. The full set, including handshake timing and refusal counters, is in
// breeze.TLSStats.
type statsInfo struct {
	Handshakes          uint64 `json:"handshakes"`
	Failures            uint64 `json:"failures"`
	Resumed             uint64 `json:"resumed"`
	TLS13               uint64 `json:"tls13"`
	TLS12               uint64 `json:"tls12"`
	MutualTLS           uint64 `json:"mutual_tls"`
	PlainHTTP           uint64 `json:"plain_http"`
	Active              int64  `json:"active"`
	CertificateReloads  uint64 `json:"certificate_reloads"`
	LastReloadError     string `json:"last_reload_error"`
	CertificateNotAfter string `json:"certificate_not_after"`
}

func newStatsInfo(st breeze.TLSStats) statsInfo {
	out := statsInfo{
		Handshakes:         st.Handshakes,
		Failures:           st.Failures,
		Resumed:            st.Resumed,
		TLS13:              st.TLS13,
		TLS12:              st.TLS12,
		MutualTLS:          st.MTLS,
		PlainHTTP:          st.PlainHTTP,
		Active:             st.Active,
		CertificateReloads: st.CertificateReloads,
		LastReloadError:    st.LastReloadError,
	}
	if !st.CertificateNotAfter.IsZero() {
		out.CertificateNotAfter = st.CertificateNotAfter.UTC().Format(time.RFC3339)
	}
	return out
}

func printInstructions(opts options, cfg settings, demo demoFiles, certFile string) {
	base := "https://" + opts.addr
	fmt.Printf("Breeze TLS example listening on %s\n", base)
	fmt.Printf("  GET %s/tls      negotiated version, cipher suite, ALPN, client certificate\n", base)
	fmt.Printf("  GET %s/stats    TLS counters\n", base)
	fmt.Printf("  WSS wss://%s/ws  echo\n", opts.addr)
	if demo.cert == "" {
		fmt.Printf("  certificate: %s (key %s)\n", certFile, opts.keyFile)
		return
	}
	fmt.Printf("  certificate: %s (self-signed, generated; for trying the example only)\n", demo.cert)
	fmt.Printf("  try it:      curl --cacert %s %s/tls\n", demo.cert, base)
	if cfg.clientAuth != breeze.TLSClientAuthNone {
		fmt.Printf("  client cert: %s (key %s)\n", demo.clientCert, demo.clientKey)
	}
}
