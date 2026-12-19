package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"math/bits"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cpuSample struct {
	user, kernel time.Duration
	cycles       uint64
}

func (a cpuSample) sub(b cpuSample) cpuSample {
	return cpuSample{a.user - b.user, a.kernel - b.kernel, a.cycles - b.cycles}
}

func (a cpuSample) add(b cpuSample) cpuSample {
	return cpuSample{a.user + b.user, a.kernel + b.kernel, a.cycles + b.cycles}
}

type memSample struct{ workingSet, private uint64 }

// --- processes ---

type proc struct {
	cmd  *exec.Cmd
	h    procHandle
	name string
}

func startProc(name string, mask uint64, args ...string) (*proc, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	h, err := openProc(cmd.Process.Pid)
	if err == nil && mask != 0 {
		err = h.setAffinity(mask)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &proc{cmd: cmd, h: h, name: name}, nil
}

func (p *proc) stop() {
	_ = p.cmd.Process.Kill()
	_, _ = p.cmd.Process.Wait()
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitPort(addr string) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = c.Close()
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%s never listened", addr)
}

// target is one way of serving: plain, native (Breeze TLS) or edge (proxy + plain).
type target struct {
	mode  string
	addr  string
	tls   bool
	procs []*proc
	stats *proc // the Breeze process, for /_stats
}

func (t *target) cpu() cpuSample {
	var total cpuSample
	for _, p := range t.procs {
		s, err := p.h.cpu()
		if err != nil {
			panic(err)
		}
		total = total.add(s)
	}
	return total
}

func (t *target) mem() memSample {
	var total memSample
	for _, p := range t.procs {
		m, err := p.h.mem()
		if err != nil {
			panic(err)
		}
		total.workingSet += m.workingSet
		total.private += m.private
	}
	return total
}

func (t *target) stop() {
	for _, p := range t.procs {
		p.stop()
	}
}

func startTarget(mode string, pki *pkiFiles, mask uint64, procs int) (*target, error) {
	n := strconv.Itoa(procs)
	t := &target{mode: mode}
	switch mode {
	case "plain", "native":
		port := strconv.Itoa(freePort())
		args := []string{"server", "-port", port, "-procs", n}
		if mode == "native" {
			args = append(args, "-tls", "-cert", pki.cert, "-key", pki.key)
			t.tls = true
		}
		p, err := startProc(mode, mask, args...)
		if err != nil {
			return nil, err
		}
		t.procs, t.stats, t.addr = []*proc{p}, p, "127.0.0.1:"+port
	case "edge":
		backend := "127.0.0.1:" + strconv.Itoa(freePort())
		front := "127.0.0.1:" + strconv.Itoa(freePort())
		b, err := startProc("edge-backend", mask, "server", "-port", strings.Split(backend, ":")[1], "-procs", n)
		if err != nil {
			return nil, err
		}
		p, err := startProc("edge-proxy", mask, "proxy", "-listen", front, "-backend", backend, "-cert", pki.cert,
			"-key", pki.key, "-procs", n)
		if err != nil {
			b.stop()
			return nil, err
		}
		t.procs, t.stats, t.addr, t.tls = []*proc{p, b}, b, front, true
		if err := waitPort(backend); err != nil {
			t.stop()
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown mode %q", mode)
	}
	if err := waitPort(t.addr); err != nil {
		t.stop()
		return nil, err
	}
	return t, nil
}

// --- certificates ---

type pkiFiles struct {
	cert, key string
	pool      *x509.CertPool
}

func writePKI(dir, kind string) (*pkiFiles, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tlsbench CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, _ := x509.ParseCertificate(caDER)
	var pub, priv any
	switch kind {
	case "rsa":
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		pub, priv = &k.PublicKey, k
	case "ed25519":
		pk, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		pub, priv = pk, k
	case "ecdsa":
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		pub, priv = &k.PublicKey, k
	default:
		return nil, fmt.Errorf("unknown certificate kind %q", kind)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(47 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, pub, caKey)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	f := &pkiFiles{cert: filepath.Join(dir, "cert.pem"), key: filepath.Join(dir, "key.pem"), pool: x509.NewCertPool()}
	f.pool.AddCert(caCert)
	if err := os.WriteFile(f.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(f.key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, err
	}
	return f, nil
}

// --- latency histogram: 32 sub-buckets per power of two, ~3% resolution ---

type histogram struct{ counts [1280]uint64 }

func bucketOf(v int64) int {
	if v < 64 {
		if v < 0 {
			return 0
		}
		return int(v)
	}
	exp := bits.Len64(uint64(v)) - 6
	return 64 + (exp-1)*32 + int(v>>exp) - 32
}

func bucketValue(i int) int64 {
	if i < 64 {
		return int64(i)
	}
	exp := (i-64)/32 + 1
	mant := int64((i-64)%32 + 32)
	return (mant<<exp + (mant+1)<<exp) / 2
}

func (h *histogram) record(v int64) {
	i := bucketOf(v)
	if i >= len(h.counts) {
		i = len(h.counts) - 1
	}
	h.counts[i]++
}

func (h *histogram) merge(o *histogram) {
	for i, c := range o.counts {
		h.counts[i] += c
	}
}

func (h *histogram) quantile(q float64) time.Duration {
	var total uint64
	for _, c := range h.counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	want := uint64(q*float64(total) + 0.5)
	if want == 0 {
		want = 1
	}
	var cum uint64
	for i, c := range h.counts {
		cum += c
		if cum >= want {
			return time.Duration(bucketValue(i))
		}
	}
	return 0
}

// --- load ---

type scenario struct {
	name    string
	path    string
	newConn bool // one connection (and handshake) per request
	resume  bool // TLS session resumption from a per-worker cache
}

var scenarios = map[string]scenario{
	"keepalive": {name: "keepalive", path: "/hello"},
	"bulk":      {name: "bulk", path: "/bulk"},
	"handshake": {name: "handshake", path: "/hello", newConn: true},
	"resume":    {name: "resume", path: "/hello", newConn: true, resume: true},
}

type worker struct {
	hist     histogram
	requests uint64
	errors   uint64
	lastErr  error
	buf      []byte
}

func dialTarget(t *target, cfg *tls.Config) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", t.addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if !t.tls {
		return c, nil
	}
	tc := tls.Client(c, cfg)
	_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tc.Handshake(); err != nil {
		_ = c.Close()
		return nil, err
	}
	_ = tc.SetDeadline(time.Time{})
	return tc, nil
}

// closeHard closes without close_notify and with an RST, so tens of thousands of
// short connections do not exhaust the ephemeral ports in TIME_WAIT.
func closeHard(c net.Conn) {
	raw := c
	if tc, ok := c.(*tls.Conn); ok {
		raw = tc.NetConn()
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = raw.Close()
}

func readResponse(br *bufio.Reader, buf []byte) error {
	line, err := br.ReadSlice('\n')
	if err != nil {
		return err
	}
	if len(line) < 12 || string(line[9:12]) != "200" {
		return fmt.Errorf("status line %q", line)
	}
	length := -1
	for {
		line, err = br.ReadSlice('\n')
		if err != nil {
			return err
		}
		if len(line) <= 2 {
			break
		}
		if len(line) > 15 && strings.EqualFold(string(line[:15]), "content-length:") {
			length, err = strconv.Atoi(strings.TrimSpace(string(line[15:])))
			if err != nil {
				return err
			}
		}
	}
	if length < 0 {
		return errors.New("response without Content-Length")
	}
	for length > 0 {
		n := min(length, len(buf))
		if _, err := io.ReadFull(br, buf[:n]); err != nil {
			return err
		}
		length -= n
	}
	return nil
}

func (w *worker) fail(err error) {
	w.errors++
	w.lastErr = err
}

func (w *worker) run(t *target, sc scenario, base *tls.Config, phase *atomic.Int32) {
	w.buf = make([]byte, 128<<10)
	cfg := base.Clone()
	if sc.resume {
		cfg.ClientSessionCache = tls.NewLRUClientSessionCache(1)
	}
	keep := []byte("GET " + sc.path + " HTTP/1.1\r\nHost: localhost\r\n\r\n")
	once := []byte("GET " + sc.path + " HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
	var conn net.Conn
	var br *bufio.Reader
	for phase.Load() < 2 {
		start := nanotime()
		if conn == nil {
			c, err := dialTarget(t, cfg)
			if err != nil {
				w.fail(err)
				time.Sleep(time.Millisecond)
				continue
			}
			conn, br = c, bufio.NewReaderSize(c, 32<<10)
		}
		req := keep
		if sc.newConn {
			req = once
		}
		_, err := conn.Write(req)
		if err == nil {
			err = readResponse(br, w.buf)
		}
		if err != nil {
			w.fail(err)
			closeHard(conn)
			conn = nil
			continue
		}
		if sc.newConn {
			closeHard(conn)
			conn = nil
		}
		if phase.Load() == 1 {
			w.hist.record(nanotime() - start)
			w.requests++
		}
	}
	if conn != nil {
		_ = conn.Close()
	}
}

type result struct {
	requests, errors uint64
	elapsed          time.Duration
	hist             histogram
	server, client   cpuSample
	lastErr          error
}

func runOnce(t *target, sc scenario, cfg *tls.Config, conns int, warmup, dur time.Duration) result {
	var phase atomic.Int32
	workers := make([]*worker, conns)
	var wg sync.WaitGroup
	for i := range workers {
		w := &worker{}
		workers[i] = w
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.run(t, sc, cfg, &phase)
		}()
	}
	time.Sleep(warmup)
	srv0, cli0 := t.cpu(), mustCPU(selfProc())
	t0 := nanotime()
	phase.Store(1)
	time.Sleep(dur)
	phase.Store(2)
	t1 := nanotime()
	srv1, cli1 := t.cpu(), mustCPU(selfProc())
	wg.Wait()
	r := result{elapsed: time.Duration(t1 - t0), server: srv1.sub(srv0), client: cli1.sub(cli0)}
	for _, w := range workers {
		r.requests += w.requests
		r.errors += w.errors
		r.hist.merge(&w.hist)
		if w.lastErr != nil {
			r.lastErr = w.lastErr
		}
	}
	return r
}

func mustCPU(p procHandle) cpuSample {
	s, err := p.cpu()
	if err != nil {
		panic(err)
	}
	return s
}

// benchLine renders one run in the Go benchmark format, so benchstat can compare modes.
func (r result) benchLine(name string) string {
	n := float64(r.requests)
	if n == 0 {
		n = 1
	}
	sec := r.elapsed.Seconds()
	us := func(d time.Duration) float64 { return float64(d) / 1e3 }
	cpu := r.server.user + r.server.kernel
	return fmt.Sprintf("%s %d %.0f ns/op %.0f req/s %.1f p50-µs %.1f p99-µs %.1f p99.9-µs "+
		"%.2f srv-cpu-µs/op %.2f srv-user-µs/op %.2f srv-kernel-µs/op %.0f srv-cycles/op %.2f srv-cores "+
		"%.2f cli-cores %d errors",
		name, r.requests, float64(r.elapsed)/n, n/sec,
		us(r.hist.quantile(0.50)), us(r.hist.quantile(0.99)), us(r.hist.quantile(0.999)),
		us(cpu)/n, us(r.server.user)/n, us(r.server.kernel)/n, float64(r.server.cycles)/n,
		cpu.Seconds()/sec, (r.client.user+r.client.kernel).Seconds()/sec, r.errors)
}

func runAB(args []string) {
	fs := flag.NewFlagSet("ab", flag.ExitOnError)
	scenarioName := fs.String("scenario", "keepalive", "keepalive | bulk | handshake | resume")
	modeList := fs.String("modes", "plain,native,edge", "comma-separated: plain, native, edge")
	rounds := fs.Int("rounds", 10, "runs per mode, interleaved")
	warmup := fs.Duration("warmup", time.Second, "warm-up before each measured run")
	dur := fs.Duration("dur", 4*time.Second, "measured duration of each run")
	conns := fs.Int("conns", 64, "concurrent connections (closed loop)")
	certKind := fs.String("cert", "ecdsa", "server certificate: ecdsa (P-256) | rsa (2048) | ed25519")
	serverMask := fs.Uint64("server-cpus", 0xF0, "affinity mask of the server processes")
	clientMask := fs.Uint64("client-cpus", 0xF00, "affinity mask of the load generator")
	procs := fs.Int("procs", 4, "GOMAXPROCS of each server process")
	outDir := fs.String("out", "results", "output directory")
	_ = fs.Parse(args)

	sc, ok := scenarios[*scenarioName]
	if !ok {
		fmt.Fprintln(os.Stderr, "unknown scenario", *scenarioName)
		os.Exit(2)
	}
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

	modes := strings.Split(*modeList, ",")
	targets := map[string]*target{}
	files := map[string]*os.File{}
	defer func() {
		for _, t := range targets {
			t.stop()
		}
		for _, f := range files {
			_ = f.Close()
		}
	}()
	for _, m := range modes {
		t, err := startTarget(m, pki, *serverMask, *procs)
		if err != nil {
			panic(err)
		}
		targets[m] = t
		f, err := os.Create(filepath.Join(*outDir, fmt.Sprintf("%s_%s_%s.txt", sc.name, *certKind, m)))
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(f, "goos: %s\ngoarch: %s\npkg: tlsbench\nclock: %s\nconns: %d\nmode: %s\n",
			runtime.GOOS, runtime.GOARCH, clockName, *conns, m)
		files[m] = f
	}
	clientCfg := &tls.Config{RootCAs: pki.pool, ServerName: "localhost", NextProtos: []string{"http/1.1"}}
	name := fmt.Sprintf("BenchmarkE2E/%s/%s", sc.name, *certKind)
	for r := 0; r < *rounds; r++ {
		for i := range modes {
			m := modes[(i+r)%len(modes)] // rotate the order every round
			res := runOnce(targets[m], sc, clientCfg, *conns, *warmup, *dur)
			line := res.benchLine(name)
			fmt.Fprintln(files[m], line)
			fmt.Printf("round %2d %-6s %s\n", r+1, m, line[len(name)+1:])
			if res.errors > 0 {
				fmt.Printf("         last error: %v\n", res.lastErr)
			}
		}
	}
}
