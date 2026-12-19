package breeze

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2/internal/ratelimit"
)

// tls_config.go — the configuration of Breeze's native TLS. The architecture is in
// docs/adr/0001-native-tls.md; this file is what an application sets.

// TLSClientAuth selects mutual TLS.
type TLSClientAuth uint8

const (
	// TLSClientAuthNone does not ask for a client certificate.
	TLSClientAuthNone TLSClientAuth = iota
	// TLSClientAuthOptional asks for one and verifies it against ClientCAs if given.
	TLSClientAuthOptional
	// TLSClientAuthRequired refuses a client without a certificate that verifies.
	TLSClientAuthRequired
)

// TLSHandshakeRate is a rate in handshakes per second with a burst.
type TLSHandshakeRate struct {
	Rate  float64
	Burst int
}

// TLSConfig configures native TLS (Breeze.SetTLS, TCPConfig.TLS). The zero value of
// every field is a safe default; only a certificate source is required.
type TLSConfig struct {
	// Certificate sources — set exactly one kind:
	//   - CertFile/KeyFile (PEM), reloaded when the files change (ReloadInterval);
	//   - Certificates, fixed;
	//   - GetCertificate, called for every handshake (ACME managers, custom stores).
	CertFile, KeyFile string
	Certificates      []tls.Certificate
	GetCertificate    func(*tls.ClientHelloInfo) (*tls.Certificate, error)

	// ReloadInterval is how often CertFile/KeyFile and ClientCAFile are checked for
	// changes (size and modification time). Default 1 minute; negative disables the
	// polling (ReloadCertificates still works).
	ReloadInterval time.Duration

	// ClientAuth enables mutual TLS. ClientCAs, or ClientCAFile (PEM, reloaded like
	// the certificate), is the pool client certificates must chain to; it is required
	// for TLSClientAuthRequired.
	ClientAuth   TLSClientAuth
	ClientCAs    *x509.CertPool
	ClientCAFile string

	// MinVersion and MaxVersion default to TLS 1.2 and TLS 1.3. Versions below 1.2
	// are refused.
	MinVersion, MaxVersion uint16

	// CipherSuites restricts the TLS 1.2 suites (TLS 1.3 suites are not
	// configurable). Default: ECDHE with AES-GCM or ChaCha20-Poly1305 only
	// (forward secrecy, AEAD records). Go's own default also enables the ECDHE
	// CBC-SHA suites; list them here explicitly to accept very old clients.
	CipherSuites []uint16

	// CurvePreferences restricts key exchange groups. Default: Go's defaults,
	// including the X25519MLKEM768 post-quantum hybrid.
	CurvePreferences []tls.CurveID

	// NextProtos is the ALPN list. Default "http/1.1" for the HTTP server (Breeze does
	// not speak h2, and a client that offers only h2 is refused rather than
	// misunderstood); none for the TCP server.
	NextProtos []string

	// SessionTicketsDisabled turns resumption off: every connection pays a full
	// handshake, in exchange for forward secrecy that does not depend on ticket keys.
	SessionTicketsDisabled bool

	// SessionTicketRotation is how often a new ticket key is introduced. Default 1
	// hour. SessionTicketKeep is how many previous keys still decrypt tickets
	// (default 11, so a ticket resumes for up to 12 hours).
	SessionTicketRotation time.Duration
	SessionTicketKeep     int

	// SessionTicketKeys, when set, supplies the ticket keys instead (first key
	// encrypts, all decrypt) so a fleet shares them; it is called every
	// SessionTicketRotation from the ticker and must be fast.
	SessionTicketKeys func() ([][32]byte, error)

	// ClientHelloTimeout bounds the time from accept to a complete ClientHello;
	// HandshakeTimeout bounds the handshake after it. Defaults 10s and 10s.
	ClientHelloTimeout time.Duration
	HandshakeTimeout   time.Duration

	// MaxConcurrentHandshakes caps handshakes in progress (each holds a goroutine
	// waiting on the network). Default 4096. Beyond it new connections are refused.
	MaxConcurrentHandshakes int

	// HandshakeCPU caps handshakes doing cryptographic work at the same moment; a
	// handshake waiting for the peer does not hold a slot. Default GOMAXPROCS.
	HandshakeCPU int

	// HandshakeRatePerIP limits full and resumed handshakes per client IP (IPv6 by
	// /64); HandshakeRate limits them for the whole server. The zero value of
	// HandshakeRatePerIP means the default 50/s, burst 100; the zero value of
	// HandshakeRate means no server-wide limit. A Rate <= 0 (for example -1)
	// disables a limit.
	HandshakeRatePerIP TLSHandshakeRate
	HandshakeRate      TLSHandshakeRate

	// Per-connection memory budget. A connection that exceeds one is closed.
	MaxClientHelloBytes  int // default 32 KiB
	MaxHandshakeBytes    int // inbound bytes buffered during the handshake; default 64 KiB
	MaxPlaintextBuffered int // decrypted bytes the inner handler left unread; default 4 MiB
	MaxPendingWrites     int // AsyncWrite bytes queued + ciphertext not yet taken by the socket; default 16 MiB

	// DynamicRecordSizing keeps Go's small-records-first behaviour (good for page
	// loads on slow links). Default off: full-size records, fewer AEAD calls.
	DynamicRecordSizing bool

	// Config, when set, is the base tls.Config (cloned); the fields above override
	// it. Use it for anything not covered here.
	Config *tls.Config
}

