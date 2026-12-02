package client

// diag_audit_test.go — regression tests for the diag audit of the client probe.

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/breeze/v2/diag"
)

func TestClipRunesNeverCutsACharacterInHalf(t *testing.T) {
	s := strings.Repeat("é", 200) // two bytes each
	for n := 0; n <= len(s)+4; n += 7 {
		got, cut := clipRunes(s, n)
		if !utf8.ValidString(got) {
			t.Fatalf("clipRunes(…, %d) produced invalid UTF-8: %q", n, got)
		}
		if len(got) > n {
			t.Fatalf("clipRunes(…, %d) returned %d bytes", n, len(got))
		}
		if cut != (n < len(s)) {
			t.Fatalf("clipRunes(…, %d): cut = %v", n, cut)
		}
	}
	if got, cut := clipRunes("short", 100); got != "short" || cut {
		t.Errorf("a short string was changed: %q %v", got, cut)
	}
}

// TestLastFailureIsRedactedBeforeItIsShown: the message of a failed request names the URL
// it was sent to, and a URL carries credentials (?api_key=…). The probe is served by
// endpoints that may be unauthenticated.
func TestLastFailureIsRedactedBeforeItIsShown(t *testing.T) {
	for _, msg := range []string{
		`Get "https://api.example.com/v1/rates?api_key=sk_live_9f2c&page=2": dial tcp: i/o timeout`,
		`Post "https://svc:hunter2@api.example.com/x": EOF`,
	} {
		r := buildReport(outboundFacts{
			started:     true,
			requests:    counting(0, 0, 3, 0),
			conns:       counting(0, 0, 3, 0),
			lastFailure: &failure{at: time.Now(), msg: msg},
		})
		shown, _ := r.Detail["last_failure"].(string)
		for _, secret := range []string{"sk_live_9f2c", "hunter2"} {
			if strings.Contains(shown, secret) {
				t.Errorf("%q is shown in %q", secret, shown)
			}
		}
		if !strings.Contains(shown, "api.example.com") {
			t.Errorf("the host was lost: %q", shown)
		}
	}
}

// TestLongFailureIsCutOnACharacterBoundary: the message was sliced at a byte offset, so a
// multi-byte character straddling the limit became U+FFFD in the middle of the text an
// operator reads to find out why requests are failing.
func TestLongFailureIsCutOnACharacterBoundary(t *testing.T) {
	r := buildReport(outboundFacts{
		started:     true,
		requests:    counting(0, 0, 1, 0),
		conns:       counting(0, 0, 1, 0),
		lastFailure: &failure{at: time.Now(), msg: strings.Repeat("é", 1000)},
	})
	shown, _ := r.Detail["last_failure"].(string)
	if !utf8.ValidString(shown) || strings.ContainsRune(shown, '\uFFFD') {
		t.Errorf("last_failure is not valid text: %q", shown)
	}
	if !strings.HasSuffix(shown, "...") || len(shown) > maxFailureLen+3 {
		t.Errorf("last_failure = %d bytes, want it cut near %d with an ellipsis", len(shown), maxFailureLen)
	}
}

// TestNoteFailureKeepsEnoughToRedactWhole: the stored message is longer than the shown one,
// so a credential that straddles the shown limit is redacted whole and not cut in half.
func TestNoteFailureKeepsEnoughToRedactWhole(t *testing.T) {
	diag.EnableCounters()
	t.Cleanup(diag.DisableCounters)

	pad := strings.Repeat("x", maxFailureLen-20)
	noteFailure(errors.New(pad + ` url=https://svc:hunter2@example.com/path`))

	stored := lastFailure.Load()
	if stored == nil || !strings.Contains(stored.msg, "hunter2") {
		t.Fatalf("the stored message was cut before redaction could see the whole address: %+v", stored)
	}
	r := buildReport(outboundFacts{started: true, requests: counting(0, 0, 1, 0), conns: counting(0, 0, 1, 0), lastFailure: stored})
	if shown, _ := r.Detail["last_failure"].(string); strings.Contains(shown, "hunter2") || strings.Contains(shown, "hunt") {
		t.Errorf("part of the password is shown: %q", shown)
	}
}
