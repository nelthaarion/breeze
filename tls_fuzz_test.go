package breeze

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// tls_fuzz_test.go — fuzzing of the TLS record-feeding layer:
//
//   - FuzzTLSClientHelloFraming: the incremental first-flight framer against a naive
//     reference, for every way of cutting the bytes into reads.
//   - FuzzTLSServerInput: arbitrary bytes from a client, cut arbitrarily, through the
//     whole server state machine (hello, admission, handshake goroutine, data phase,
//     teardown). Nothing may panic, hang or leak a handshake goroutine.
//   - FuzzTLSRecordFeed: a real client, its bytes cut into fuzzer-chosen reads and
//     optionally one byte flipped. Without the flip the echo must be exact; with it,
//     the inner handler may only ever have seen a prefix of what the client sent
//     (record integrity), and the connection must still be torn down cleanly.

// refScanClientHello is a deliberately naive reference for helloScanner: it
// reassembles the handshake stream record by record and decides from that.
func refScanClientHello(b []byte, max int) (bool, error) {
	if len(b) == 0 {
		return false, nil
	}
	if b[0] != tlsRecordHandshake {
		switch httpRequestPrefix(b) {
		case prefixYes:
			return false, errHelloPlainHTTP
		case prefixMaybe:
			return false, nil
		}
		return false, errHelloNotTLS
	}
	var stream []byte
	for off := 0; len(b)-off >= 5; {
		typ, major, minor := b[off], b[off+1], b[off+2]
		n := int(binary.BigEndian.Uint16(b[off+3:]))
		switch {
		case typ != tlsRecordHandshake:
			return false, errHelloBadRecord
		case major != 3 || minor > 4:
			return false, errHelloNotTLS
		case n == 0 || n > 1<<14:
			return false, errHelloBadRecord
		}
		end := off + 5 + n
		partial := end > len(b)
		if partial {
			end = len(b)
		}
		stream = append(stream, b[off+5:end]...)
		if len(stream) >= 4 {
			if stream[0] != 1 {
				return false, errHelloBadRecord
			}
			body := int(stream[1])<<16 | int(stream[2])<<8 | int(stream[3])
			if body+4 > max {
				return false, errHelloTooLarge
			}
			if len(stream) >= body+4 {
				return true, nil
			}
		}
		if partial {
			return false, nil
		}
		off = end
	}
	return false, nil
}

func helloSeeds(f *testing.F) [][]byte {
	hello13 := captureClientHello(f)
	cli, srv := net.Pipe()
	go func() {
		cfg := testCerts(f).clientConfig()
		cfg.MaxVersion = tls.VersionTLS12
		_ = tls.Client(cli, cfg).Handshake()
	}()
	buf := make([]byte, 64<<10)
	_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _ := srv.Read(buf)
	_ = srv.Close()
	_ = cli.Close()
	hello12 := append([]byte(nil), buf[:n]...)
	body := hello13[5:]
	split := append(recordOf(body[:100]), recordOf(body[100:])...)
	return [][]byte{hello13, hello12, split, []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), []byte("GE"),
		{0x16, 0x03, 0x01, 0x00, 0x04, 0x01, 0x10, 0x00, 0x00}, {0x80, 0x2e, 0x01, 0x03, 0x01}}
}

func FuzzTLSClientHelloFraming(f *testing.F) {
	for _, s := range helloSeeds(f) {
		f.Add(s, []byte{0, 3, 200, 1}, uint16(32<<10))
		f.Add(s, []byte{}, uint16(100))
	}
	f.Fuzz(func(t *testing.T, data, cuts []byte, maxSel uint16) {
		max := 64 + int(maxSel)
		want, wantErr := refScanClientHello(data, max)
		got, gotErr := scanClientHello(data, max)
		if got != want || gotErr != wantErr {
			t.Fatalf("one shot: (%v, %v), reference (%v, %v)", got, gotErr, want, wantErr)
		}
		// The same bytes arriving as reads cut by cuts: the first decisive verdict
		// must be the reference's verdict, on that prefix and on the whole input.
		var sc helloScanner
		decided := false
		for k, i := 0, 0; k < len(data); i++ {
			step := len(data) - k
			if i < len(cuts) {
				step = 1 + int(cuts[i])
			}
			k = min(k+step, len(data))
			c, err := sc.scan(data[:k], max)
			if !c && err == nil {
				continue
			}
			rc, rerr := refScanClientHello(data[:k], max)
			if c != rc || err != rerr {
				t.Fatalf("incremental at %d: (%v, %v), reference (%v, %v)", k, c, err, rc, rerr)
			}
			if c != want || err != wantErr {
				t.Fatalf("incremental verdict at %d (%v, %v) differs from the whole input's (%v, %v)", k, c, err, want, wantErr)
			}
			decided = true
			break
		}
		if !decided && (want || wantErr != nil) {
			t.Fatalf("incremental undecided; the whole input gives (%v, %v)", want, wantErr)
		}
	})
}

// --- server state machine under arbitrary input ---

// fuzzServer drives one connection of a TLS handler on a memLoop, without a socket:
// the test pushes client bytes and reads nothing back.
type fuzzServer struct {
	loop    *memLoop
	conn    *memConn
	h       *tlsHandler
	drained chan struct{}
}

func newFuzzServer(h *tlsHandler) *fuzzServer {
	loop := newMemLoop()
	c := &memConn{loop: loop, h: h, wq: make(chan []byte, 4096),
		addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}}
	fs := &fuzzServer{loop: loop, conn: c, h: h, drained: make(chan struct{})}
	go func() { // the "socket": discard what the server writes
		for range c.wq {
		}
		close(fs.drained)
	}()
	loop.post(func() {
		_, action := h.OnOpen(c)
		c.opened = true
		c.handle(action)
	})
	return fs
}

