package breeze

import (
	"os"
	"path/filepath"
	"testing"
)

// writeLocaleFiles creates a temp locales dir with an English and a Danish
// locale file. The Danish file uses the top-level locale wrapper
// ({"da": {...}}) to verify both formats load.
func writeLocaleFiles(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()

	en := `{
		"home": {
			"title": "Welcome",
			"greeting": "Hello, %{name}!"
		},
		"cart": {
			"items": {
				"zero": "No items",
				"one": "1 item",
				"other": "%{count} items"
			}
		},
		"only_english": "English only"
	}`

	da := `{
		"da": {
			"home": {
				"title": "Velkommen",
				"greeting": "Hej, %{name}!"
			},
			"cart": {
				"items": {
					"one": "1 vare",
					"other": "%{count} varer"
				}
			}
		}
	}`

	if err := os.WriteFile(filepath.Join(dir, "en.json"), []byte(en), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "da.json"), []byte(da), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newTestI18n(t testing.TB, cfg I18nConfig) *I18n {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = writeLocaleFiles(t)
	}
	if cfg.DefaultLocale == "" {
		cfg.DefaultLocale = "en"
	}
	i18n, err := NewI18n(cfg)
	if err != nil {
		t.Fatalf("NewI18n: %v", err)
	}
	return i18n
}

func TestI18n_LoadAndLookup(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{})
	if got := i18n.T("en", "home.title"); got != "Welcome" {
		t.Errorf(`T("en", "home.title") = %q, want "Welcome"`, got)
	}
}

func TestI18n_WrappedLocaleFile(t *testing.T) {
	// da.json wraps its tree in a top-level "da" key;
	// it must load identically to the unwrapped en.json.
	i18n := newTestI18n(t, I18nConfig{})
	if got := i18n.T("da", "home.title"); got != "Velkommen" {
		t.Errorf(`T("da", "home.title") = %q, want "Velkommen"`, got)
	}
}

func TestI18n_Locales(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{})
	locales := i18n.Locales()
	if len(locales) != 2 {
		t.Fatalf("Locales() = %v, want 2 locales", locales)
	}
	seen := map[string]bool{}
	for _, l := range locales {
		seen[l] = true
	}
	if !seen["en"] || !seen["da"] {
		t.Errorf("Locales() = %v, want [da en]", locales)
	}
}

func TestI18n_Interpolation(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{})
	if got := i18n.T("en", "home.greeting", "name", "Alice"); got != "Hello, Alice!" {
		t.Errorf(`greeting = %q, want "Hello, Alice!"`, got)
	}
}

func TestI18n_InterpolationUnknownPlaceholderKept(t *testing.T) {
	// Placeholders with no matching argument are left as-is so mistakes
	// are visible instead of silently vanishing.
	i18n := newTestI18n(t, I18nConfig{})
	if got := i18n.T("en", "home.greeting"); got != "Hello, %{name}!" {
		t.Errorf(`greeting without args = %q, want "Hello, %%{name}!"`, got)
	}
}

func TestI18n_InterpolationValuesAreLiteral(t *testing.T) {
	bundle := newTestI18n(t, I18nConfig{})
	// Text supplied by the caller can itself look like a placeholder. The
	// order of the arguments should not turn that text into another lookup.
	for _, args := range [][]any{
		{"name", "%{count}", "count", 3},
		{"count", 3, "name", "%{count}"},
	} {
		if got := bundle.T("en", "home.greeting", args...); got != "Hello, %{count}!" {
			t.Errorf("greeting with %v = %q, want literal placeholder text", args, got)
		}
	}
	args := []any{"name", "%{price}", "price", 12}
	if got := interpolate("%{name}: %{price} (%{name})", args); got != "%{price}: 12 (%{price})" {
		t.Errorf("adjacent literal and numeric values: %q", got)
	}
}

func TestInterpolatePreservesUnmatchedText(t *testing.T) {
	args := []any{12, "not a key", "name", "Ada", "name", "Grace", "missing"}
	for _, tc := range []struct{ template, want string }{
		{"%{name}/%{name}", "Ada/Ada"},
		{"%{missing} %{name}!", "%{missing} Ada!"},
		{"%{name} %{unfinished", "Ada %{unfinished"},
		{"%{12} %{}", "%{12} %{}"},
		{"no substitutions", "no substitutions"},
	} {
		if got := interpolate(tc.template, args); got != tc.want {
			t.Errorf("interpolate(%q) = %q, want %q", tc.template, got, tc.want)
		}
	}
}

