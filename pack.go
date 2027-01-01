package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"filippo.io/age"
)

// Files the human gets in a terminal, end to end encrypted: this machine
// packs them into a tar, with their SHA-256 sums in SHA256SUMS, encrypted
// with age to a key the human's browser made. The hub only passes on what it
// can't read: it reads the pack in chunks, then drops it, and the secret
// half of the key is only in the command the human copies.

const (
	maxPackFiles = 50
	maxPackTotal = 200 << 20
	packTTL      = 15 * time.Minute // a pack not read for this long is deleted
)

var packIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,40}$`)

// packFile is a file in a pack: its real path, its name in the tar, its size.
type packFile struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// packs are the packs made and not yet read, by ID.
var packs = struct {
	sync.Mutex
	m map[string]*packEntry
}{m: map[string]*packEntry{}}

type packEntry struct {
	path  string
	size  int64
	timer *time.Timer
}

// packDir is where packs wait to be read: in the user's cache, not memory.
func packDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "chit", "packs")
	return dir, os.MkdirAll(dir, 0o700)
}

// cleanPacks deletes packs left by a host that stopped before they were read
// (which no host can read now): those of a process that's gone, and any
// past their time. (Another host of this user's may be running here.)
func cleanPacks() {
	dir, err := packDir()
	if err != nil {
		return
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		// pack-PID-…, and sessions on their way here (sessions.go).
		var pid int
		if _, rest, ok := strings.Cut(e.Name(), "-"); ok {
			fmt.Sscanf(rest, "%d-", &pid)
		}
		fi, err := e.Info()
		if err != nil || pid == os.Getpid() {
			continue
		}
		if pid <= 0 || !processAlive(pid) || time.Since(fi.ModTime()) > packTTL {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// processAlive says whether a process is running.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// checkFiles resolves the files of a pack, under the viewer's rules, with
// their names in it: no two alike, nor like chit's own.
func (h *host) checkFiles(agentID string, paths []string) ([]packFile, int64, error) {
	if len(paths) == 0 {
		return nil, 0, errors.New("name the files")
	}
	if len(paths) > maxPackFiles {
		return nil, 0, fmt.Errorf("at most %d files at once", maxPackFiles)
	}
	var files []packFile
	var total int64
	taken := map[string]bool{"SHA256SUMS": true}
	seen := map[string]bool{}
	for _, p := range paths {
		real, err := h.agentFile(agentID, p)
		if err != nil {
			return nil, 0, err
		}
		if seen[real] {
			continue
		}
		seen[real] = true
		fi, err := os.Stat(real)
		if err != nil {
			return nil, 0, err
		}
		if fi.Size() > maxReadFile {
			return nil, 0, fmt.Errorf("%s is %s, more than the %s chit sends", p, sizeText(fi.Size()), sizeText(maxReadFile))
		}
		total += fi.Size()
		files = append(files, packFile{Path: real, Name: tarName(filepath.Base(real), taken), Size: fi.Size()})
	}
	if total > maxPackTotal {
		return nil, 0, fmt.Errorf("that's %s in all, more than the %s chit sends at once", sizeText(total), sizeText(maxPackTotal))
	}
	return files, total, nil
}

// tarName is a file's name in a pack: safe to extract, and not taken.
func tarName(name string, taken map[string]bool) string {
	n := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	if t := strings.TrimLeft(n, "."); t != n {
		n = "_" + t
	}
	if n == "_" || n == "" {
		n = "file"
	}
	out := n
	for k := 2; taken[out]; k++ {
		if dot := strings.LastIndex(n, "."); dot > 0 {
			out = fmt.Sprintf("%s-%d%s", n[:dot], k, n[dot:])
		} else {
			out = fmt.Sprintf("%s-%d", n, k)
		}
	}
	taken[out] = true
	return out
}

// safeFolder is the folder a pack's files go in.
func safeFolder(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, s)
	if s == "" || s[0] == '.' || len(s) > 80 {
		return "chit-files"
	}
	return s
}

// makePack packs and encrypts the files, to be read by readPack.
func (h *host) makePack(agentID, id, folder, recipient string, paths []string) (any, error) {
	if !packIDRE.MatchString(id) {
		return nil, errors.New("bad pack ID")
	}
	rcpt, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		return nil, errors.New("bad key")
	}
	files, _, err := h.checkFiles(agentID, paths)
	if err != nil {
		return nil, err
	}
	dir, err := packDir()
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("pack-%d-*", os.Getpid()))
	if err != nil {
		return nil, err
	}
	path := f.Name()
	err = writePack(f, rcpt, safeFolder(folder), files)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	var size int64
	if err == nil {
		var fi os.FileInfo
		if fi, err = os.Stat(path); err == nil {
			size = fi.Size()
		}
	}
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	packs.Lock()
	if old := packs.m[id]; old != nil {
		old.timer.Stop()
		os.Remove(old.path)
	}
	packs.m[id] = &packEntry{path: path, size: size, timer: time.AfterFunc(packTTL, func() { dropPack(id) })}
	packs.Unlock()
	return map[string]any{"size": size}, nil
}

// writePack writes the files, as a tar encrypted to rcpt, with SHA256SUMS.
func writePack(w io.Writer, rcpt age.Recipient, folder string, files []packFile) error {
	enc, err := age.Encrypt(w, rcpt)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(enc)
	var sums strings.Builder
	now := time.Now()
	for _, pf := range files {
		f, err := os.Open(pf.Path)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err == nil && fi.Size() > maxReadFile {
			err = fmt.Errorf("%s grew to %s, more than the %s chit sends", pf.Name, sizeText(fi.Size()), sizeText(maxReadFile))
		}
		if err == nil {
			err = tw.WriteHeader(&tar.Header{Name: folder + "/" + pf.Name, Mode: 0o644, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg})
		}
		if err == nil {
			hash := sha256.New()
			var n int64
			n, err = io.Copy(io.MultiWriter(tw, hash), io.LimitReader(f, fi.Size()))
			if err == nil && n < fi.Size() {
				err = fmt.Errorf("%s shrank while chit read it", pf.Name)
			}
			fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(hash.Sum(nil)), pf.Name)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	s := sums.String()
	if err := tw.WriteHeader(&tar.Header{Name: folder + "/SHA256SUMS", Mode: 0o644, Size: int64(len(s)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, s); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return enc.Close()
}

// readPack reads a chunk of a pack. (The hub reads several at once, then
// drops it.)
func readPack(id string, offset, length int64) (any, error) {
	packs.Lock()
	p := packs.m[id]
	if p != nil {
		p.timer.Reset(packTTL) // still being read, as a fork's sessions may be for long
	}
	packs.Unlock()
	if p == nil {
		return nil, errors.New("no such pack (read already, or too late)")
	}
	f, err := os.Open(p.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if length <= 0 || length > 1<<20 {
		length = 1 << 20
	}
	b := make([]byte, length)
	n, err := f.ReadAt(b, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return map[string]any{"data": base64.StdEncoding.EncodeToString(b[:n]), "size": p.size}, nil
}

// dropPack deletes a pack.
func dropPack(id string) (any, error) {
	packs.Lock()
	p := packs.m[id]
	delete(packs.m, id)
	packs.Unlock()
	if p != nil {
		p.timer.Stop()
		os.Remove(p.path)
	}
	return map[string]any{}, nil
}
