package generator

// encoding_test.go — the generator's sources are single-encoded UTF-8.
//
// This package is mostly text that reaches someone else: CLI errors, the notes
// printed after `breeze add`, and the comments written into generated code. A
// file that is read as Windows-1252 and saved as UTF-8 again (an editor with the
// wrong encoding selected, a script that reads with the system code page) keeps
// compiling, and every non-ASCII character in it turns into two or three: an em
// dash becomes "a-circumflex, euro sign, right double quote". The CHANGELOG
// records one repair of exactly that, in the event, listener and workflow
// generators; 84 more lines of messages and templates in this package had the
// same damage and went on being printed.
//
// The check is on the bytes in the repository, so it also catches a comment,
// which no assertion on the output would.

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// cp1252High are the characters Windows-1252 has at 0x80–0x9F. They are what
// the second byte of a three-byte UTF-8 sequence starting 0xE2 0x80–0x9F turns
// into when that sequence is decoded as Windows-1252, which covers the dashes,
// the quotes, the ellipsis and the bullet (U+2010–U+203F), the arrows
// (U+2190–U+21FF) and the box-drawing lines (U+2500–U+257F).
//
// Written as escapes, like everything else in this file that looks broken, so
// the file does not contain what it searches for.
const cp1252High = "\u20ac\u201a\u0192\u201e\u2026\u2020\u2021\u02c6\u2030\u0160\u2039\u0152\u017d" +
	"\u2018\u2019\u201c\u201d\u2022\u2013\u2014\u02dc\u2122\u0161\u203a\u0153\u017e\u0178"

// doubleEncodedAt returns the byte offset of the first double-encoded character
// in s, or -1.
//
// Two shapes are recognised. The lead byte 0xE2 decodes to U+00E2, so a
// three-byte character shows up as U+00E2 followed by one of cp1252High. The
// lead byte 0xC2 decodes to U+00C2 and its continuation byte to the Latin-1
// character with the same value, so a two-byte character from U+00A0–U+00BF
// (the section sign, the middle dot, the non-breaking space) shows up as U+00C2
// followed by itself.
func doubleEncodedAt(s string) int {
	for i, r := range s {
		if r != '\u00e2' && r != '\u00c2' {
			continue
		}
		next, _ := utf8.DecodeRuneInString(s[i+utf8.RuneLen(r):])
		switch {
		case r == '\u00e2' && strings.ContainsRune(cp1252High, next):
			return i
		case r == '\u00c2' && next >= '\u00a0' && next <= '\u00bf':
			return i
		}
	}
	return -1
}

func TestDoubleEncodedAtRecognisesTheBrokenFormsOnly(t *testing.T) {
	broken := map[string]string{
		"em dash":     "kept \u00e2\u20ac\u201d use --force",
		"box drawing": "// \u00e2\u201d\u20ac\u00e2\u201d\u20ac section",
		"arrow":       "unknown \u00e2\u2020\u2019 unary",
		"ellipsis":    "min=\u00e2\u20ac\u00a6",
		"bullet":      "  \u00e2\u20ac\u00a2 note",
		"section":     "JSON-RPC 2.0 \u00c2\u00a74",
	}
	for name, s := range broken {
		if doubleEncodedAt(s) < 0 {
			t.Errorf("%s: %q was not recognised as double-encoded", name, s)
		}
	}

	intact := []string{
		"",
		"plain ASCII",
		"kept \u2014 use --force",           // a real em dash
		"// \u2500\u2500 section",           // real box drawing
		"unknown \u2192 unary",              // a real arrow
		"JSON-RPC 2.0 \u00a74",              // a real section sign
		"ch\u00e2teau, \u00c2ge, p\u00e2te", // the two lead characters in ordinary words
	}
	for _, s := range intact {
		if at := doubleEncodedAt(s); at >= 0 {
			t.Errorf("%q was reported as double-encoded at byte %d", s, at)
		}
	}
}

// TestSourcesAreNotDoubleEncoded reads every text file of the package, the
// embedded project templates included.
func TestSourcesAreNotDoubleEncoded(t *testing.T) {
	const maxReports = 20
	reports := 0

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !utf8.Valid(data) {
			return nil // not text, so not something an editor re-encoded
		}
		for n, line := range strings.Split(string(data), "\n") {
			at := doubleEncodedAt(line)
			if at < 0 {
				continue
			}
			if reports++; reports > maxReports {
				return fs.SkipAll
			}
			end := at + 24
			if end > len(line) {
				end = len(line)
			}
			t.Errorf("%s:%d: double-encoded UTF-8 at %q; the file was saved through the wrong encoding",
				filepath.ToSlash(path), n+1, strings.ToValidUTF8(line[at:end], ""))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the package: %v", err)
	}
	if reports > maxReports {
		t.Errorf("more than %d lines are affected; the rest are not listed", maxReports)
	}
}
