package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
)

// carry moves an export to an import as the hub does: in chunks, a few at
// once, in any order (here, backwards).
func carry(t *testing.T, id string, size int64) {
	t.Helper()
	const chunk = 1000
	var offs []int64
	for off := int64(0); off < size; off += chunk {
		offs = append(offs, off)
	}
	slices.Reverse(offs)
	for _, off := range offs {
		r, err := readPack(id, off, chunk)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := importChunk(id, off, r.(map[string]any)["data"].(string)); err != nil {
			t.Fatal(err)
		}
	}
	dropPack(id)
}

// transfer copies sessions as between two machines: a key from the one
// that gets them, a pack from the one that has them, chunks across.
func transfer(t *testing.T, runtime, from, dir string, ids []string, between func()) map[string]any {
	t.Helper()
	id := fmt.Sprintf("t%d", len(ids))
	k, err := sessionKey(id)
	if err != nil {
		t.Fatal(err)
	}
	e, err := exportSessions(id, runtime, from, k.(map[string]any)["recipient"].(string), ids)
	if err != nil {
		t.Fatal(err)
	}
	ex := e.(map[string]any)
	carry(t, id, ex["size"].(int64))
	if between != nil {
		between()
	}
	r, err := importSessions(id, ex["size"].(int64), dir)
	if err != nil {
		t.Fatal(err)
	}
	out := r.(map[string]any)
	out["export"] = ex
	return out
}

func TestClaudeSessionsCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	old := filepath.Join(home, "old project")
	dir := filepath.Join(home, "new")
	os.MkdirAll(old, 0o755)
	os.MkdirAll(dir, 0o755)

	sid := "11111111-2222-4333-8444-555555555555"
	proj := claudeProject(old)
	os.MkdirAll(filepath.Join(proj, sid, "subagents"), 0o700)
	os.MkdirAll(filepath.Join(proj, sid, "tool-results"), 0o700)
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	lines := []string{
		`{"type":"user","sessionId":"` + sid + `","cwd":` + q(old) + `,"message":{"content":"mention of \"sessionId\":\"` + sid + `\" in text"}}`,
		`{"type":"assistant","sessionId":"` + sid + `","cwd":` + q(old+"/sub") + `}`,
	}
	// The last line is still being written.
	os.WriteFile(filepath.Join(proj, sid+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"+`{"type":"user","sess`), 0o600)
	os.WriteFile(filepath.Join(proj, sid, "subagents", "agent-a.jsonl"), []byte(`{"sessionId":"`+sid+`","cwd":`+q(old)+`}`+"\n"), 0o600)
	os.WriteFile(filepath.Join(proj, sid, "tool-results", "r.txt"), []byte(`"sessionId":"`+sid+`"`), 0o600)

	check := func(t *testing.T, got map[string]any) string {
		t.Helper()
		ids := got["sessions"].(map[string]string)
		nid := ids[sid]
		if nid == "" || nid == sid || len(ids) != 1 {
			t.Fatalf("new IDs: %v", ids)
		}
		np := claudeProject(dir)
		b, err := os.ReadFile(filepath.Join(np, nid+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		want := strings.ReplaceAll(strings.Join(lines, "\n")+"\n", `"sessionId":"`+sid+`"`, `"sessionId":"`+nid+`"`)
		want = strings.ReplaceAll(want, `"cwd":`+q(old)+`,`, `"cwd":`+q(dir)+`,`)
		if string(b) != want {
			t.Errorf("transcript:\n%s\nwant:\n%s", b, want)
		}
		if !strings.Contains(string(b), `\"sessionId\":\"`+sid+`\" in text`) || !strings.Contains(string(b), q(old+"/sub")) {
			t.Errorf("changed more than the session and folder: %s", b)
		}
		b, _ = os.ReadFile(filepath.Join(np, nid, "subagents", "agent-a.jsonl"))
		if string(b) != `{"sessionId":"`+nid+`","cwd":`+q(dir)+`}`+"\n" {
			t.Errorf("subagent: %s", b)
		}
		b, _ = os.ReadFile(filepath.Join(np, nid, "tool-results", "r.txt"))
		if string(b) != `"sessionId":"`+sid+`"` {
			t.Errorf("tool result: %s", b)
		}
		// The original is as it was.
		if _, err := os.Stat(filepath.Join(proj, sid+".jsonl")); err != nil {
			t.Error(err)
		}
		return nid
	}

	t.Run("machines", func(t *testing.T) {
		got := transfer(t, "claude", old, dir, []string{sid, "99999999-0000-4000-8000-000000000000"}, nil)
		check(t, got)
		ex := got["export"].(map[string]any)
		if !slices.Equal(ex["missing"].([]string), []string{"99999999-0000-4000-8000-000000000000"}) || ex["files"] != 3 {
			t.Errorf("export: %v", ex)
		}
		// The staging files are gone.
		left, _ := filepath.Glob(filepath.Join(home, ".cache", "chit", "packs", "*"))
		if len(left) != 0 {
			t.Errorf("left behind: %v", left)
		}
		// Chit finds the copy as a session of the new folder.
		if s, n := claudeSessions(dir, 10); n != 1 || len(s) != 1 {
			t.Errorf("sessions in the new folder: %v %d", s, n)
		}
	})
	t.Run("one machine", func(t *testing.T) {
		r, err := copySessions("claude", old, dir, []string{sid})
		if err != nil {
			t.Fatal(err)
		}
		check(t, r.(map[string]any))
	})
	t.Run("same folder", func(t *testing.T) {
		// A move to a fresh machine, to a folder of the same name: only the
		// session's ID changes.
		r, err := copySessions("claude", old, old, []string{sid})
		if err != nil {
			t.Fatal(err)
		}
		nid := r.(map[string]any)["sessions"].(map[string]string)[sid]
		b, _ := os.ReadFile(filepath.Join(proj, nid+".jsonl"))
		if !strings.Contains(string(b), `"cwd":`+q(old)+`,`) || strings.Contains(string(b), `"sessionId":"`+sid+`"`) {
			t.Errorf("same folder: %s", b)
		}
	})
	t.Run("wrong key", func(t *testing.T) {
		if _, err := sessionKey("wk"); err != nil {
			t.Fatal(err)
		}
		other, _ := age.GenerateX25519Identity()
		e, err := exportSessions("wk", "claude", old, other.Recipient().String(), []string{sid})
		if err != nil {
			t.Fatal(err)
		}
		size := e.(map[string]any)["size"].(int64)
		carry(t, "wk", size)
		if _, err := importSessions("wk", size, dir); err == nil || !strings.Contains(err.Error(), "decrypt") {
			t.Errorf("imported with the wrong key: %v", err)
		}
		if _, err := importChunk("wk", 0, ""); err == nil {
			t.Error("the import is still there after it failed")
		}
	})
	t.Run("short", func(t *testing.T) {
		k, _ := sessionKey("sh")
		e, err := exportSessions("sh", "claude", old, k.(map[string]any)["recipient"].(string), []string{sid})
		if err != nil {
			t.Fatal(err)
		}
		size := e.(map[string]any)["size"].(int64)
		r, _ := readPack("sh", 0, 100)
		importChunk("sh", 0, r.(map[string]any)["data"].(string))
		if _, err := importSessions("sh", size, dir); err == nil || !strings.Contains(err.Error(), "not all") {
			t.Errorf("imported part of a pack: %v", err)
		}
		dropPack("sh")
	})
}