// defaultTLSCipherSuites is the TLS 1.2 list used when none is configured: ECDHE key
// exchange and AEAD record protection only — the TLS 1.2 part of Mozilla's
// "intermediate" profile minus DHE, which crypto/tls does not implement. Order does
// not matter: crypto/tls applies its own preference order (AES-GCM first when the
// CPU and the client favour it) to whatever list it is given.
var defaultTLSCipherSuites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
}

// Errors.
var (
	ErrTLSNoCertificate = errors.New("breeze: TLS needs a certificate source (CertFile/KeyFile, Certificates or GetCertificate)")
	ErrTLSWriteBudget   = errors.New("breeze: TLS connection exceeded its pending-write budget")
)

// tlsSettings is a normalized TLSConfig plus its live state (certificates, CA pool,
// ticket keys, limits). One is shared by every connection of a server.
type tlsSettings struct {
	cfg     TLSConfig
	base    *tls.Config
	derived atomic.Pointer[tls.Config] // base + current client CA pool, for GetConfigForClient

	certs      atomic.Pointer[certSet]
	certMu     sync.Mutex
	certStamp  fileStamp
	caStamp    fileStamp
	lastReload atomic.Int64
	reloadErr  atomic.Pointer[string]
	reloads    atomic.Uint64

	ticketMu      sync.Mutex
	ticketKeys    [][32]byte
	lastTicketRot atomic.Int64

	limiter     *ratelimit.Table
	perIP       ratelimit.Params
	perIPOn     bool
	global      ratelimit.Params
	globalOn    bool
	limiterBase time.Time

	plainHTTPReply []byte
}

type certSet struct {
	certs []*tls.Certificate
}

type fileStamp struct {
	size    int64
	modTime time.Time
	size2   int64
	mod2    time.Time
}

