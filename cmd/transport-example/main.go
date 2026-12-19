// Command transport-example runs one Breeze process with HTTP, UDP and a raw
// framed TCP listener. It demonstrates each transport's public serving API and
// their shared graceful shutdown lifecycle.
//
//	go run ./cmd/transport-example
//
// The defaults bind loopback only. SIGINT and SIGTERM run app.Stop, which stops
// attached UDP and TCP listeners before draining HTTP.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/gnetcfg"
)

type options struct {
	httpAddress     string
	udpAddress      string
	tcpAddress      string
	eventLoops      int
	udpMaxDatagram  int
	udpRate         float64
	udpBurst        int
	tcpMaxFrame     int
	tcpBlocking     bool
	shutdownTimeout time.Duration
}

func main() {
	opts := parseFlags()
	if err := run(context.Background(), opts); err != nil {
		log.Fatal(err)
	}
}

func parseFlags() options {
	opts := options{}
	flag.StringVar(&opts.httpAddress, "http", "127.0.0.1:3000", "HTTP listen address")
	flag.StringVar(&opts.udpAddress, "udp", "127.0.0.1:9001", "UDP listen address")
	flag.StringVar(&opts.tcpAddress, "tcp", "127.0.0.1:9002", "raw TCP listen address")
	flag.IntVar(&opts.eventLoops, "loops", 2, "event loops per listener; 0 uses GOMAXPROCS for HTTP workers")
	flag.IntVar(&opts.udpMaxDatagram, "udp-max", 1452, "maximum accepted UDP payload size")
	flag.Float64Var(&opts.udpRate, "udp-rate", 0, "optional UDP token-bucket rate per source; 0 disables it")
	flag.IntVar(&opts.udpBurst, "udp-burst", 1, "UDP token-bucket burst; defaults to 1 when rate is set")
	flag.IntVar(&opts.tcpMaxFrame, "tcp-max-frame", 1<<20, "maximum raw TCP frame payload size")
	flag.BoolVar(&opts.tcpBlocking, "tcp-blocking", false, "run TCP OnFrame on workers instead of its event loop")
	flag.DurationVar(&opts.shutdownTimeout, "shutdown-timeout", 10*time.Second, "graceful shutdown budget")
	flag.Parse()
	return opts
}

