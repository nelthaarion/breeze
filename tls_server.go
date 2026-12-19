package breeze

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2/diag"
	"github.com/nelthaarion/gnetplus/v2"
)

// tls_server.go — how the HTTP server (Breeze) and the TCP host (TCPServer) turn on
// native TLS, and what a handler can learn about the TLS connection it is serving.

// tlsFields is the TLS part of Breeze, embedded like the other field groups.
type tlsFields struct {
	tlsSettings atomic.Pointer[tlsSettings]
	tlsHandler  atomic.Pointer[tlsHandler]
}

// SetTLS turns on native TLS for the HTTP server; call it before Run. Every listener
// Run opens then speaks TLS (HTTPS, and WSS for WebSocket routes). The configuration
// is validated here — a missing or expired certificate, an impossible version range —
// so a bad one fails at startup.
//
//	app.SetTLS(breeze.TLSConfig{CertFile: "fullchain.pem", KeyFile: "privkey.pem"})
//	app.Run(443, true)
func (s *Breeze) SetTLS(cfg TLSConfig) error {
	st, err := newTLSSettings(cfg, true)
	if err != nil {
		return err
	}
	s.tlsSettings.Store(st)
	registerTLSProbe("tls", func() *tlsHandler { return s.tlsHandler.Load() }, st)
	return nil
}

// ReloadTLSCertificates re-reads CertFile/KeyFile and ClientCAFile now (for a SIGHUP
// handler, or after a renewal). On error the certificates in service are kept.
func (s *Breeze) ReloadTLSCertificates() error {
	st := s.tlsSettings.Load()
	if st == nil {
		return errors.New("breeze: TLS is not configured")
	}
	return st.reload(true)
}

// TLSStats reports the server's TLS counters; ok is false without TLS.
func (s *Breeze) TLSStats() (TLSStats, bool) {
	if h := s.tlsHandler.Load(); h != nil {
		return h.snapshot(), true
	}
	return TLSStats{}, false
}

// handlerForRun wraps s in the TLS layer when TLS is configured.
func (s *Breeze) handlerForRun() gnetplus.EventHandler {
	st := s.tlsSettings.Load()
	if st == nil {
		return s
	}
	h := newTLSHandler(s, st, s.tlsPrefix())
	s.tlsHandler.Store(h)
	return h
}

// tlsPrefix passes a PROXY protocol header through the TLS layer when connection
// protection expects one: it precedes the ClientHello on the wire.
func (s *Breeze) tlsPrefix() tlsPrefixFunc {
	p := s.protection.Load()
	if p == nil || !p.cfg.ProxyProtocol.Enabled {
		return nil
	}
	return proxyPrefix
}

func proxyPrefix(b []byte) (int, netip.Addr, error) {
	hdr, n, err := parseProxyProtocol(b)
	if err != nil || n == 0 {
		return 0, netip.Addr{}, err
	}
	if !hdr.local && hdr.source.IsValid() {
		return n, hdr.source.Addr(), nil
	}
	return n, netip.Addr{}, nil
}

// TLS returns the TLS state of the request's connection, or nil when the connection
// is not TLS. The value is shared and must not be modified. For mutual TLS,
// PeerCertificates[0] is the verified client certificate.
func (ctx *Context) TLS() *tls.ConnectionState {
	if ctx == nil || ctx.Conn == nil {
		return nil
	}
	if t, ok := ctx.Conn.(interface{ tlsState() *tls.ConnectionState }); ok {
		return t.tlsState()
	}
	return nil
}

// registerTLSProbe publishes the "tls" diagnostic probe for a server.
func registerTLSProbe(name string, handler func() *tlsHandler, st *tlsSettings) {
	diag.Register(name, func() diag.Report {
		h := handler()
		detail := map[string]any{
			"min_version":               tlsVersionName(st.cfg.MinVersion),
			"max_version":               tlsVersionName(st.cfg.MaxVersion),
			"alpn":                      st.cfg.NextProtos,
			"client_auth":               [...]string{"none", "optional", "required"}[st.cfg.ClientAuth],
			"session_tickets":           !st.cfg.SessionTicketsDisabled,
			"ticket_rotation":           st.cfg.SessionTicketRotation.String(),
			"handshake_timeout":         st.cfg.HandshakeTimeout.String(),
			"client_hello_timeout":      st.cfg.ClientHelloTimeout.String(),
			"max_concurrent_handshakes": st.cfg.MaxConcurrentHandshakes,
			"handshake_cpu":             st.cfg.HandshakeCPU,
		}
		if h == nil {
			return diag.OK("configured; server not started", detail)
		}
		s := h.snapshot()
		detail["accepted"], detail["active"], detail["handshakes"] = s.Accepted, s.Active, s.Handshakes
		detail["handshake_failures"], detail["resumed"] = s.Failures, s.Resumed
		detail["tls13"], detail["tls12"], detail["mtls_peers"] = s.TLS13, s.TLS12, s.MTLS
		detail["avg_handshake"] = s.AvgHandshake.String()
		detail["handshakes_in_progress"] = s.HandshakesInProgress
		detail["refused_rate"], detail["refused_concurrency"] = s.RefusedRate, s.RefusedConcurrency
		detail["hello_timeouts"], detail["plain_http"], detail["not_tls"], detail["oversize"] = s.HelloTimeouts, s.PlainHTTP, s.NotTLS, s.Oversize
		detail["close_notify_sent"], detail["close_notify_received"] = s.CloseNotifySent, s.CloseNotifyReceived
		detail["budget_exceeded"], detail["certificate_reloads"] = s.BudgetExceeded, s.CertificateReloads
		var notes []string
		degraded := false
		if !s.CertificateNotAfter.IsZero() {
			detail["certificate_not_after"] = s.CertificateNotAfter
			if left := time.Until(s.CertificateNotAfter); left < 14*24*time.Hour {
				degraded = true
				notes = append(notes, fmt.Sprintf("The certificate expires in %s.", left.Round(time.Hour)))
			}
		}
		if s.LastReloadError != "" {
			degraded = true
			detail["last_reload_error"] = s.LastReloadError
			notes = append(notes, "The last certificate reload failed; the previous certificate is still in service.")
		}
		summary := fmt.Sprintf("%d active, %d handshakes (%d resumed), %d failed", s.Active, s.Handshakes, s.Resumed, s.Failures)
		if degraded {
			return diag.Degraded(summary, detail).WithNotes(notes...)
		}
		return diag.OK(summary, detail).WithNotes(notes...)
	})
}

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS12:
		return "TLS1.2"
	case tls.VersionTLS13:
		return "TLS1.3"
	}
	return fmt.Sprintf("0x%04x", v)
}
