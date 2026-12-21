package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPages(t *testing.T) {
	work := t.TempDir()
	outside := t.TempDir()
	dir := pagesFolder(work)
	if p, _, _ := listPages(dir); len(p) != 0 {
		t.Errorf("pages of an agent with no folder = %v", p)
	}
	os.MkdirAll(filepath.Join(dir, "img"), 0o700)
	os.WriteFile(filepath.Join(dir, "report.md"), []byte("# Report\n![chart](img/chart.png)"), 0o600)
	os.WriteFile(filepath.Join(dir, "dash.html"), []byte("<h1>Hi</h1>"), 0o600)
	os.WriteFile(filepath.Join(dir, "img", "chart.png"), []byte("png"), 0o600)
	os.WriteFile(filepath.Join(dir, ".draft.md"), []byte("hidden"), 0o600)
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("no"), 0o600)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "escape.txt"))

	pages, _, err := listPages(dir)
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

func TestManyPages(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	for i := 1; i <= 236; i++ {
		p := filepath.Join(dir, fmt.Sprintf("%03d.md", i))
		os.WriteFile(p, []byte("x"), 0o600)
		os.Chtimes(p, old, old)
	}
	os.WriteFile(filepath.Join(dir, "201.md"), []byte("new"), 0o600) // just written
	pages, more, err := listPages(dir)
	if err != nil || len(pages) != maxPages || more != 36 {
		t.Fatalf("%d pages, %d more, %v", len(pages), more, err)
	}
	has := false
	for i, p := range pages {
		if p.Name == "201.md" {
			has = true
		}
		if i > 0 && pages[i-1].Name >= p.Name {
			t.Errorf("not by name: %s before %s", pages[i-1].Name, p.Name)
		}
	}
	if !has {
		t.Error("the page just written isn't listed")
	}
	if _, err := readPage(dir, "236.md", 0, 0); err != nil {
		t.Errorf("a page beyond the list can't be read: %v", err)
	}
}