func (fs *fuzzServer) push(b []byte) {
	fs.loop.post(func() {
		if fs.conn.isClosed {
			return
		}
		fs.conn.in = append(fs.conn.in, b...)
		fs.conn.handle(fs.h.OnTraffic(fs.conn))
	})
}

// finish closes the connection like a peer reset and waits until the loop is idle
// and every handshake goroutine has returned.
func (fs *fuzzServer) finish(t *testing.T) {
	done := make(chan struct{})
	fs.loop.post(func() {
		fs.conn.closeNow(io.ErrUnexpectedEOF)
		close(done)
	})
	<-done
	<-fs.drained
	deadline := time.Now().Add(10 * time.Second)
	for fs.h.stats.inflight.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a handshake goroutine outlived its connection")
		}
		time.Sleep(time.Millisecond)
	}
	fs.loop.stop()
	if a := fs.h.stats.active.Load(); a != 0 {
		t.Fatalf("%d sessions still counted active after close", a)
	}
}

func FuzzTLSServerInput(f *testing.F) {
	for _, s := range helloSeeds(f) {
		f.Add(s, []byte{7, 0, 255})
		f.Add(append(append([]byte(nil), s...), 0x14, 0x03, 0x03, 0x00, 0x01, 0x01, 0x17, 0x03, 0x03, 0x00, 0x10), []byte{})
	}
	inner := &echoHandler{}
	h := newTestTLSHandler(f, inner, func(c *TLSConfig) {
		c.HandshakeTimeout = 2 * time.Second
		c.MaxHandshakeBytes = 8 << 10
	})
	f.Fuzz(func(t *testing.T, data, cuts []byte) {
		fs := newFuzzServer(h)
		for k, i := 0, 0; k < len(data); i++ {
			step := len(data) - k
			if i < len(cuts) {
				step = 1 + int(cuts[i])
			}
			end := min(k+step, len(data))
			fs.push(append([]byte(nil), data[k:end]...))
			k = end
		}
		fs.finish(t)
	})
}

// --- record feeding with a real client ---

// flipper cuts the client's byte stream into reads chosen by rng and flips one byte
// at a given stream offset.
type flipper struct {
	mu     sync.Mutex
	rng    *rand.Rand
	seen   int
	flipAt int
	mask   byte
	max    int
}

func (fl *flipper) split(b []byte) []int {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if fl.mask != 0 && fl.flipAt >= fl.seen && fl.flipAt < fl.seen+len(b) {
		b[fl.flipAt-fl.seen] ^= fl.mask
	}
	fl.seen += len(b)
	var sizes []int
	for left := len(b); left > 0; {
		n := 1 + fl.rng.IntN(fl.max)
		n = min(n, left)
		sizes = append(sizes, n)
		left -= n
	}
	return sizes
}

func FuzzTLSRecordFeed(f *testing.F) {
	f.Add([]byte("hello"), uint64(1), uint16(1), uint32(0), byte(0), false)
	f.Add(bytes.Repeat([]byte("x"), 40000), uint64(2), uint16(4000), uint32(0), byte(0), true)
	f.Add([]byte("ping"), uint64(3), uint16(64), uint32(3000), byte(0x01), false)
	f.Add([]byte("record header"), uint64(4), uint16(7), uint32(2), byte(0x80), true)
	f.Fuzz(func(t *testing.T, payload []byte, seed uint64, maxRead uint16, flipAt uint32, mask byte, tls12 bool) {
		if len(payload) > 64<<10 {
			payload = payload[:64<<10]
		}
		inner := &echoHandler{}
		h := newTestTLSHandler(t, inner, func(c *TLSConfig) {
			if tls12 {
				c.MaxVersion = tls.VersionTLS12
			}
		})
		// The client sends about 2 KB of handshake (an X25519MLKEM768 key share is
		// 1.2 KB), then the payload in records of up to 16 KiB plus 22 bytes each.
		streamLen := 2400 + len(payload) + 64*(len(payload)/(16<<10)+1)
		fl := &flipper{rng: rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15)), flipAt: int(flipAt) % streamLen,
			mask: mask, max: 1 + int(maxRead)}
		m := newMemServer(t, h, fl.split)
		client := tls.Client(m.client, testCerts(t).clientConfig())
		mutated := mask != 0
		wait := 10 * time.Second
		if mutated {
			wait = 300 * time.Millisecond // a flipped length field can leave both sides waiting
		}
		_ = client.SetDeadline(time.Now().Add(wait))
		err := client.Handshake()
		if err == nil && len(payload) > 0 {
			if _, err = client.Write(payload); err == nil {
				echo := make([]byte, len(payload))
				if _, err = io.ReadFull(client, echo); err == nil && !bytes.Equal(echo, payload) {
					t.Fatal("echo differs from what was sent")
				}
			}
		}
		if !mutated && err != nil {
			t.Fatalf("unmodified stream failed: %v", err)
		}
		m.close()
		deadline := time.Now().Add(10 * time.Second)
		for h.stats.inflight.Load() != 0 || h.stats.active.Load() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("not torn down: inflight=%d active=%d", h.stats.inflight.Load(), h.stats.active.Load())
			}
			time.Sleep(time.Millisecond)
		}
		inner.mu.Lock()
		defer inner.mu.Unlock()
		if !bytes.HasPrefix(payload, inner.got) {
			t.Fatalf("the inner handler saw %d bytes that the client did not send in that order", len(inner.got))
		}
		if inner.opened != inner.closed {
			t.Fatalf("inner handler opened %d, closed %d", inner.opened, inner.closed)
		}
	})
}

var _ gnetplus.EventHandler = (*echoHandler)(nil)
