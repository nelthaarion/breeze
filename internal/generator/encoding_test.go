package generator

import (
	"bytes"
	"embed"
	"io/fs"
	"testing"
)

// Check the sources and scaffold templates, not unrelated files in the working
// directory. Embedding also makes their contents inputs to the test cache.
//
//go:embed *.go templates
var generatorSources embed.FS

func TestSourcesAreNotDoubleEncoded(t *testing.T) {
	// These are the six punctuation marks damaged by reading UTF-8 as
	// Windows-1252 and saving it again. Match the complete sequences, not
	// individual accented letters. Escapes keep this file from matching itself.
	forms := []struct{ broken, correct string }{
		{"\u00e2\u20ac\u201d", "—"},
		{"\u00e2\u201d\u20ac", "─"},
		{"\u00e2\u2020\u2019", "→"},
		{"\u00c2\u00a7", "§"},
		{"\u00e2\u20ac\u00a6", "…"},
		{"\u00e2\u20ac\u00a2", "•"},
	}

	err := fs.WalkDir(generatorSources, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := generatorSources.ReadFile(path)
		if err != nil {
			return err
		}
		for _, form := range forms {
			if at := bytes.Index(data, []byte(form.broken)); at >= 0 {
				line := 1 + bytes.Count(data[:at], []byte{'\n'})
				t.Errorf("%s:%d: double-encoded %q; use %q", path, line, form.broken, form.correct)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