func TestI18n_Pluralization(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{})

	cases := []struct {
		count any
		want  string
	}{
		{0, "No items"}, // "zero" key present in en
		{1, "1 item"},
		{3, "3 items"},
	}
	for _, c := range cases {
		if got := i18n.T("en", "cart.items", "count", c.count); got != c.want {
			t.Errorf(`T("en", "cart.items", "count", %v) = %q, want %q`, c.count, got, c.want)
		}
	}

	// Danish has no "zero" key — count 0 falls through to "other".
	if got := i18n.T("da", "cart.items", "count", 0); got != "0 varer" {
		t.Errorf(`da zero fallback = %q, want "0 varer"`, got)
	}
}

func TestI18n_PluralFormsForNumericTypes(t *testing.T) {
	type stockCount uint32
	type decimal string
	bundle := newTestI18n(t, I18nConfig{})
	for _, tc := range []struct {
		count any
		want  string
	}{
		{int32(0), "No items"},
		{uint(1), "1 item"},
		{stockCount(3), "3 items"},
		{float32(2.5), "2.5 items"},
		{^uint64(0), "18446744073709551615 items"},
		{decimal("1"), "1 item"},
		{nil, "Items"},
		{true, "Items"},
		{"several", "Items"},
	} {
		if got := bundle.T("en", "cart.items", "count", tc.count); got != tc.want {
			t.Errorf("count %T(%v) = %q, want %q", tc.count, tc.count, got, tc.want)
		}
	}
}

func TestI18n_FallbackToDefaultLocale(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{Fallback: true})
	// "only_english" is missing in da — must fall back to the en value.
	if got := i18n.T("da", "only_english"); got != "English only" {
		t.Errorf(`fallback = %q, want "English only"`, got)
	}
}

func TestI18n_UnknownLocaleFallsBack(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{Fallback: true})
	if got := i18n.T("fr", "home.title"); got != "Welcome" {
		t.Errorf(`unknown locale = %q, want "Welcome"`, got)
	}
}

func TestI18n_MissingKeyUsesWholeRunes(t *testing.T) {
	bundle := newTestI18n(t, I18nConfig{})
	for _, tc := range []struct{ key, want string }{
		{"checkout.پرداخت_موفق", "پرداخت موفق"},
		{"checkout.élève-inscrit", "Élève inscrit"},
		{"cart.🛒_empty", "🛒 empty"},
		{"checkout.", "checkout."},
	} {
		if got := bundle.T("en", tc.key); got != tc.want {
			t.Errorf("T(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestI18n_MissingKeyDevMode(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{DevMode: true})
	want := "translation missing: en.nope.nothing"
	if got := i18n.T("en", "nope.nothing"); got != want {
		t.Errorf(`dev missing = %q, want %q`, got, want)
	}
}

func TestI18n_MissingKeyProdHumanizes(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{Fallback: true})
	// Missing everywhere → humanized last key segment.
	if got := i18n.T("en", "checkout.promo_code"); got != "Promo code" {
		t.Errorf(`humanized = %q, want "Promo code"`, got)
	}
}

func TestI18n_NegotiateLocale(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{})

	cases := []struct {
		header string
		want   string
	}{
		{"da", "da"},                        // exact match
		{"da-DK", "da"},                     // region tag falls back to primary
		{"fr, da;q=0.8, en;q=0.5", "da"},    // q-value ordering, skip unknown
		{"en;q=0.5, da;q=0.9", "da"},        // order in header irrelevant
		{"fr, de", ""},                      // nothing available
		{"*", "en"},                         // wildcard → default locale
		{"", ""},                            // empty header
		{";;;garbage;;q=x", ""},             // malformed input must not panic
		{"da;q=0.8, en;q=0.8", "da"},        // equal weights keep header order
		{"fr, da-DK;q=0.7, en;q=0.6", "da"}, // best supported range, including primary fallback
		{"fr, en;q=0, da;q=0", ""},          // no supported positive weight
		{"da;q=0.7, *;q=0.8", "en"},         // wildcard follows its own weight
		{"EN", "en"},                        // case-insensitive
	}
	for _, c := range cases {
		if got := i18n.NegotiateLocale(c.header); got != c.want {
			t.Errorf("NegotiateLocale(%q) = %q, want %q", c.header, got, c.want)
		}
	}
}

func TestI18n_LowercasePreferencesDoNotAllocate(t *testing.T) {
	bundle := newTestI18n(t, I18nConfig{})
	const header = "de,fr;q=0.9,en;q=0.3,da;q=0.7"
	if n := testing.AllocsPerRun(1000, func() { bundle.NegotiateLocale(header) }); n != 0 {
		t.Errorf("uncached negotiation allocated %v times, want 0", n)
	}
}

// Measure the bundle itself, before the middleware can memoise an answer.
func BenchmarkI18nNegotiateLocale(b *testing.B) {
	bundle := newTestI18n(b, I18nConfig{})
	for _, tc := range []struct{ name, header string }{
		{"single", "da"},
		{"regional", "da-DK,da;q=0.9,en-US;q=0.8,en;q=0.7"},
		{"weighted", "de,fr;q=0.9,en;q=0.3,da;q=0.7"},
		{"miss", "fr,de;q=0.9,es;q=0.8"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				bundle.NegotiateLocale(tc.header)
			}
		})
	}
}

