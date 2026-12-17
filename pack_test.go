package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
)

func TestPack(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	h := testHost(t, root, home)
	proj := filepath.Join(root, "proj")
	os.MkdirAll(filepath.Join(proj, "sub"), 0o755)
	big := bytes.Repeat([]byte("0123456789abcdef"), 200_000) // 3.2 MB, several chunks
	os.WriteFile(filepath.Join(proj, "tool.pyz"), big, 0o644)
	os.WriteFile(filepath.Join(proj, "notes.md"), []byte("# notes\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "sub", "notes.md"), []byte("other notes\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "SHA256SUMS"), []byte("the agent's own\n"), 0o644)
	os.WriteFile(filepath.Join(proj, ".env"), []byte("TOKEN=x"), 0o600)
	h.upsert(agentConfig{ID: "a1", Name: "x", Runtime: "claude", Dir: proj})

	// Checked: real paths, names in the tar, sizes.
	files, total, err := h.checkFiles("a1", []string{"tool.pyz", "notes.md", "sub/notes.md", "SHA256SUMS", "./tool.pyz"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, " "); got != "tool.pyz notes.md notes-2.md SHA256SUMS-2" {
		t.Errorf("names = %s", got)
	}
	if total != int64(len(big))+8+12+16 {
		t.Errorf("total = %d", total)
	}
	for _, c := range []struct {
		paths []string
		want  string
	}{
		{[]string{"notes.md", ".env"}, "credentials"},
		{[]string{"/etc/passwd"}, "outside"},
		{[]string{"missing"}, "doesn't exist"},
		{nil, "name the files"},
		{make([]string, 51), "at most 50"},
	} {
		if _, _, err := h.checkFiles("a1", c.paths); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.paths, err, c.want)
		}
	}

	// Packed, encrypted to the browser's key, read in chunks.
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.makePack("a1", "link-1", "chit-x-12345678", "age1notakey", []string{"notes.md"}); err == nil {
		t.Error("packed to a bad key")
	}
	r, err := h.makePack("a1", "link-1", "chit-x-12345678", id.Recipient().String(), []string{"tool.pyz", "notes.md", "sub/notes.md", "SHA256SUMS"})
	if err != nil {
		t.Fatal(err)
	}
	size := r.(map[string]any)["size"].(int64)
	var enc []byte
	for off := int64(0); off < size; {
		c, err := readPack("link-1", off, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := base64.StdEncoding.DecodeString(c.(map[string]any)["data"].(string))
		enc = append(enc, b...)
		off += int64(len(b))
	}
	if bytes.Contains(enc, []byte("# notes")) || bytes.Contains(enc, []byte("0123456789abcdef")) {
		t.Error("the pack isn't encrypted")
	}
	dropPack("link-1")
	if _, err := readPack("link-1", 0, 10); err == nil {
		t.Error("a dropped pack is still there")
	}
	if ents, _ := os.ReadDir(filepath.Join(home, ".cache", "chit", "packs")); len(ents) != 0 {
		t.Errorf("%d packs left on disk", len(ents))
	}
	other, _ := age.GenerateX25519Identity()
	if _, err := age.Decrypt(bytes.NewReader(enc), other); err == nil {
		t.Error("another key decrypted the pack")
	}
	dec, err := age.Decrypt(bytes.NewReader(enc), id)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	tr := tar.NewReader(dec)
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[hd.Name] = b
	}
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	want := map[string][]byte{
		"chit-x-12345678/tool.pyz":     big,
		"chit-x-12345678/notes.md":     []byte("# notes\n"),
		"chit-x-12345678/notes-2.md":   []byte("other notes\n"),
		"chit-x-12345678/SHA256SUMS-2": []byte("the agent's own\n"),
		"chit-x-12345678/SHA256SUMS": []byte(fmt.Sprintf("%s  tool.pyz\n%s  notes.md\n%s  notes-2.md\n%s  SHA256SUMS-2\n",
			sum(big), sum([]byte("# notes\n")), sum([]byte("other notes\n")), sum([]byte("the agent's own\n")))),
	}
	if len(got) != len(want) {
		t.Errorf("the tar has %d files, want %d", len(got), len(want))
	}
	for name, b := range want {
		if !bytes.Equal(got[name], b) {
			t.Errorf("%s = %.80q", name, got[name])
		}
	}

	// Dropped unread.
	if _, err := h.makePack("a1", "link-2", "../evil", id.Recipient().String(), []string{"notes.md"}); err != nil {
		t.Fatal(err)
	}
	dropPack("link-2")
	if _, err := readPack("link-2", 0, 10); err == nil {
		t.Error("read a dropped pack")
	}
}

func TestTarNames(t *testing.T) {
	for in, want := range map[string]string{"..": "file", ".hidden": "_hidden", "a\nb": "a_b", "": "file", "SHA256SUMS": "SHA256SUMS-2", "x.tar.gz": "x.tar.gz"} {
		if got := tarName(in, map[string]bool{"SHA256SUMS": true}); got != want {
			t.Errorf("tarName(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"../evil": "chit-files", ".x": "chit-files", "chit-x-1": "chit-x-1", "a b/c": "a_b_c"} {
		if got := safeFolder(in); got != want {
			t.Errorf("safeFolder(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanPacks(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := packDir()
	if err != nil {
		t.Fatal(err)
	}
	mine := fmt.Sprintf("pack-%d-1", os.Getpid())
	gone := "pack-999999999-1" // no such process
	alive := fmt.Sprintf("pack-%d-1", os.Getppid())
	for _, n := range []string{mine, gone, alive, "stray"} {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600)
	}
	cleanPacks()
	var left []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		left = append(left, e.Name())
	}
	want := []string{mine, alive}
	slices.Sort(want)
	if got, want := strings.Join(left, " "), strings.Join(want, " "); got != want {
		t.Errorf("left %s, want %s", got, want)
	}
}