// newTLSSettings validates cfg for a server. http selects the HTTP defaults (ALPN
// http/1.1, the plain-HTTP reply).
func newTLSSettings(cfg TLSConfig, http bool) (*tlsSettings, error) {
	sources := 0
	if cfg.CertFile != "" || cfg.KeyFile != "" {
		sources++
		if cfg.CertFile == "" || cfg.KeyFile == "" {
			return nil, errors.New("breeze: TLS CertFile and KeyFile must be set together")
		}
	}
	if len(cfg.Certificates) > 0 {
		sources++
	}
	if cfg.GetCertificate != nil {
		sources++
	}
	if cfg.Config != nil && (len(cfg.Config.Certificates) > 0 || cfg.Config.GetCertificate != nil) && sources == 0 {
		sources++
	}
	if sources == 0 {
		return nil, ErrTLSNoCertificate
	}
	if sources > 1 {
		return nil, errors.New("breeze: set exactly one TLS certificate source")
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	if cfg.MaxVersion == 0 {
		cfg.MaxVersion = tls.VersionTLS13
	}
	if cfg.MinVersion < tls.VersionTLS12 {
		return nil, errors.New("breeze: TLS versions below 1.2 are not supported")
	}
	if cfg.MaxVersion < cfg.MinVersion {
		return nil, errors.New("breeze: TLS MaxVersion is below MinVersion")
	}
	if cfg.ClientAuth == TLSClientAuthRequired && cfg.ClientCAs == nil && cfg.ClientCAFile == "" {
		return nil, errors.New("breeze: TLSClientAuthRequired needs ClientCAs or ClientCAFile")
	}
	if cfg.ClientCAs != nil && cfg.ClientCAFile != "" {
		return nil, errors.New("breeze: set ClientCAs or ClientCAFile, not both")
	}
	if cfg.ReloadInterval == 0 {
		cfg.ReloadInterval = time.Minute
	}
	if cfg.SessionTicketRotation <= 0 {
		cfg.SessionTicketRotation = time.Hour
	}
	if cfg.SessionTicketKeep <= 0 {
		cfg.SessionTicketKeep = 11
	}
	if cfg.ClientHelloTimeout <= 0 {
		cfg.ClientHelloTimeout = 10 * time.Second
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 10 * time.Second
	}
	if cfg.MaxConcurrentHandshakes <= 0 {
		cfg.MaxConcurrentHandshakes = 4096
	}
	if cfg.HandshakeCPU <= 0 {
		cfg.HandshakeCPU = runtime.GOMAXPROCS(0)
	}
	if cfg.HandshakeRatePerIP == (TLSHandshakeRate{}) {
		cfg.HandshakeRatePerIP = TLSHandshakeRate{Rate: 50, Burst: 100}
	}
	if cfg.MaxClientHelloBytes <= 0 {
		cfg.MaxClientHelloBytes = 32 << 10
	}
	if cfg.MaxHandshakeBytes <= 0 {
		cfg.MaxHandshakeBytes = 64 << 10
	}
	if cfg.MaxPlaintextBuffered <= 0 {
		cfg.MaxPlaintextBuffered = 4 << 20
	}
	if cfg.MaxPendingWrites <= 0 {
		cfg.MaxPendingWrites = 16 << 20
	}
	if cfg.NextProtos == nil && http {
		cfg.NextProtos = []string{"http/1.1"}
	}

	s := &tlsSettings{cfg: cfg, limiterBase: time.Now()}
	if http {
		s.plainHTTPReply = []byte("HTTP/1.0 400 Bad Request\r\nContent-Type: text/plain; charset=utf-8\r\n" +
			"Connection: close\r\n\r\nClient sent an HTTP request to an HTTPS server.\n")
	}

	base := &tls.Config{}
	if cfg.Config != nil {
		base = cfg.Config.Clone()
	}
	base.MinVersion, base.MaxVersion = cfg.MinVersion, cfg.MaxVersion
	if cfg.CipherSuites != nil {
		base.CipherSuites = append([]uint16(nil), cfg.CipherSuites...)
	} else if base.CipherSuites == nil {
		base.CipherSuites = append([]uint16(nil), defaultTLSCipherSuites...)
	}
	if cfg.CurvePreferences != nil {
		base.CurvePreferences = append([]tls.CurveID(nil), cfg.CurvePreferences...)
	}
	if cfg.NextProtos != nil {
		base.NextProtos = append([]string(nil), cfg.NextProtos...)
	}
	base.SessionTicketsDisabled = cfg.SessionTicketsDisabled
	base.DynamicRecordSizingDisabled = !cfg.DynamicRecordSizing
	switch cfg.ClientAuth {
	case TLSClientAuthOptional:
		base.ClientAuth = tls.VerifyClientCertIfGiven
	case TLSClientAuthRequired:
		base.ClientAuth = tls.RequireAndVerifyClientCert
	}
	if cfg.ClientCAs != nil {
		base.ClientCAs = cfg.ClientCAs
	}

	switch {
	case cfg.CertFile != "":
		if err := s.loadCertFiles(true); err != nil {
			return nil, err
		}
		base.Certificates = nil
		base.GetCertificate = s.getCertificate
	case len(cfg.Certificates) > 0:
		set := &certSet{}
		for i := range cfg.Certificates {
			c := cfg.Certificates[i]
			if err := checkCertificate(&c); err != nil {
				return nil, err
			}
			set.certs = append(set.certs, &c)
		}
		s.certs.Store(set)
		base.Certificates = nil
		base.GetCertificate = s.getCertificate
	case cfg.GetCertificate != nil:
		base.GetCertificate = cfg.GetCertificate
	}
	s.base = base

	if cfg.ClientCAFile != "" {
		if err := s.loadClientCAs(true); err != nil {
			return nil, err
		}
		base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { return s.derived.Load(), nil }
	}

	if !cfg.SessionTicketsDisabled {
		if err := s.rotateTicketKeys(time.Now(), true); err != nil {
			return nil, err
		}
	}

	if r := cfg.HandshakeRatePerIP; r.Rate > 0 {
		s.perIP, s.perIPOn = ratelimit.NewParams(r.Rate, r.Burst)
	}
	if r := cfg.HandshakeRate; r.Rate > 0 {
		s.global, s.globalOn = ratelimit.NewParams(r.Rate, r.Burst)
	}
	if s.perIPOn || s.globalOn {
		s.limiter = ratelimit.NewTable(1 << 16)
	}
	return s, nil
}

// checkCertificate refuses a certificate that cannot serve: no key, no leaf, or a
// leaf that has expired or is not yet valid.
func checkCertificate(c *tls.Certificate) error {
	if len(c.Certificate) == 0 || c.PrivateKey == nil {
		return errors.New("breeze: TLS certificate without a chain or private key")
	}
	leaf := c.Leaf
	if leaf == nil {
		var err error
		if leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return fmt.Errorf("breeze: TLS certificate does not parse: %w", err)
		}
		c.Leaf = leaf
	}
	now := time.Now()
	if now.After(leaf.NotAfter) {
		return fmt.Errorf("breeze: TLS certificate for %v expired on %s", leaf.DNSNames, leaf.NotAfter.Format(time.RFC3339))
	}
	if now.Before(leaf.NotBefore) {
		return fmt.Errorf("breeze: TLS certificate for %v is not valid before %s", leaf.DNSNames, leaf.NotBefore.Format(time.RFC3339))
	}
	return nil
}

