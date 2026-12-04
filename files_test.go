package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFile(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	h := testHost(t, root, home)
	proj := filepath.Join(root, "proj")
	os.MkdirAll(filepath.Join(proj, "docs"), 0o755)
	os.WriteFile(filepath.Join(proj, "docs", "notes.md"), []byte("# Notes\nhello"), 0o644)
	os.WriteFile(filepath.Join(proj, ".env"), []byte("TOKEN=x"), 0o600)
	os.WriteFile(filepath.Join(outside, "x.txt"), []byte("no"), 0o644)
	os.Symlink(filepath.Join(outside, "x.txt"), filepath.Join(proj, "escape.txt"))
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host x"), 0o600)
	os.WriteFile(filepath.Join(home, "plan.txt"), []byte("the plan"), 0o644)
	h.upsert(agentConfig{ID: "a1", Name: "x", Runtime: "claude", Dir: proj})

	read := func(path string) (string, error) {
		r, err := h.readFile("a1", path, 0, 0)
		if err != nil {
			return "", err
		}
		b, _ := base64.StdEncoding.DecodeString(r.(map[string]any)["data"].(string))
		return string(b), nil
	}
	for path, want := range map[string]string{
		"docs/notes.md":                                     "# Notes\nhello", // relative to the agent's folder
		filepath.Join(proj, "docs", "notes.md"):             "# Notes\nhello", // absolute
		"file://" + filepath.Join(proj, "docs", "notes.md"): "# Notes\nhello", // a file URL
		"~/plan.txt": "the plan", // home
	} {
		if got, err := read(path); err != nil || got != want {
			t.Errorf("%s = %q, %v", path, got, err)
		}
	}
	for path, want := range map[string]string{
		filepath.Join(outside, "x.txt"): "outside the folders",
		"escape.txt":                    "outside the folders", // a link out
		".env":                          "credentials",
		"~/.ssh/config":                 "credentials",
		"docs":                          "isn't a file",
		"missing.md":                    "doesn't exist",
	} {
		if _, err := read(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", path, err, want)
		}
	}
	if _, err := h.readFile("nobody", "docs/notes.md", 0, 0); err == nil {
		t.Error("read a file for an agent that isn't here")
	}
}