func run(parent context.Context, opts options) error {
	ctx, stopSignals := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	workers := opts.eventLoops
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	pool := breeze.NewEventLoopWorkerPool(workers)

	router := breeze.NewRouter()
	router.Handle(breeze.GET, "/", func(c *breeze.Context) error {
		return c.WriteString("Breeze transport example: GET /healthz, UDP echo, framed TCP echo\n")
	})
	router.Handle(breeze.GET, "/healthz", func(c *breeze.Context) error {
		c.Status(200)
		return c.WriteString("ok\n")
	})

	app := breeze.New(router, pool)
	app.SetEngineConfig(gnetcfg.Config{EventLoops: opts.eventLoops, TickInterval: time.Second})

	httpHost, httpPortText, err := net.SplitHostPort(opts.httpAddress)
	if err != nil {
		return fmt.Errorf("invalid HTTP address: %w", err)
	}
	httpPort, err := strconv.Atoi(httpPortText)
	if err != nil || httpPort < 1 || httpPort > 65535 {
		return fmt.Errorf("invalid HTTP port in %q", opts.httpAddress)
	}

	udpConfig := breeze.UDPConfig{
		Addresses:       []string{opts.udpAddress},
		EventLoops:      opts.eventLoops,
		ReusePort:       true,
		MaxDatagramSize: opts.udpMaxDatagram,
	}
	if opts.udpRate > 0 {
		burst := opts.udpBurst
		if burst <= 0 {
			burst = 1
		}
		limiter, err := breeze.NewSourceTokenBucket(opts.udpRate, burst)
		if err != nil {
			return err
		}
		udpConfig.SourceLimiter = limiter
	}
	udp, err := breeze.NewUDPServer(udpConfig, breeze.DatagramHandlerFunc(
		func(src netip.AddrPort, payload []byte, reply breeze.UDPSender) {
			// Payload is valid only during this callback. Sending it before
			// returning is the simplest safe use; copy it before deferring work.
			if err := reply.SendTo(src, payload); err != nil {
				log.Printf("UDP reply to %s: %v", src, err)
			}
		},
	))
	if err != nil {
		return err
	}

	framer, err := breeze.NewLengthPrefixFramer(binary.BigEndian, 2)
	if err != nil {
		return err
	}
	tcp, err := breeze.NewTCPServer(breeze.TCPConfig{
		Addresses:        []string{opts.tcpAddress},
		EventLoops:       opts.eventLoops,
		ReusePort:        opts.eventLoops > 1,
		MaxFrameSize:     opts.tcpMaxFrame,
		MaxPendingBytes:  8 << 20,
		IdleTimeout:      2 * time.Minute,
		HandshakeTimeout: 30 * time.Second,
		TickInterval:     time.Second,
	}, framer, echoProtocol{})
	if err != nil {
		return err
	}
	if opts.tcpBlocking {
		tcp.SetPool(pool)
		tcp.SetInlineExecution(false)
	}

	app.AttachTransport(udp)
	app.AttachTransport(tcp)
	printInstructions(opts)

	udpResults := make(chan error, 1)
	tcpResults := make(chan error, 1)
	httpResults := make(chan error, 1)
	var listeners sync.WaitGroup
	listeners.Add(2)
	go func() {
		defer listeners.Done()
		udpResults <- udp.Run()
	}()
	go func() {
		defer listeners.Done()
		tcpResults <- tcp.Run()
	}()
	go func() {
		httpResults <- app.RunOn(httpHost, httpPort, true)
	}()

	var startupErr error
	select {
	case <-ctx.Done():
	case err := <-udpResults:
		startupErr = fmt.Errorf("UDP listener: %w", err)
		stopSignals()
	case err := <-tcpResults:
		startupErr = fmt.Errorf("TCP listener: %w", err)
		stopSignals()
	case err := <-httpResults:
		if err != nil {
			startupErr = fmt.Errorf("HTTP listener: %w", err)
		}
		stopSignals()
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), opts.shutdownTimeout)
	defer cancelShutdown()
	stopErr := app.Stop(shutdownCtx)
	listeners.Wait()
	pool.Shutdown(shutdownCtx)

	// A listener that failed first remains in its buffered result channel.
	// Reading it here is only cleanup; startupErr already carries the cause.
	select {
	case <-udpResults:
	default:
	}
	select {
	case <-tcpResults:
	default:
	}
	select {
	case <-httpResults:
	default:
	}
	return errors.Join(startupErr, stopErr)
}

type echoProtocol struct{}

func (echoProtocol) OnOpen(conn *breeze.TCPConn) error {
	log.Printf("TCP open: peer=%s client=%s", conn.PeerAddr(), conn.ClientAddr())
	return nil
}

func (echoProtocol) OnFrame(conn *breeze.TCPConn, frame []byte) error {
	response, err := breeze.AppendLengthPrefix(nil, frame, binary.BigEndian, 2)
	if err != nil {
		return err
	}
	// response is freshly allocated above and is not used afterwards, so
	// ownership can be transferred instead of copied again by Send.
	return conn.SendOwned(response)
}

func (echoProtocol) OnClose(conn *breeze.TCPConn, cause error) {
	log.Printf("TCP close: client=%s cause=%v", conn.ClientAddr(), cause)
}

func printInstructions(opts options) {
	log.Printf("HTTP listening on http://%s/healthz", opts.httpAddress)
	log.Printf("UDP echo listening on %s (max datagram=%d)", opts.udpAddress, opts.udpMaxDatagram)
	log.Printf("TCP framed echo listening on %s (max frame=%d, blocking=%t)", opts.tcpAddress, opts.tcpMaxFrame, opts.tcpBlocking)
	udpHost, udpPort, udpErr := net.SplitHostPort(opts.udpAddress)
	tcpHost, tcpPort, tcpErr := net.SplitHostPort(opts.tcpAddress)
	if udpErr == nil {
		log.Printf("UDP example: printf hello | nc -u -w1 %s %s", udpHost, udpPort)
	}
	if tcpErr == nil {
		log.Printf(`TCP example: printf '\x00\x05hello' | nc -N %s %s`, tcpHost, tcpPort)
	}
}
