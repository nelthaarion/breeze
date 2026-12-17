package breeze

import (
	"bytes"
	"fmt"
	"testing"
)

// BenchmarkHubPublish measures encode-once topic fan-out, independently of the
// all-connection registry walk in BenchmarkHubBroadcast. The no-op transport
// isolates hub CPU and allocation cost; it is not a network throughput claim.
func BenchmarkHubPublish(b *testing.B) {
	for _, n := range []int{1, 100, 1000, 10000} {
		h := newWSHub(nil)
		for i := 0; i < n; i++ {
			wc := &WSConn{conn: wsNopConn{}, hub: h}
			h.register(wc)
			if !wc.Subscribe("bench") {
				b.Fatalf("Subscribe failed at %d", i)
			}
		}
		msg := bytes.Repeat([]byte("m"), 100)
		b.Run(fmt.Sprintf("%dsubscribers", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if h.Publish("bench", wsOpText, msg) != n {
					b.Fatal("a subscriber did not accept the frame")
				}
			}
		})
	}
}
