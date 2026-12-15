package authguard

import (
	"strings"
	"sync"
	"testing"
)

func TestEqualAnswers(t *testing.T) {
	cases := []struct {
		presented, expected string
		want                bool
	}{
		{"token", "token", true},
		{"token", "toke", false},
		{"toke", "token", false},
		{"", "token", false},
		{"token", "", false},
		{"", "", true},
		{strings.Repeat("a", 5000), strings.Repeat("a", 5000), true},
		{strings.Repeat("a", 5000), strings.Repeat("a", 4999) + "b", false},
		{strings.Repeat("a", 1000), "a", false},
		{"päss", "päss", true},
		{"päss", "pass", false},
	}
	for _, c := range cases {
		if got := Equal(c.presented, c.expected); got != c.want {
			t.Errorf("Equal(%.20q, %.20q) = %v, want %v", c.presented, c.expected, got, c.want)
		}
	}
}

func TestSecretMatchesLikeEqual(t *testing.T) {
	for _, expected := range []string{"", "x", "a long enough shared secret", strings.Repeat("z", 9000)} {
		s := NewSecret(expected)
		for _, presented := range []string{"", "x", expected, expected + "!", expected[:len(expected)/2]} {
			want := presented == expected
			if got := s.Match(presented); got != want {
				t.Errorf("Match(%.20q) against %.20q = %v, want %v", presented, expected, got, want)
			}
			if got := s.MatchBytes([]byte(presented)); got != want {
				t.Errorf("MatchBytes(%.20q) against %.20q = %v, want %v", presented, expected, got, want)
			}
		}
	}
}

func TestZeroSecretMatchesNothing(t *testing.T) {
	var s Secret
	for _, presented := range []string{"", "x", "secret"} {
		if s.Match(presented) || s.MatchBytes([]byte(presented)) {
			t.Fatalf("the zero Secret matched %q", presented)
		}
	}
}

func TestEqualIsSafeForConcurrentUse(t *testing.T) {
	s := NewSecret("shared")
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				if !Equal("shared", "shared") || Equal("shared", "other") ||
					!s.Match("shared") || s.Match("other") {
					t.Errorf("goroutine %d: wrong answer at iteration %d", g, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestEqualDoesNotAllocateOnceWarm(t *testing.T) {
	if raceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector, so allocation counts mean nothing")
	}
	s := NewSecret("a configured password")
	Equal("warm", "up")
	if n := testing.AllocsPerRun(1000, func() { Equal("a presented password", "a configured password") }); n != 0 {
		t.Errorf("Equal allocates %v times per call", n)
	}
	if n := testing.AllocsPerRun(1000, func() { s.Match("a presented password") }); n != 0 {
		t.Errorf("Secret.Match allocates %v times per call", n)
	}
}

func TestEqualDoesNotKeepHugeScratchBuffers(t *testing.T) {
	huge := strings.Repeat("h", 1<<20)
	if Equal(huge, "short") {
		t.Fatal("a megabyte credential matched a short one")
	}
	st := equalStates.Get().(*equalState)
	defer equalStates.Put(st)
	if cap(st.buf) > maxScratch {
		t.Fatalf("pooled scratch buffer kept %d bytes after a 1 MiB credential, want at most %d", cap(st.buf), maxScratch)
	}
}

func BenchmarkEqual(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		Equal("a presented password", "a configured password")
	}
}

func BenchmarkSecretMatch(b *testing.B) {
	s := NewSecret("a configured password")
	b.ReportAllocs()
	for b.Loop() {
		s.Match("a presented password")
	}
}