func TestI18n_LanguageWeights(t *testing.T) {
	bundle := newTestI18n(t, I18nConfig{})
	for _, tc := range []struct{ header, want string }{
		{"en;Q=0.1,da;q=0.8", "da"},
		{"da; Q = 0 , en;q=0.8", "en"},
		{"en;q=oops, da;q=0.3", "da"},
		{"en;q=NaN, da", "da"},
		{"da;q=+Inf, en;q=0.2", "en"},
		{"en;q=1.1, da;q=0.6", "da"},
		{"en;q=, da;q=-1", ""},
		{"*;Q=0, da;q=0.3", "da"},
		{"en;q=.5, da;q=0.1", "en"},
	} {
		if got := bundle.NegotiateLocale(tc.header); got != tc.want {
			t.Errorf("NegotiateLocale(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}

func TestI18n_FailedReloadKeepsNegotiatedNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zh-Hant.json")
	if err := os.WriteFile(path, []byte(`{"title":"hello"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle := newTestI18n(t, I18nConfig{Dir: dir})
	gen := bundle.Generation()
	if err := os.WriteFile(path, []byte(`{`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := bundle.Reload(); err == nil {
		t.Fatal("invalid locale file accepted")
	}
	locale := bundle.NegotiateLocale("zh-hant")
	if locale != "zh-Hant" || bundle.Dict(locale)["title"] != "hello" || bundle.Generation() != gen {
		t.Fatalf("failed reload left locale %q, dictionary %v, generation %d", locale, bundle.Dict(locale), bundle.Generation())
	}
}

func TestI18n_MissingDirErrors(t *testing.T) {
	_, err := NewI18n(I18nConfig{Dir: "/nonexistent/locales", DefaultLocale: "en"})
	if err == nil {
		t.Error("NewI18n with missing dir: want error, got nil")
	}
}

func TestI18n_InvalidJSONErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "en.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := NewI18n(I18nConfig{Dir: dir, DefaultLocale: "en"})
	if err == nil {
		t.Error("NewI18n with invalid JSON: want error, got nil")
	}
}

func TestI18n_ContextHelpers(t *testing.T) {
	i18n := newTestI18n(t, I18nConfig{})

	ctx := NewContext(GET, "/")
	ctx.SetLocale("da")
	ctx.SetI18n(i18n)

	if got := ctx.Locale(); got != "da" {
		t.Errorf("ctx.Locale() = %q, want %q", got, "da")
	}
	if got := ctx.T("home.title"); got != "Velkommen" {
		t.Errorf(`ctx.T("home.title") = %q, want "Velkommen"`, got)
	}

	// Without a bundle, ctx.T degrades to the key itself rather than panicking.
	bare := NewContext(GET, "/")
	if got := bare.T("home.title"); got != "home.title" {
		t.Errorf(`bare ctx.T = %q, want "home.title"`, got)
	}
}

func TestI18n_Reload(t *testing.T) {
	dir := writeLocaleFiles(t)
	i18n := newTestI18n(t, I18nConfig{Dir: dir})

	updated := `{"home": {"title": "Hi there"}}`
	if err := os.WriteFile(filepath.Join(dir, "en.json"), []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := i18n.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := i18n.T("en", "home.title"); got != "Hi there" {
		t.Errorf(`after reload = %q, want "Hi there"`, got)
	}
}

func BenchmarkI18nRender(b *testing.B) {
	for _, tc := range []struct {
		name, template string
		args           []any
	}{
		{"greeting", "Hello, %{name}!", []any{"name", "Alice"}},
		{"multiple", "%{name} paid %{price} for %{count} items", []any{"name", "Alice", "price", "$10", "count", 3}},
		{"unmatched", "Hello, %{name}!", []any{"other", "Alice"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				interpolate(tc.template, tc.args)
			}
		})
	}
	b.Run("missing-key", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			humanizeKey("checkout.promo_code")
		}
	})
	b.Run("count", func(b *testing.B) {
		args := []any{"count", 3}
		b.ReportAllocs()
		for b.Loop() {
			findCountArg(args)
		}
	})
}
