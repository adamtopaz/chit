package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func testPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{0, 160, 0, 255})
	var b bytes.Buffer
	png.Encode(&b, img)
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An attachment arrives in chunks, can be read back, stays in its agent's
// folder, and can be removed.
func TestAttachFiles(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	enc := base64.StdEncoding.EncodeToString
	if _, err := putFile("a1", "f1", "../../etc/My Report.pdf", enc([]byte("hello ")), true, false); err != nil {
		t.Fatal(err)
	}
	r, err := putFile("a1", "f1", "../../etc/My Report.pdf", enc([]byte("world")), false, true)
	if err != nil {
		t.Fatal(err)
	}
	path := r.(map[string]any)["path"].(string)
	dir, _ := attachDir("a1")
	if path != filepath.Join(dir, "f1-My_Report.pdf") || r.(map[string]any)["size"].(int64) != 11 {
		t.Errorf("put = %v", r)
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("folder mode = %v", info.Mode().Perm())
	}
	g, err := getFile("a1", "f1", 6, 100)
	if b, _ := base64.StdEncoding.DecodeString(g.(map[string]any)["data"].(string)); err != nil || string(b) != "world" {
		t.Errorf("get = %v, %v", g, err)
	}
	if !inAttachDir("a1", path) || inAttachDir("a2", path) || inAttachDir("a1", filepath.Join(dir, "..", "a2", "x")) || inAttachDir("a1", "/etc/passwd") {
		t.Error("inAttachDir lets a path out of the agent's folder")
	}
	if _, err := putFile("../a1", "f1", "x", "", true, true); err == nil {
		t.Error("a bad agent ID was let through")
	}
	if _, err := getFile("a1", "../f1", 0, 10); err == nil {
		t.Error("a bad file ID was let through")
	}
	deleteFile("a1", "f1")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("not deleted")
	}
	for in, want := range map[string]string{"a b.png": "a_b.png", ".hidden": "hidden", "": "file", "../..": "file", "résumé.txt": "r_sum_.txt"} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Images reach Claude inline, and Codex by path; other files don't.
func TestModelImages(t *testing.T) {
	dir := t.TempDir()
	img, txt := filepath.Join(dir, "a.png"), filepath.Join(dir, "b.txt")
	testPNG(t, img)
	os.WriteFile(txt, []byte("not an image"), 0o600)
	b, _ := json.Marshal(claudeContent("look", []string{img, txt}))
	var blocks []struct {
		Type, Text string
		Source     struct {
			Type      string
			MediaType string `json:"media_type"`
		}
	}
	if json.Unmarshal(b, &blocks) != nil || len(blocks) != 2 || blocks[0].Text != "look" || blocks[1].Source.MediaType != "image/png" {
		t.Errorf("claude content = %s", b)
	}
	if c := claudeContent("plain", nil); c != "plain" {
		t.Errorf("without images = %v", c)
	}
	b, _ = json.Marshal(codexInput{"look", []string{img, txt}}.items())
	if string(b) != `[{"text":"look","type":"text"},{"path":"`+img+`","type":"localImage"}]` {
		t.Errorf("codex input = %s", b)
	}
}