func TestCodexSessionsCopy(t *testing.T) {
	useFakeCodex(t)
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	src := filepath.Join(home, "src-codex")
	dst := filepath.Join(home, "dst-codex")
	t.Setenv("CODEX_HOME", src)
	old := filepath.Join(home, "old")
	dir := filepath.Join(home, "new")
	os.MkdirAll(old, 0o755)
	os.MkdirAll(dir, 0o755)

	write := func(date, id, from, extra string) string {
		p := filepath.Join(src, "sessions", strings.ReplaceAll(date, "-", "/"), "rollout-"+date+"T10-00-00-"+id+".jsonl")
		os.MkdirAll(filepath.Dir(p), 0o700)
		line, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "forked_from_id": from, "cwd": old}})
		os.WriteFile(p, append(line, []byte("\n"+`{"type":"event"}`+"\n"+extra)...), 0o600)
		return p
	}
	write("2026-05-01", "parent-1", "", "")
	write("2026-06-02", "child-1", "parent-1", `{"partial`)
	write("2026-06-03", "other-1", "", "")

	got := transfer(t, "codex", old, dir, []string{"child-1", "gone-1"}, func() { t.Setenv("CODEX_HOME", dst) })
	ex := got["export"].(map[string]any)
	if ex["files"] != 2 || !slices.Equal(ex["sessions"].([]string), []string{"child-1"}) || !slices.Equal(ex["missing"].([]string), []string{"gone-1"}) {
		t.Errorf("export: %v", ex)
	}
	// The thread and the one it was forked from are where Codex looks, with
	// a line still being written left out.
	for _, f := range []string{"2026/05/01/rollout-2026-05-01T10-00-00-parent-1.jsonl", "2026/06/02/rollout-2026-06-02T10-00-00-child-1.jsonl"} {
		b, err := os.ReadFile(filepath.Join(dst, "sessions", f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(b), `{"type":"event"}`+"\n") {
			t.Errorf("%s: %q", f, b)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(dst, "sessions", "2026", "06", "03", "*")); len(m) != 0 {
		t.Errorf("copied a thread not asked for: %v", m)
	}
	// And it's forked, in the new folder.
	nid := got["sessions"].(map[string]string)["child-1"]
	if !strings.HasPrefix(nid, "fork-") || !strings.HasSuffix(nid, "-child-1") {
		t.Fatalf("new IDs: %v", got["sessions"])
	}
	m, _ := filepath.Glob(filepath.Join(dst, "sessions", "*", "*", "*", "rollout-*-"+nid+".jsonl"))
	if len(m) != 1 {
		t.Fatalf("no fork: %v", m)
	}
	if b, _ := os.ReadFile(m[0]); !strings.Contains(string(b), `"cwd":`+func() string { b, _ := json.Marshal(dir); return string(b) }()) {
		t.Errorf("fork: %s", b)
	}

	// On one machine, the files are there already: just the fork.
	t.Setenv("CODEX_HOME", src)
	r, err := copySessions("codex", old, dir, []string{"child-1"})
	if err != nil {
		t.Fatal(err)
	}
	if nid := r.(map[string]any)["sessions"].(map[string]string)["child-1"]; !strings.HasPrefix(nid, "fork-") {
		t.Errorf("one machine: %v", r)
	}
	if m, _ := filepath.Glob(filepath.Join(src, "sessions", "*", "*", "*", "*.chit-tmp")); len(m) != 0 {
		t.Errorf("temporary files: %v", m)
	}
}

func TestValidSessionName(t *testing.T) {
	for _, c := range []struct {
		runtime, name string
		ok            bool
	}{
		{"claude", "claude/abc-1.jsonl", true},
		{"claude", "claude/abc-1/subagents/agent-a.jsonl", true},
		{"claude", "claude/abc-1/tool-results/x.txt", true},
		{"claude", "claude/../x.jsonl", false},
		{"claude", "claude/abc-1/../../x", false},
		{"claude", "claude/abc-1/./x", false},
		{"claude", "claude/abc-1//x", false},
		{"claude", "claude/.hidden.jsonl", false},
		{"claude", "codex/sessions/2026/01/02/rollout-2026-01-02T00-00-00-a.jsonl", false},
		{"claude", "other/abc.jsonl", false},
		{"codex", "codex/sessions/2026/01/02/rollout-2026-01-02T00-00-00-a.jsonl", true},
		{"codex", "codex/sessions/2026/01/03/rollout-2026-01-02T00-00-00-a.jsonl", false},
		{"codex", "codex/sessions/2026/01/02/../rollout-2026-01-02T00-00-00-a.jsonl", false},
		{"codex", "codex/sessions/2026/01/02/rollout-2026-01-02T00-00-00-a.json", false},
		{"codex", "codex/config.toml", false},
		{"codex", "claude/abc.jsonl", false},
	} {
		if got := validSessionName(c.runtime, c.name); got != c.ok {
			t.Errorf("validSessionName(%q, %q) = %v", c.runtime, c.name, got)
		}
	}
}

func TestUnpackRefusesOthers(t *testing.T) {
	// A pack with a file chit doesn't make: nothing of it is unpacked.
	key, _ := age.GenerateX25519Identity()
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "x"), []byte("x"), 0o600)
	set := sessionSet{Runtime: "claude", Dir: "/d", IDs: []string{"a"}, Files: map[string]string{"claude/a.jsonl": filepath.Join(src, "x"), "claude/../../evil": filepath.Join(src, "x")}}
	set.Names = []string{"claude/../../evil", "claude/a.jsonl"}
	var b strings.Builder
	if err := writeSessionPack(&b, key.Recipient(), set); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if _, err := unpackSessions(strings.NewReader(b.String()), key, tmp); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Errorf("unpacked it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(tmp)), "evil")); err == nil {
		t.Error("wrote outside")
	}
}