// getCertificate picks the first certificate the client supports (SNI, signature
// algorithms), else the first one.
func (s *tlsSettings) getCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	set := s.certs.Load()
	if set == nil || len(set.certs) == 0 {
		return nil, ErrTLSNoCertificate
	}
	if len(set.certs) == 1 {
		return set.certs[0], nil
	}
	for _, c := range set.certs {
		if hello.SupportsCertificate(c) == nil {
			return c, nil
		}
	}
	return set.certs[0], nil
}

func statFile(path string) (int64, time.Time, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, time.Time{}, err
	}
	return fi.Size(), fi.ModTime(), nil
}

// loadCertFiles (re)loads CertFile/KeyFile. A pair that fails to load or validate is
// refused and the certificate in service is kept.
func (s *tlsSettings) loadCertFiles(force bool) error {
	s.certMu.Lock()
	defer s.certMu.Unlock()
	sz, mt, err := statFile(s.cfg.CertFile)
	if err != nil {
		return s.recordReload(fmt.Errorf("breeze: TLS certificate: %w", err))
	}
	sz2, mt2, err := statFile(s.cfg.KeyFile)
	if err != nil {
		return s.recordReload(fmt.Errorf("breeze: TLS key: %w", err))
	}
	stamp := fileStamp{size: sz, modTime: mt, size2: sz2, mod2: mt2}
	if !force && stamp == s.certStamp {
		return nil
	}
	pair, err := tls.LoadX509KeyPair(s.cfg.CertFile, s.cfg.KeyFile)
	if err == nil {
		err = checkCertificate(&pair)
	}
	if err != nil {
		return s.recordReload(fmt.Errorf("breeze: TLS certificate reload refused, keeping the current one: %w", err))
	}
	s.certs.Store(&certSet{certs: []*tls.Certificate{&pair}})
	s.certStamp = stamp
	s.reloads.Add(1)
	return s.recordReload(nil)
}

