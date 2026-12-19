package main

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/bits"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// runMem measures what a connection costs the server while it sits idle, in three
// states: established (handshake done, one request served), connected but silent
// (no byte sent yet), and — for native TLS — stalled after its ClientHello (the
// server's handshake goroutine is waiting for a Finished that never comes).
//
// Go heap and stacks come from the server's own runtime.MemStats after a forced GC
// (GET /_stats?gc=1); private bytes and working set from the OS, summed over the
// processes of a mode (proxy and backend for edge).
func runMem(args []string) {
	fs := flag.NewFlagSet("mem", flag.ExitOnError)
	conns := fs.Int("conns", 2000, "connections per state")
	modeList := fs.String("modes", "plain,native,edge", "comma-separated: plain, native, edge")
	certKind := fs.String("cert", "ecdsa", "ecdsa | rsa | ed25519")
	serverMask := fs.Uint64("server-cpus", 0xF0, "affinity mask of the server processes")
	clientMask := fs.Uint64("client-cpus", 0xF00, "affinity mask of this process")
	procs := fs.Int("procs", 4, "GOMAXPROCS of each server process")
	outDir := fs.String("out", "results", "output directory")
	_ = fs.Parse(args)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		panic(err)
	}
	tmp, err := os.MkdirTemp("", "tlsbench")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)
	pki, err := writePKI(tmp, *certKind)
	if err != nil {
		panic(err)
	}
	if err := selfProc().setAffinity(*clientMask); err != nil {
		panic(err)
	}
	runtime.GOMAXPROCS(bits.OnesCount64(*clientMask))
	cfg := &tls.Config{RootCAs: pki.pool, ServerName: "localhost", NextProtos: []string{"http/1.1"}}
	hello := captureHello(cfg)

	out, err := os.Create(filepath.Join(*outDir, fmt.Sprintf("mem_%s.txt", *certKind)))
	if err != nil {
		panic(err)
	}
	defer out.Close()
	report := func(format string, a ...any) {
		fmt.Printf(format, a...)
		fmt.Fprintf(out, format, a...)
	}
	report("connections per state: %d; deltas per connection against the same server with none open\n", *conns)
	report("%-7s %-22s %12s %12s %12s %12s %12s\n", "mode", "state", "heap B", "stack B", "goroutines", "private B", "working B")

	for _, mode := range strings.Split(*modeList, ",") {
		t, err := startTarget(mode, pki, *serverMask, *procs)
		if err != nil {
			panic(err)
		}
		measure := func(state string, open func() []net.Conn) {
			before := sampleServer(t, cfg)
			held := open()
			time.Sleep(1500 * time.Millisecond)
			after := sampleServer(t, cfg)
			n := float64(len(held))
			report("%-7s %-22s %12.0f %12.0f %12.2f %12.0f %12.0f\n", mode, state,
				float64(after.HeapInuse-before.HeapInuse)/n, float64(after.StackInuse-before.StackInuse)/n,
				float64(after.Goroutines-before.Goroutines)/n,
				(float64(after.os.private)-float64(before.os.private))/n,
				(float64(after.os.workingSet)-float64(before.os.workingSet))/n)
			for _, c := range held {
				closeHard(c)
			}
			time.Sleep(2 * time.Second)
		}
		measure("established, idle", func() []net.Conn { return openEstablished(t, cfg, *conns) })
		measure("connected, no bytes", func() []net.Conn { return openRaw(t, *conns, nil) })
		if mode != "plain" {
			measure("stalled after hello", func() []net.Conn { return openRaw(t, *conns, hello) })
		}
		t.stop()
	}
}

type serverSample struct {
	HeapInuse  int64 `json:"heap_inuse"`
	HeapAlloc  int64 `json:"heap_alloc"`
	StackInuse int64 `json:"stack_inuse"`
	Sys        int64 `json:"sys"`
	Goroutines int64 `json:"goroutines"`
	os         memSample
}

func sampleServer(t *target, cfg *tls.Config) serverSample {
	c, err := dialTarget(t, cfg)
	if err != nil {
		panic(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "GET /_stats?gc=1 HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
		panic(err)
	}
	br := bufio.NewReader(c)
	var body []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			panic(err)
		}
		if line == "\r\n" {
			break
		}
	}
	body, _ = io.ReadAll(br)
	var s serverSample
	if err := json.Unmarshal(body, &s); err != nil {
		panic(fmt.Errorf("stats %q: %w", body, err))
	}
	time.Sleep(200 * time.Millisecond)
	s.os = t.mem()
	return s
}

func openEstablished(t *target, cfg *tls.Config, n int) []net.Conn {
	buf := make([]byte, 64<<10)
	conns := make([]net.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := dialTarget(t, cfg)
		if err != nil {
			panic(err)
		}
		if _, err := io.WriteString(c, "GET /hello HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			panic(err)
		}
		if err := readResponse(bufio.NewReaderSize(c, 4096), buf); err != nil {
			panic(err)
		}
		conns = append(conns, c)
	}
	return conns
}

func openRaw(t *target, n int, first []byte) []net.Conn {
	conns := make([]net.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := net.DialTimeout("tcp", t.addr, 5*time.Second)
		if err != nil {
			panic(err)
		}
		if len(first) > 0 {
			if _, err := c.Write(first); err != nil {
				panic(err)
			}
		}
		conns = append(conns, c)
	}
	return conns
}

// captureHello returns the first flight of a crypto/tls client.
func captureHello(cfg *tls.Config) []byte {
	cli, srv := net.Pipe()
	go func() {
		_ = tls.Client(cli, cfg.Clone()).Handshake()
	}()
	buf := make([]byte, 64<<10)
	_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := srv.Read(buf)
	if err != nil {
		panic(err)
	}
	_ = srv.Close()
	_ = cli.Close()
	return append([]byte(nil), buf[:n]...)
}