func TestPrepareDir(t *testing.T) {
	root := t.TempDir()
	h := testHost(t, root)
	got, created, err := h.prepareDir(filepath.Join(root, "a", "b"), true)
	if err != nil || !created || got != filepath.Join(root, "a", "b") {
		t.Fatalf("prepareDir: %q %v %v", got, created, err)
	}
	if fi, err := os.Stat(got); err != nil || !fi.IsDir() {
		t.Fatal("not made")
	}
	if _, created, err := h.prepareDir(got, true); err != nil || created {
		t.Errorf("there already: %v %v", created, err)
	}
	if _, _, err := h.prepareDir(filepath.Join(root, "c"), false); err == nil {
		t.Error("a missing folder, without create")
	}
	outside := filepath.Join(t.TempDir(), "x")
	if _, _, err := h.prepareDir(outside, true); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("outside the roots: %v", err)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Error("made a folder outside the roots")
	}
	// Nor through a link out of them.
	os.Symlink(t.TempDir(), filepath.Join(root, "link"))
	if _, _, err := h.prepareDir(filepath.Join(root, "link", "y"), true); err == nil {
		t.Error("made a folder through a link out of the roots")
	}
	if _, _, err := h.prepareDir("relative/x", true); err == nil {
		t.Error("a relative path")
	}
}

func TestSessionsFromAFolderThatsGone(t *testing.T) {
	// Sessions of a folder since renamed: they're not in it, so they copy.
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	root := filepath.Join(home, "work")
	os.MkdirAll(filepath.Join(root, "renamed"), 0o755)
	h := testHost(t, root)
	gone := filepath.Join(root, "old-name")
	transcriptAt := filepath.Join(claudeProject(gone), "abc.jsonl")
	os.MkdirAll(filepath.Dir(transcriptAt), 0o700)
	os.WriteFile(transcriptAt, []byte(`{"sessionId":"abc","cwd":"`+gone+`"}`+"\n"), 0o600)
	r, err := h.rpc("copy_sessions", json.RawMessage(fmt.Sprintf(`{"runtime":"claude","from":%q,"dir":%q,"sessions":["abc"]}`, gone, filepath.Join(root, "renamed"))))
	if err != nil {
		t.Fatal(err)
	}
	nid := r.(map[string]any)["sessions"].(map[string]string)["abc"]
	b, err := os.ReadFile(filepath.Join(claudeProject(filepath.Join(root, "renamed")), nid+".jsonl"))
	if err != nil || !strings.Contains(string(b), `"cwd":"`+filepath.Join(root, "renamed")+`"`) {
		t.Errorf("copy: %s %v", b, err)
	}
	// But not from outside the roots.
	if _, err := h.rpc("copy_sessions", json.RawMessage(fmt.Sprintf(`{"runtime":"claude","from":"/elsewhere/x","dir":%q,"sessions":["abc"]}`, filepath.Join(root, "renamed")))); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("from outside the roots: %v", err)
	}
}