func (s *tlsSettings) loadClientCAs(force bool) error {
	s.certMu.Lock()
	defer s.certMu.Unlock()
	sz, mt, err := statFile(s.cfg.ClientCAFile)
	if err != nil {
		return s.recordReload(fmt.Errorf("breeze: TLS client CA file: %w", err))
	}
	stamp := fileStamp{size: sz, modTime: mt}
	if !force && stamp == s.caStamp {
		return nil
	}
	pem, err := os.ReadFile(s.cfg.ClientCAFile)
	if err != nil {
		return s.recordReload(fmt.Errorf("breeze: TLS client CA file: %w", err))
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return s.recordReload(errors.New("breeze: TLS client CA file holds no certificate; keeping the current pool"))
	}
	d := s.base.Clone()
	d.GetConfigForClient = nil
	d.ClientCAs = pool
	s.ticketMu.Lock()
	if len(s.ticketKeys) > 0 {
		d.SetSessionTicketKeys(s.ticketKeys)
	}
	s.derived.Store(d)
	s.ticketMu.Unlock()
	s.caStamp = stamp
	s.reloads.Add(1)
	return s.recordReload(nil)
}

func (s *tlsSettings) recordReload(err error) error {
	s.lastReload.Store(time.Now().UnixNano())
	if err != nil {
		msg := err.Error()
		s.reloadErr.Store(&msg)
		return err
	}
	s.reloadErr.Store(nil)
	return nil
}

// reload re-reads the certificate and CA files that changed (all of them when
// force), keeping what is in service on failure.
func (s *tlsSettings) reload(force bool) error {
	var errs []error
	if s.cfg.CertFile != "" {
		if err := s.loadCertFiles(force); err != nil {
			errs = append(errs, err)
		}
	}
	if s.cfg.ClientCAFile != "" {
		if err := s.loadClientCAs(force); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// rotateTicketKeys introduces a new ticket key (or fetches the fleet's) when the
// rotation interval has passed, keeping SessionTicketKeep previous keys.
func (s *tlsSettings) rotateTicketKeys(now time.Time, force bool) error {
	if s.cfg.SessionTicketsDisabled {
		return nil
	}
	if !force && now.UnixNano()-s.lastTicketRot.Load() < int64(s.cfg.SessionTicketRotation) {
		return nil
	}
	s.ticketMu.Lock()
	defer s.ticketMu.Unlock()
	var keys [][32]byte
	if s.cfg.SessionTicketKeys != nil {
		k, err := s.cfg.SessionTicketKeys()
		if err != nil || len(k) == 0 {
			if err == nil {
				err = errors.New("no keys")
			}
			s.lastTicketRot.Store(now.UnixNano())
			return fmt.Errorf("breeze: TLS session ticket keys: %w", err)
		}
		keys = append([][32]byte(nil), k...)
	} else {
		var k [32]byte
		if _, err := rand.Read(k[:]); err != nil {
			return err
		}
		keys = append([][32]byte{k}, s.ticketKeys...)
		if len(keys) > s.cfg.SessionTicketKeep+1 {
			keys = keys[:s.cfg.SessionTicketKeep+1]
		}
	}
	s.ticketKeys = keys
	s.base.SetSessionTicketKeys(keys)
	if d := s.derived.Load(); d != nil {
		d.SetSessionTicketKeys(keys)
	}
	s.lastTicketRot.Store(now.UnixNano())
	return nil
}

// tick runs the periodic work: file reloads and ticket rotation. Called from the
// TLS handler's OnTick, off the event loops.
func (s *tlsSettings) tick(now time.Time) {
	if s.cfg.ReloadInterval > 0 && (s.cfg.CertFile != "" || s.cfg.ClientCAFile != "") &&
		now.UnixNano()-s.lastReload.Load() >= int64(s.cfg.ReloadInterval) {
		_ = s.reload(false)
	}
	_ = s.rotateTicketKeys(now, false)
}
