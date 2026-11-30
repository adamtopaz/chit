package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	idA = "aaaa1111-0000-4000-8000-000000000000" // in /work/proj, with a title
	idB = "bbbb0000-0000-4000-8000-000000000000" // in /work/proj, older, untitled
	idC = "aaaa2222-0000-4000-8000-000000000000" // in /work/other
)

// fakeClaude makes a Claude Code home with a few transcripts, and returns it.
func fakeClaude(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	write := func(dir, id string, age time.Duration, lines ...string) {
		path := filepath.Join(claudeProject(dir), id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mtime := time.Now().Add(-age)
		os.Chtimes(path, mtime, mtime)
	}
	// Long enough that its start and end are read separately.
	filler := strings.Repeat(`{"type":"mode","mode":"normal"}`+"\n", 2*transcriptTail/32)
	write("/work/proj", idA, time.Minute,
		`{"type":"mode"}`,
		`{"type":"user","cwd":"/work/proj","message":{"content":"<command-name>/clear</command-name>"}}`,
		strings.TrimSuffix(filler, "\n"),
		`{"type":"user","cwd":"/work/proj","message":{"content":"Fix the build"}}`,
		`{"type":"assistant","cwd":"/work/proj","message":{"content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Done:   the build\n is green."}]}}`,
		`{"type":"user","cwd":"/work/proj","message":{"content":[{"type":"tool_result","content":"ok"}]}}`,
		`{"type":"ai-title","aiTitle":"Fix the build"}`,
		`{"type":"user","isSidechain":true,"message":{"content":"from a subagent"}}`,
		`{"type":"user","isMeta":true,"message":{"content":"meta"}}`,
		`{"type":"user","message":{"content":"Thanks"}}`,
		`{"type":"custom-title","customTitle":"Build fixes"}`,
		`not json`,
	)
	write("/work/proj", idB, time.Hour,
		`{"type":"user","cwd":"/work/proj","message":{"content":"hello"}}`)
	write("/work/chatty", "9999aaaa-0000-4000-8000-000000000000", time.Hour,
		`{"type":"user","cwd":"/work/chatty","message":{"content":"Question"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"one"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"two"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"three"}]}}`)
	write("/work/other", idC, 2*time.Hour,
		`{"type":"user","cwd":"/work/other","message":{"content":"elsewhere"}}`)
	return home
}

func TestClaudeProject(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/c")
	for dir, want := range map[string]string{
		"/home/adam/projects/autoformalization-MilnorAlgDep": "-home-adam-projects-autoformalization-MilnorAlgDep",
		"/tmp/claude-1000/x.y_z":                             "-tmp-claude-1000-x-y-z",
	} {
		if got := claudeProject(dir); got != filepath.Join("/c/projects", want) {
			t.Errorf("claudeProject(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestClaudeSessions(t *testing.T) {
	fakeClaude(t)
	sessions, total := claudeSessions("/work/proj", 9)
	if total != 2 || len(sessions) != 2 || sessions[0].ID != idA || sessions[1].ID != idB {
		t.Fatalf("sessions in /work/proj = %+v (of %d)", sessions, total)
	}
	a := sessions[0]
	if a.Dir != "/work/proj" || a.Title != "Build fixes" {
		t.Errorf("session A: dir %q, title %q", a.Dir, a.Title)
	}
	want := []string{"you: Fix the build", "claude: Done: the build is green.", "you: Thanks"}
	if !slices.Equal(a.Recent, want) {
		t.Errorf("session A's recent messages = %q, want %q", a.Recent, want)
	}
	if b := sessions[1]; b.Title != "" || !slices.Equal(b.Recent, []string{"you: hello"}) {
		t.Errorf("session B = %+v", b)
	}
	chatty, _ := claudeSessions("/work/chatty", 9)
	if want := []string{"you: Question", "claude: two", "claude: three"}; len(chatty) != 1 || !slices.Equal(chatty[0].Recent, want) {
		t.Errorf("a session with a long reply = %+v, want recent %q", chatty, want)
	}
	if sessions, total := claudeSessions("/work/proj", 1); len(sessions) != 1 || total != 2 {
		t.Errorf("limited to 1: %d sessions of %d", len(sessions), total)
	}
	if got := claudeRuntime.currentTitle(idA, "/work/proj"); got != "Build fixes" {
		t.Errorf("currentTitle = %q", got)
	}

	if found := claudeFind("aaaa"); len(found) != 2 {
		t.Errorf("find aaaa = %d sessions, want 2", len(found))
	}
	if found := claudeFind("aaaa2"); len(found) != 1 || found[0].ID != idC || found[0].Dir != "/work/other" {
		t.Errorf("find aaaa2 = %+v", found)
	}
}

func TestChooseSession(t *testing.T) {
	fakeClaude(t)
	const unsaved = "cccc0000-0000-4000-8000-000000000000"
	agents := []Agent{
		{ID: idA, Name: "builder", Runtime: "claude", Host: "laptop", Dir: "/work/proj"},
		{ID: unsaved, Runtime: "claude", Host: "laptop", Dir: "/work/new", Title: "never prompted"},
		{ID: "dddd0000", Runtime: "claude", Host: "desktop", Dir: "/x"},
		{ID: "eeee0000", Runtime: "codex", Host: "laptop", Dir: "/x"},
	}
	choose := func(ref string) (session, bool, error) {
		return chooseSession(ref, "claude", claudeRuntime, "/here", "laptop", agents)
	}

	s, exists, err := choose("new")
	if err != nil || exists || s.Dir != "/here" || !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(s.ID) {
		t.Errorf("new = %+v, %v, %v", s, exists, err)
	}
	for _, ref := range []string{"builder", idA, "aaaa1", "AAAA1111"} {
		if s, exists, err := choose(ref); err != nil || !exists || s.ID != idA || s.Dir != "/work/proj" {
			t.Errorf("%s = %+v, %v, %v; want session A", ref, s, exists, err)
		}
	}
	if s, exists, err := choose(unsaved); err != nil || exists || s.ID != unsaved || s.Dir != "/work/new" {
		t.Errorf("a registered session with no transcript = %+v, %v, %v", s, exists, err)
	}
	for ref, want := range map[string]string{
		"aaaa":      "2 sessions",
		"dddd0000":  "is on desktop",
		"eeee0000":  "codex session",
		"ffff":      "no Claude Code session",
		"bad name!": "invalid session",
	} {
		if _, _, err := choose(ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want one containing %q", ref, err, want)
		}
	}

	// With no session given and nothing saved in the directory, it starts a new one.
	if s, exists, err := chooseSession("", "claude", claudeRuntime, "/empty", "laptop", nil); err != nil || exists || s.Dir != "/empty" {
		t.Errorf("no sessions here = %+v, %v, %v", s, exists, err)
	}
}

func TestClaudeAddHook(t *testing.T) {
	hookOf := func(args []string) (map[string]any, []string) {
		t.Helper()
		if len(args) < 2 || args[0] != "--settings" {
			t.Fatalf("args = %q, want --settings first", args)
		}
		var settings map[string]any
		if err := json.Unmarshal([]byte(args[1]), &settings); err != nil {
			t.Fatal(err)
		}
		return settings, args[2:]
	}
	commands := func(settings map[string]any) []string {
		var cmds []string
		for _, m := range settings["hooks"].(map[string]any)["SessionStart"].([]any) {
			for _, h := range m.(map[string]any)["hooks"].([]any) {
				cmds = append(cmds, h.(map[string]any)["command"].(string))
			}
		}
		return cmds
	}

	args, err := claudeAddHook("/bin/it's chit", []string{"--model", "opus"})
	if err != nil {
		t.Fatal(err)
	}
	settings, rest := hookOf(args)
	if want := []string{`'/bin/it'\''s chit' hook claude`}; !slices.Equal(commands(settings), want) || !slices.Equal(rest, []string{"--model", "opus"}) {
		t.Errorf("without --settings: hooks %q, rest %q", commands(settings), rest)
	}

	// The user's own settings, given inline or in a file, keep their hooks and
	// gain chit's; only the last --settings counts, as in Claude Code.
	file := filepath.Join(t.TempDir(), "s.json")
	os.WriteFile(file, []byte(`{"model":"opus","hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"mine"}]}]}}`), 0o600)
	for _, user := range [][]string{
		{"--settings", `{"ignored":true}`, "--settings", file, "-p", "hi"},
		{"--settings={\"model\":\"opus\",\"hooks\":{\"SessionStart\":[{\"hooks\":[{\"type\":\"command\",\"command\":\"mine\"}]}]}}", "-p", "hi"},
	} {
		args, err := claudeAddHook("chit", user)
		if err != nil {
			t.Fatal(err)
		}
		settings, rest := hookOf(args)
		if got := commands(settings); !slices.Equal(got, []string{"mine", "'chit' hook claude"}) || settings["model"] != "opus" || settings["ignored"] != nil {
			t.Errorf("%q: settings %v", user, settings)
		}
		if !slices.Equal(rest, []string{"-p", "hi"}) {
			t.Errorf("%q: rest %q", user, rest)
		}
	}
	if _, err := claudeAddHook("chit", []string{"--settings", "/nonexistent.json"}); err == nil {
		t.Error("a missing settings file was accepted")
	}
}

func TestClaudeHook(t *testing.T) {
	fakeClaude(t)
	e := newTestEnv(t)
	acme := e.account("acme")
	r, err := e.run(acme, map[string]any{"id": idB, "name": "reviewer", "dir": "/work/proj"})
	if err != nil {
		t.Fatal(err)
	}
	run := &client{url: e.url, token: r.Token}
	event := func(id, source string) string {
		return claudeHook(context.Background(), run, []byte(`{"hook_event_name":"SessionStart","session_id":"`+id+
			`","cwd":"/work/proj","source":"`+source+`"}`))
	}

	if msg := event(idB, "startup"); msg != "" {
		t.Errorf("startup in the run's own session said %q", msg)
	}
	// /resume to session A, saved here, takes its directory and title from its transcript.
	if msg := event(idA, "resume"); !strings.Contains(msg, "you are now agent "+idA+", named reviewer, the session") {
		t.Errorf("resume said %q", msg)
	}
	if a := listAgents(t, acme, false)[idA]; !a.Running || a.Title != "Build fixes" || a.Dir != "/work/proj" {
		t.Errorf("after resume, A = %+v", a)
	}
	// /clear to a session with no transcript yet.
	const fresh = "ffff0000-0000-4000-8000-000000000000"
	if msg := event(fresh, "clear"); !strings.Contains(msg, "you are now agent "+fresh) {
		t.Errorf("clear said %q", msg)
	}
	// A session that is running elsewhere stays there, and the agent hears why.
	e.agent(acme, "elsewhere")
	if msg := event("elsewhere", "resume"); !strings.Contains(msg, "couldn't make this session") {
		t.Errorf("resume to a running session said %q", msg)
	}
	if msg := claudeHook(context.Background(), run, []byte(`{"hook_event_name":"Stop"}`)); msg != "" {
		t.Errorf("another event said %q", msg)
	}
}
