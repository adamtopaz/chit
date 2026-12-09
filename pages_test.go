package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPages(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	dir := pagesFolder(work)
	if p, _ := listPages(dir); len(p) != 0 {
		t.Errorf("pages of an agent with no folder = %v", p)
	}
	os.MkdirAll(filepath.Join(dir, "img"), 0o700)
	os.WriteFile(filepath.Join(dir, "report.md"), []byte("# Report\n![chart](img/chart.png)"), 0o600)
	os.WriteFile(filepath.Join(dir, "dash.html"), []byte("<h1>Hi</h1>"), 0o600)
	os.WriteFile(filepath.Join(dir, "img", "chart.png"), []byte("png"), 0o600)
	os.WriteFile(filepath.Join(dir, ".draft.md"), []byte("hidden"), 0o600)
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("no"), 0o600)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "escape.txt"))

	pages, err := listPages(dir)
	var names []string
	for _, p := range pages {
		names = append(names, p.Name)
	}
	// Files at the top, not hidden ones or folders; the link out shows, but can't be read.
	if err != nil || strings.Join(names, ",") != "dash.html,report.md" && strings.Join(names, ",") != "dash.html,escape.txt,report.md" {
		t.Errorf("pages = %v, %v", names, err)
	}
	read := func(name string) (string, error) {
		r, err := readPage(dir, name, 0, 0)
		if err != nil {
			return "", err
		}
		b, _ := base64.StdEncoding.DecodeString(r.(map[string]any)["data"].(string))
		return string(b), nil
	}
	for name, want := range map[string]string{"report.md": "# Report\n![chart](img/chart.png)", "img/chart.png": "png", "./img/../dash.html": "<h1>Hi</h1>"} {
		if got, err := read(name); err != nil || got != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	for name, want := range map[string]string{
		"escape.txt":            "outside",
		"../../../etc/passwd":   "isn't among",
		".draft.md":             "no page",
		"img":                   "isn't a file",
		"missing.md":            "isn't among",
		"/" + outside + "/x.md": "isn't among",
	} {
		if _, err := read(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	if dir != filepath.Join(work, ".chit") {
		t.Errorf("pages folder = %s", dir)
	}
}
