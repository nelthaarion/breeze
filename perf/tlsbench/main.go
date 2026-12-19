// Command tlsbench compares, on one machine and over real sockets, a Breeze server
// speaking plaintext, the same server with native TLS (Breeze.SetTLS), and the
// plaintext server behind a separate TLS-terminating proxy process ("edge", a
// stunnel-style crypto/tls proxy). See README.md in this directory.
//
//	tlsbench ab  -scenario keepalive -rounds 10 -out results/   # A/B/C runs
//	tlsbench mem -conns 2000 -out results/                       # memory per connection
//	tlsbench server|proxy ...                                     # started by ab and mem
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	breeze "github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/gnetcfg"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: tlsbench ab|mem|server|proxy [flags]")
		os.Exit(2)
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "server":
		runServer(args)
	case "proxy":
		runProxy(args)
	case "ab":
		runAB(args)
	case "mem":
		runMem(args)
	default:
		fmt.Fprintln(os.Stderr, "unknown command", os.Args[1])
		os.Exit(2)
	}
}

// aeadSuites is the TLS 1.2 list Breeze uses by default, given to the edge proxy too
// so that both terminate with the same parameters.
var aeadSuites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
}

func runServer(args []string) {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	port := fs.Int("port", 0, "listen port on 127.0.0.1")
	native := fs.Bool("tls", false, "serve native TLS")
	certFile := fs.String("cert", "", "certificate PEM (with -tls)")
	keyFile := fs.String("key", "", "key PEM (with -tls)")
	procs := fs.Int("procs", 4, "GOMAXPROCS, event loops and workers")
	_ = fs.Parse(args)
	runtime.GOMAXPROCS(*procs)

	router := breeze.NewRouter()
	bulk := bytes.Repeat([]byte("x"), 64<<10)
	router.Handle(breeze.GET, "/hello", func(c *breeze.Context) error { return c.WriteString("hello, world") })
	router.Handle(breeze.GET, "/bulk", func(c *breeze.Context) error { return c.HTML(bulk) })
	router.Handle(breeze.GET, "/tlsinfo", func(c *breeze.Context) error {
		st := c.TLS()
		if st == nil {
			return c.WriteString("plaintext")
		}
		return c.WriteString(fmt.Sprintf("%s %s %s alpn=%s", tls.VersionName(st.Version),
			tls.CipherSuiteName(st.CipherSuite), st.CurveID, st.NegotiatedProtocol))
	})
	router.Handle(breeze.GET, "/_stats", func(c *breeze.Context) error {
		if c.Query("gc") == "1" {
			runtime.GC()
			debug.FreeOSMemory()
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return c.WriteString(fmt.Sprintf(`{"heap_inuse":%d,"heap_alloc":%d,"stack_inuse":%d,"sys":%d,"goroutines":%d}`,
			ms.HeapInuse, ms.HeapAlloc, ms.StackInuse, ms.Sys, runtime.NumGoroutine()))
	})

	// /browser: a page that reports the TLS parameters a browser negotiated over HTTPS,
	// then round-trips a message over WSS to /ws — for a headless-browser check.
	router.Handle(breeze.GET, "/browser", func(c *breeze.Context) error { return c.HTML([]byte(browserPage)) })

	app := breeze.New(router, breeze.NewEventLoopWorkerPool(*procs))
	app.SetEngineConfig(gnetcfg.Config{EventLoops: *procs})
	app.WebSocket("/ws", wsEcho{})
	if *native {
		err := app.SetTLS(breeze.TLSConfig{
			CertFile: *certFile, KeyFile: *keyFile,
			// One client IP drives the whole load: the default 50 handshakes/s per IP
			// would measure the limiter, not TLS.
			HandshakeRatePerIP: breeze.TLSHandshakeRate{Rate: -1},
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "SetTLS:", err)
			os.Exit(1)
		}
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-term
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.Stop(ctx)
	}()
	if err := app.RunOn("127.0.0.1", *port, true); err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		os.Exit(1)
	}
}

// runProxy is the edge: it terminates TLS and relays the plaintext to a backend over
// a new TCP connection per client connection, as stunnel or a TCP-mode load balancer
// does. It is crypto/tls with the parameters Breeze uses.
func runProxy(args []string) {
	fs := flag.NewFlagSet("proxy", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:0", "listen address")
	backend := fs.String("backend", "", "plaintext backend address")
	certFile := fs.String("cert", "", "certificate PEM")
	keyFile := fs.String("key", "", "key PEM")
	procs := fs.Int("procs", 4, "GOMAXPROCS")
	_ = fs.Parse(args)
	runtime.GOMAXPROCS(*procs)
	pair, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "proxy:", err)
		os.Exit(1)
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12,
		CipherSuites: aeadSuites, NextProtos: []string{"http/1.1"}, DynamicRecordSizingDisabled: true,
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "proxy:", err)
		os.Exit(1)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go relay(tls.Server(c, cfg), *backend)
	}
}

func relay(client *tls.Conn, backend string) {
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if err := client.Handshake(); err != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})
	b, err := net.Dial("tcp", backend)
	if err != nil {
		return
	}
	defer b.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(b, client)
		_ = b.(*net.TCPConn).CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(client, b)
	_ = client.CloseWrite()
	<-done
}

type wsEcho struct{}

func (wsEcho) OnConnect(*breeze.WSConn) {}
func (wsEcho) OnMessage(c *breeze.WSConn, op byte, payload []byte) {
	_ = c.Send(op, payload)
}
func (wsEcho) OnClose(*breeze.WSConn, uint16, string) {}

const browserPage = `<!doctype html><html><head><title>pending</title></head><body><pre id="out">pending</pre>
<script>
const out = document.getElementById("out");
fetch("/tlsinfo").then(r => r.text()).then(t => {
  out.textContent = "https: " + t;
  const ws = new WebSocket("wss://" + location.host + "/ws");
  ws.onopen = () => ws.send("ping over wss");
  ws.onmessage = e => { out.textContent += "\nwss echo: " + e.data; document.title = "done"; ws.close(); };
  ws.onerror = () => { out.textContent += "\nwss error"; };
}).catch(e => { out.textContent = "https error: " + e; });
</script></body></html>`
