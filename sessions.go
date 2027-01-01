package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
)

// An agent's saved sessions, copied to another folder, on this machine or
// another: for forking an agent, or moving it. The machine that gets them
// makes a key (sessionKey); the machine that has them packs them, gzipped
// and encrypted with age to that key (exportSessions), to be read in chunks
// like the files of a pack (pack.go); the hub carries the chunks across
// without being able to read them (importChunk); and the machine that gets
// them unpacks them and files them under the new folder (importSessions).
// On one machine, copySessions does it all at once.
//
// They're copies, filed as new sessions: Claude Code's under new IDs, with
// their folder changed, and Codex's forked into new threads (a fork needs
// the thread it's forked from, and that its own, so those go with it). The
// originals stay as they were.

const (
	maxSessionFiles = 20000
	maxSessionTotal = 8 << 30 // before compression
	sessionManifest = "chit-sessions.json"
)

// sessionIDRE is a session's ID: Claude Code's and Codex's are UUIDs.
var sessionIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,79}$`)

// codexRolloutRE is the name of a Codex thread's file, with its date and ID.
var codexRolloutRE = regexp.MustCompile(`^rollout-(\d{4})-(\d{2})-(\d{2})T[0-9-]+-([A-Za-z0-9-]{1,80})\.jsonl$`)

// sessionSet is the sessions to copy: each file by its name in the pack
// ("claude/ID.jsonl", "claude/ID/...", "codex/sessions/YYYY/MM/DD/rollout-…")
// and where to read it.
type sessionSet struct {
	Runtime string            `json:"runtime"`
	Dir     string            `json:"dir"` // the folder they were in
	IDs     []string          `json:"ids"` // those found, in the order asked
	Files   map[string]string `json:"-"`
	Names   []string          `json:"files"` // the names, sorted
}

func codexHome() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".codex"
	}
	return filepath.Join(home, ".codex")
}

// collectSessions finds the files of the sessions with ids, started in dir.
// Those it can't find are missing.
func collectSessions(runtime, dir string, ids []string) (set sessionSet, missing []string, total int64, err error) {
	set = sessionSet{Runtime: runtime, Dir: dir, IDs: []string{}, Files: map[string]string{}}
	seen := map[string]bool{}
	var want []string
	for _, id := range ids {
		if !sessionIDRE.MatchString(id) {
			return set, nil, 0, fmt.Errorf("bad session ID %q", id)
		}
		if !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	switch runtime {
	case "claude":
		proj := claudeProject(dir)
		for _, id := range want {
			main := filepath.Join(proj, id+".jsonl")
			if fi, err := os.Stat(main); err != nil || !fi.Mode().IsRegular() {
				missing = append(missing, id)
				continue
			}
			set.IDs = append(set.IDs, id)
			set.Files["claude/"+id+".jsonl"] = main
			// Its folder: subagents' transcripts, tool results and the like.
			sub := filepath.Join(proj, id)
			filepath.WalkDir(sub, func(p string, d fs.DirEntry, err error) error {
				if err != nil || !d.Type().IsRegular() {
					return nil
				}
				rel, err := filepath.Rel(sub, p)
				if err == nil && safeRel(rel) {
					set.Files["claude/"+id+"/"+filepath.ToSlash(rel)] = p
				}
				return nil
			})
		}
	case "codex":
		if len(want) == 0 {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// Codex finds its threads wherever it runs: in the folder, if it's
		// still there.
		cwd := dir
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			cwd, _ = os.UserHomeDir()
		}
		c, err := startCodexClient(ctx, cwd)
		if err != nil {
			return set, nil, 0, err
		}
		defer c.close()
		for _, id := range want {
			files, err := codexLineage(ctx, c, id)
			if err != nil {
				missing = append(missing, id)
				continue
			}
			set.IDs = append(set.IDs, id)
			for name, p := range files {
				set.Files[name] = p
			}
		}
	default:
		return set, nil, 0, fmt.Errorf("unknown runtime %q", runtime)
	}
	if len(set.Files) > maxSessionFiles {
		return set, nil, 0, fmt.Errorf("those sessions have %d files, more than the %d chit copies", len(set.Files), maxSessionFiles)
	}
	for name, p := range set.Files {
		fi, err := os.Stat(p)
		if err != nil {
			return set, nil, 0, err
		}
		total += fi.Size()
		set.Names = append(set.Names, name)
	}
	sort.Strings(set.Names)
	if total > maxSessionTotal {
		return set, nil, 0, fmt.Errorf("those sessions are %s, more than the %s chit copies", sizeText(total), sizeText(maxSessionTotal))
	}
	return set, missing, total, nil
}

// codexLineage finds the file of a Codex thread, and those of the threads it
// was forked from, which it needs.
func codexLineage(ctx context.Context, c *codexClient, id string) (map[string]string, error) {
	files := map[string]string{}
	for cur := id; cur != ""; {
		if len(files) >= 100 {
			return nil, errors.New("too many forks back")
		}
		var r struct {
			Thread struct {
				Path         string `json:"path"`
				ForkedFromID string `json:"forkedFromId"`
			} `json:"thread"`
		}
		if err := c.call(ctx, "thread/read", map[string]any{"threadId": cur}, &r); err != nil {
			return nil, err
		}
		p := r.Thread.Path
		if p == "" {
			p = findCodexRollout(cur)
		}
		name, ok := codexName(p)
		if !ok {
			return nil, fmt.Errorf("can't find the file of thread %s", cur)
		}
		if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("the file of thread %s is gone", cur)
		}
		if _, dup := files[name]; dup {
			break
		}
		files[name] = p
		cur = r.Thread.ForkedFromID
	}
	return files, nil
}

// findCodexRollout looks for a thread's file where Codex keeps them.
func findCodexRollout(id string) string {
	for _, d := range []string{"sessions", "archived_sessions"} {
		for _, pat := range []string{"*/*/*/rollout-*-" + id + ".jsonl", "rollout-*-" + id + ".jsonl"} {
			if m, _ := filepath.Glob(filepath.Join(codexHome(), d, pat)); len(m) > 0 {
				return m[0]
			}
		}
	}
	return ""
}

// codexName is a Codex thread file's name in a pack: where it goes under
// Codex's folder, sessions/YYYY/MM/DD/ by the date in its name, which is
// where Codex looks for it.
func codexName(p string) (string, bool) {
	m := codexRolloutRE.FindStringSubmatch(filepath.Base(p))
	if m == nil {
		return "", false
	}
	return fmt.Sprintf("codex/sessions/%s/%s/%s/%s", m[1], m[2], m[3], m[0]), true
}

// safeRel says whether a relative path stays where it's put.
func safeRel(rel string) bool {
	rel = filepath.ToSlash(rel)
	if rel == "" || rel == "." || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsFunc(part, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return false
		}
	}
	return true
}

// validSessionName says whether a name in a pack is one chit makes, for the
// runtime: nothing else is unpacked.
func validSessionName(runtime, name string) bool {
	switch runtime {
	case "claude":
		rest, ok := strings.CutPrefix(name, "claude/")
		if !ok {
			return false
		}
		if id, ok := strings.CutSuffix(rest, ".jsonl"); ok && !strings.Contains(id, "/") {
			return sessionIDRE.MatchString(id)
		}
		id, sub, ok := strings.Cut(rest, "/")
		return ok && sessionIDRE.MatchString(id) && safeRel(sub)
	case "codex":
		parts := strings.Split(name, "/")
		if len(parts) != 6 || parts[0] != "codex" || parts[1] != "sessions" {
			return false
		}
		m := codexRolloutRE.FindStringSubmatch(parts[5])
		return m != nil && parts[2] == m[1] && parts[3] == m[2] && parts[4] == m[3]
	}
	return false
}

// completeLines is how much of a transcript to copy: all of it but a line
// still being written, as when its agent is at work.
func completeLines(f *os.File, size int64) int64 {
	const step = 64 << 10
	buf := make([]byte, step)
	for end := size; end > 0; {
		start := max(0, end-step)
		n, err := f.ReadAt(buf[:end-start], start)
		if err != nil && !errors.Is(err, io.EOF) {
			return size
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			return start + int64(i) + 1
		}
		end = start
	}
	return 0
}

// openSession opens a file to copy, with how much of it to copy.
func openSession(p string) (*os.File, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	size := fi.Size()
	if strings.HasSuffix(p, ".jsonl") {
		size = completeLines(f, size)
	}
	return f, size, nil
}

// writeSessionPack writes the sessions as a tar, gzipped and encrypted to
// rcpt, with what they are in chit-sessions.json, first.
func writeSessionPack(w io.Writer, rcpt age.Recipient, set sessionSet) error {
	enc, err := age.Encrypt(w, rcpt)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(enc)
	tw := tar.NewWriter(zw)
	now := time.Now()
	m, _ := json.Marshal(set)
	if err := tw.WriteHeader(&tar.Header{Name: sessionManifest, Mode: 0o600, Size: int64(len(m)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(m); err != nil {
		return err
	}
	for _, name := range set.Names {
		f, size, err := openSession(set.Files[name])
		if err != nil {
			return err
		}
		err = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, ModTime: now, Typeflag: tar.TypeReg})
		if err == nil {
			_, err = io.Copy(tw, io.NewSectionReader(f, 0, size))
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return enc.Close()
}

// exportSessions packs sessions for another machine, to read with readPack.
func exportSessions(id, runtime, dir, recipient string, ids []string) (any, error) {
	if !packIDRE.MatchString(id) {
		return nil, errors.New("bad pack ID")
	}
	rcpt, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		return nil, errors.New("bad key")
	}
	set, missing, total, err := collectSessions(runtime, dir, ids)
	if err != nil {
		return nil, err
	}
	pd, err := packDir()
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(pd, fmt.Sprintf("pack-%d-*", os.Getpid()))
	if err != nil {
		return nil, err
	}
	path := f.Name()
	err = writeSessionPack(f, rcpt, set)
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
	return map[string]any{"size": size, "total": total, "sessions": set.IDs, "missing": orEmpty(missing), "files": len(set.Names)}, nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---------- the machine that gets them ----------

// imports are the sessions on their way here, by ID: the key they're
// encrypted to, and the file the chunks go in.
var imports = struct {
	sync.Mutex
	m map[string]*importEntry
}{m: map[string]*importEntry{}}

type importEntry struct {
	key   *age.X25519Identity
	path  string
	timer *time.Timer
}

// sessionKey makes the key for sessions on their way here, and returns its
// public half, for the machine that packs them.
func sessionKey(id string) (any, error) {
	if !packIDRE.MatchString(id) {
		return nil, errors.New("bad import ID")
	}
	key, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, err
	}
	pd, err := packDir()
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(pd, fmt.Sprintf("import-%d-*", os.Getpid()))
	if err != nil {
		return nil, err
	}
	f.Close()
	imports.Lock()
	if old := imports.m[id]; old != nil {
		old.timer.Stop()
		os.Remove(old.path)
	}
	imports.m[id] = &importEntry{key: key, path: f.Name(), timer: time.AfterFunc(packTTL, func() { dropImport(id) })}
	imports.Unlock()
	return map[string]any{"recipient": key.Recipient().String()}, nil
}

// importChunk writes a chunk of the pack where it goes: the hub may send a
// few at once, in any order.
func importChunk(id string, offset int64, data string) (any, error) {
	imports.Lock()
	e := imports.m[id]
	if e != nil {
		e.timer.Reset(packTTL) // still coming
	}
	imports.Unlock()
	if e == nil {
		return nil, errors.New("no such import (finished already, or too late)")
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, errors.New("bad chunk")
	}
	if offset < 0 || offset+int64(len(b)) > maxSessionTotal {
		return nil, errors.New("bad offset")
	}
	f, err := os.OpenFile(e.path, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	_, err = f.WriteAt(b, offset)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// dropImport forgets sessions on their way here.
func dropImport(id string) (any, error) {
	imports.Lock()
	e := imports.m[id]
	delete(imports.m, id)
	imports.Unlock()
	if e != nil {
		e.timer.Stop()
		os.Remove(e.path)
	}
	return map[string]any{}, nil
}

// importSessions unpacks the sessions that came and files them in dir,
// which is already checked. It returns the new ID of each.
func importSessions(id string, size int64, dir string) (any, error) {
	imports.Lock()
	e := imports.m[id]
	imports.Unlock()
	if e == nil {
		return nil, errors.New("no such import (finished already, or too late)")
	}
	defer dropImport(id)
	f, err := os.Open(e.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() != size {
		return nil, errors.New("not all of the sessions came")
	}
	tmp, err := os.MkdirTemp(filepath.Dir(e.path), fmt.Sprintf("unpack-%d-*", os.Getpid()))
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	set, err := unpackSessions(f, e.key, tmp)
	if err != nil {
		return nil, err
	}
	ids, err := installSessions(set, dir)
	if err != nil {
		return nil, err
	}
	return map[string]any{"sessions": ids}, nil
}

// unpackSessions decrypts and unpacks a pack of sessions into tmp.
func unpackSessions(r io.Reader, key age.Identity, tmp string) (sessionSet, error) {
	var set sessionSet
	dec, err := age.Decrypt(r, key)
	if err != nil {
		return set, fmt.Errorf("can't decrypt the sessions: %w", err)
	}
	zr, err := gzip.NewReader(dec)
	if err != nil {
		return set, err
	}
	tr := tar.NewReader(zr)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != sessionManifest || hdr.Size > 16<<20 {
		return set, errors.New("not a pack of sessions")
	}
	if err := json.NewDecoder(io.LimitReader(tr, hdr.Size)).Decode(&set); err != nil {
		return set, errors.New("not a pack of sessions")
	}
	if set.Runtime != "claude" && set.Runtime != "codex" {
		return set, fmt.Errorf("unknown runtime %q", set.Runtime)
	}
	for _, id := range set.IDs {
		if !sessionIDRE.MatchString(id) {
			return set, fmt.Errorf("bad session ID %q", id)
		}
	}
	set.Files = map[string]string{}
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return set, err
		}
		if hdr.Typeflag != tar.TypeReg || !validSessionName(set.Runtime, hdr.Name) || set.Files[hdr.Name] != "" {
			return set, fmt.Errorf("unexpected %q in the sessions", hdr.Name)
		}
		if total += hdr.Size; total > maxSessionTotal || len(set.Files) >= maxSessionFiles {
			return set, errors.New("the sessions are too large")
		}
		p := filepath.Join(tmp, filepath.FromSlash(hdr.Name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return set, err
		}
		out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return set, err
		}
		_, err = io.Copy(out, io.LimitReader(tr, hdr.Size))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return set, err
		}
		set.Files[hdr.Name] = p
	}
	return set, nil
}

// installSessions files the sessions in dir, as new ones, and returns the
// new ID of each. (The originals may be on this machine: it leaves them.)
func installSessions(set sessionSet, dir string) (map[string]string, error) {
	ids := map[string]string{}
	switch set.Runtime {
	case "claude":
		proj := claudeProject(dir)
		if err := os.MkdirAll(proj, 0o700); err != nil {
			return nil, err
		}
		for _, old := range set.IDs {
			src := set.Files["claude/"+old+".jsonl"]
			if src == "" {
				continue
			}
			nid := newUUID()
			r := claudeRewriter(old, nid, set.Dir, dir)
			if err := copySessionFile(src, filepath.Join(proj, nid+".jsonl"), r); err != nil {
				return nil, err
			}
			prefix := "claude/" + old + "/"
			for name, p := range set.Files {
				rel, ok := strings.CutPrefix(name, prefix)
				if !ok || !safeRel(rel) {
					continue
				}
				dst := filepath.Join(proj, nid, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					return nil, err
				}
				rw := r
				if !strings.HasSuffix(name, ".jsonl") {
					rw = nil
				}
				if err := copySessionFile(p, dst, rw); err != nil {
					return nil, err
				}
			}
			ids[old] = nid
		}
	case "codex":
		// Codex's files go where Codex looks for them, unless they're there
		// already; then each thread is forked into a new one, in dir.
		home := codexHome()
		for name, p := range set.Files {
			rel, ok := strings.CutPrefix(name, "codex/")
			if !ok || !validSessionName("codex", name) {
				continue
			}
			dst := filepath.Join(home, filepath.FromSlash(rel))
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return nil, err
			}
			if err := copySessionFile(p, dst, nil); err != nil {
				return nil, err
			}
		}
		if len(set.IDs) == 0 {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		c, err := startCodexClient(ctx, dir)
		if err != nil {
			return nil, err
		}
		defer c.close()
		for _, old := range set.IDs {
			var r struct {
				Thread struct {
					ID string `json:"id"`
				} `json:"thread"`
			}
			if err := c.call(ctx, "thread/fork", map[string]any{"threadId": old, "cwd": dir, "excludeTurns": true}, &r); err != nil {
				return nil, fmt.Errorf("codex couldn't fork thread %s: %w", old, err)
			}
			if r.Thread.ID == "" {
				return nil, fmt.Errorf("codex couldn't fork thread %s", old)
			}
			ids[old] = r.Thread.ID
		}
	default:
		return nil, fmt.Errorf("unknown runtime %q", set.Runtime)
	}
	return ids, nil
}

// claudeRewriter changes a line of a Claude Code transcript for its copy:
// its session ID, and its folder. (Claude Code writes its JSON compactly.)
func claudeRewriter(old, nid, oldDir, dir string) func([]byte) []byte {
	type pair struct{ from, to []byte }
	var pairs []pair
	q := func(s string) []byte { b, _ := json.Marshal(s); return b }
	pairs = append(pairs, pair{append([]byte(`"sessionId":`), q(old)...), append([]byte(`"sessionId":`), q(nid)...)})
	if oldDir != "" && oldDir != dir {
		pairs = append(pairs, pair{append([]byte(`"cwd":`), q(oldDir)...), append([]byte(`"cwd":`), q(dir)...)})
	}
	return func(line []byte) []byte {
		for _, p := range pairs {
			if bytes.Contains(line, p.from) {
				line = bytes.ReplaceAll(line, p.from, p.to)
			}
		}
		return line
	}
}

// copySessionFile copies a session's file, changing each line with rewrite
// if there is one, and leaving out a line still being written.
func copySessionFile(src, dst string, rewrite func([]byte) []byte) error {
	in, size, err := openSession(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".chit-tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	r := io.NewSectionReader(in, 0, size)
	if rewrite == nil {
		_, err = io.Copy(out, r)
	} else {
		br := bufio.NewReaderSize(r, 256<<10)
		bw := bufio.NewWriterSize(out, 256<<10)
		for err == nil {
			var line []byte
			line, err = br.ReadBytes('\n')
			if len(line) > 0 {
				if _, werr := bw.Write(rewrite(line)); werr != nil {
					err = werr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			err = nil
		}
		if ferr := bw.Flush(); err == nil {
			err = ferr
		}
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// copySessions copies sessions from one folder to another, on this machine.
func copySessions(runtime, from, dir string, ids []string) (any, error) {
	set, missing, _, err := collectSessions(runtime, from, ids)
	if err != nil {
		return nil, err
	}
	nids, err := installSessions(set, dir)
	if err != nil {
		return nil, err
	}
	return map[string]any{"sessions": nids, "missing": orEmpty(missing)}, nil
}

// ---------- the folder ----------

// sessionsDir is the folder sessions to copy were started in. It may be gone
// (renamed, say: the sessions aren't kept in it), but it must be one this
// machine runs agents in.
func (h *host) sessionsDir(dir string) (string, error) {
	if real, err := h.checkDir(dir); err == nil {
		return real, nil
	}
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(dir, "~"); ok && home != "" {
		dir = home + rest
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%s is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	for _, root := range h.cfg.Roots {
		rs := []string{filepath.Clean(root)}
		if r, err := filepath.EvalSymlinks(root); err == nil {
			rs = append(rs, r)
		}
		for _, r := range rs {
			if dir == r || strings.HasPrefix(dir, r+string(filepath.Separator)) {
				return dir, nil
			}
		}
	}
	return "", fmt.Errorf("%s is outside the folders this machine allows: %s", dir, strings.Join(h.cfg.Roots, ", "))
}

// prepareDir checks the folder an agent goes to, making it if it's missing
// and create is set; like checkDir, it must be inside one of the roots.
func (h *host) prepareDir(dir string, create bool) (string, bool, error) {
	if real, err := h.checkDir(dir); err == nil {
		return real, false, nil
	} else if !create {
		return "", false, err
	}
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(dir, "~"); ok && home != "" {
		dir = home + rest
	}
	if !filepath.IsAbs(dir) {
		return "", false, fmt.Errorf("%s is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	// The nearest folder that's there must be in a root, and so the rest.
	var rest []string
	base := dir
	for {
		if _, err := os.Lstat(base); err == nil {
			break
		}
		parent := filepath.Dir(base)
		if parent == base {
			return "", false, fmt.Errorf("%s is not a folder", dir)
		}
		rest = append([]string{filepath.Base(base)}, rest...)
		base = parent
	}
	real, err := h.checkDir(base)
	if err != nil {
		return "", false, err
	}
	target := filepath.Join(append([]string{real}, rest...)...)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return "", false, err
	}
	real, err = h.checkDir(target)
	return real, true, err
}
